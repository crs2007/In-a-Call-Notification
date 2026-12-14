package onboarding

import (
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/crs2007/callmqtt/internal/config"
	"github.com/crs2007/callmqtt/internal/network"
)

func prepare(t *testing.T, raw string) (*Session, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if raw != "" {
		if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	draft, err := config.Prepare(path)
	if err != nil {
		t.Fatal(err)
	}
	return New(draft, nil), path
}

func settingsFor(session *Session) config.Settings {
	settings := session.Draft.Config.Settings()
	settings.BrokerHost = "broker"
	settings.AllowedNetworks = []config.NetworkRule{{Name: "Home", CIDRs: []string{"192.168.1.0/24"}}}
	return settings
}

func TestNew(t *testing.T) {
	for _, count := range []int{0, 1, 2} {
		t.Run(string(rune('0'+count)), func(t *testing.T) {
			session, _ := prepare(t, "")
			infos := []network.Info{
				{Connected: true, Interface: "Ethernet", Prefix: netip.MustParsePrefix("192.168.1.42/24")},
				{Connected: true, Interface: "Wi-Fi", Prefix: netip.MustParsePrefix("192.168.2.42/24")},
			}
			infos = append(infos[:count], network.Info{Connected: true, Prefix: netip.MustParsePrefix("0.0.0.0/0")}, network.Info{Connected: true}, network.Info{Prefix: netip.MustParsePrefix("192.168.3.0/24")})
			if count > 0 {
				infos = append(infos, network.Info{Connected: true, Interface: "Duplicate", Prefix: netip.MustParsePrefix("192.168.1.99/24")})
			}
			session = New(session.Draft, infos)
			if len(session.Choices) != count {
				t.Fatalf("choices = %v", session.Choices)
			}
			for _, choice := range session.Choices {
				prefix := netip.MustParsePrefix(choice.Rule.CIDRs[0])
				if choice.Selected || prefix != prefix.Masked() || !strings.Contains(choice.Label, prefix.String()) {
					t.Fatalf("unexpected suggestion: %+v", choice)
				}
			}
		})
	}
}

func TestNetworks(t *testing.T) {
	for _, test := range []struct {
		name    string
		indices []int
		manual  []config.NetworkRule
		bad     bool
	}{
		{name: "existing", indices: []int{0, 0}},
		{name: "manual", manual: []config.NetworkRule{{Name: "Office", CIDRs: []string{"10.2.0.0/16"}}}},
		{name: "empty", bad: true},
		{name: "negative", indices: []int{-1}, bad: true},
		{name: "outside", indices: []int{1}, bad: true},
		{name: "invalid", manual: []config.NetworkRule{{Name: "bad", CIDRs: []string{"bad"}}}, bad: true},
		{name: "too wide", manual: []config.NetworkRule{{Name: "bad", CIDRs: []string{"0.0.0.0/0"}}}, bad: true},
		{name: "unnamed", manual: []config.NetworkRule{{CIDRs: []string{"10.2.0.0/16"}}}, bad: true},
		{name: "SSID only manual", manual: []config.NetworkRule{{Name: "bad", SSIDs: []string{"home"}}}, bad: true},
		{name: "SSID only existing", indices: []int{0}, bad: true},
		{name: "IPv6 too wide", manual: []config.NetworkRule{{Name: "bad", CIDRs: []string{"::/0"}}}, bad: true},
		{name: "bad gateway", manual: []config.NetworkRule{{Name: "bad", CIDRs: []string{"192.168.1.0/24"}, Gateways: []string{"invalid"}}}, bad: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			session, _ := prepare(t, "")
			rule := config.NetworkRule{Name: "Home", SSIDs: []string{"home"}, BSSIDs: []string{"00:11:22:33:44:55"}, CIDRs: []string{"192.168.1.42/24"}, Gateways: []string{"192.168.1.1"}}
			if test.name == "SSID only existing" {
				rule = config.NetworkRule{Name: "Home", SSIDs: []string{"home"}}
			}
			session.Draft.Config.AllowedNetworks = []config.NetworkRule{rule}
			var infos []network.Info
			if len(rule.CIDRs) > 0 {
				infos = []network.Info{{Connected: true, Prefix: netip.MustParsePrefix("192.168.1.0/24")}}
			}
			session = New(session.Draft, infos)
			if len(session.Choices) != 1 || !session.Choices[0].Selected {
				t.Fatal("existing rule not selected or duplicate suggested")
			}
			rules, err := session.Networks(test.indices, test.manual)
			if (err != nil) != test.bad {
				t.Fatalf("Networks error = %v", err)
			}
			if err == nil && len(test.indices) > 0 {
				if len(rules) != 1 || !reflect.DeepEqual(rules[0], rule) {
					t.Fatalf("rule changed: %+v", rules)
				}
				rules[0].SSIDs[0], rules[0].BSSIDs[0], rules[0].CIDRs[0], rules[0].Gateways[0] = "changed", "changed", "changed", "changed"
				if !reflect.DeepEqual(session.Choices[0].Rule, rule) {
					t.Fatal("result aliases choice")
				}
				session.Choices[0].Rule.CIDRs[0] = "changed"
				if rule.CIDRs[0] == "changed" {
					t.Fatal("choice aliases draft")
				}
			}
			if err == nil && len(test.manual) > 0 {
				rules[0].CIDRs[0] = "changed"
				if test.manual[0].CIDRs[0] == "changed" {
					t.Fatal("result aliases manual rule")
				}
			}
		})
	}
}

func TestValidateBroker(t *testing.T) {
	t.Setenv("ONBOARDING_HOST", "broker")
	t.Setenv("ONBOARDING_EMPTY_HOST", "")
	for _, test := range []struct {
		name, host string
		port       int
		tls        config.TLS
		bad        bool
	}{
		{name: "valid", host: "broker", port: 1883},
		{name: "host reference", host: "${ONBOARDING_HOST}", port: 1883},
		{name: "empty host reference", host: "${ONBOARDING_EMPTY_HOST}", port: 1883, bad: true},
		{name: "IPv6", host: "::1", port: 8883, tls: config.TLS{Enabled: true}},
		{name: "empty", port: 1883, bad: true},
		{name: "URL", host: "mqtt://broker", port: 1883, bad: true},
		{name: "port", host: "broker", port: 0, bad: true},
		{name: "pair", host: "broker", port: 1883, tls: config.TLS{CertFile: "client.pem"}, bad: true},
		{name: "no file IO", host: "broker", port: 1883, tls: config.TLS{Enabled: true, CAFile: "missing.pem"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := ValidateBroker(config.Settings{BrokerHost: test.host, BrokerPort: test.port}, test.tls)
			if (err != nil) != test.bad {
				t.Fatalf("ValidateBroker = %v", err)
			}
		})
	}
}

func TestCheckPasswordReferences(t *testing.T) {
	t.Setenv("ONBOARDING_EMPTY", "")
	t.Setenv("ONBOARDING_PRESENT", "secret: # value")
	t.Setenv("ONBOARDING_UNSET", "restore")
	if err := os.Unsetenv("ONBOARDING_UNSET"); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		password string
		bad      bool
	}{
		{"literal secret", false}, {"$ONBOARDING_EMPTY", false}, {"${ONBOARDING_PRESENT}", false},
		{"${ONBOARDING_EMPTY}", true}, {"secret-${ONBOARDING_EMPTY}", true},
		{"${ONBOARDING_UNSET}", true},
		{"${ONBOARDING_PRESENT}${ONBOARDING_EMPTY}", true},
	} {
		t.Run(test.password, func(t *testing.T) {
			err := CheckPasswordReferences(test.password)
			if (err != nil) != test.bad {
				t.Fatalf("reference error = %v", err)
			}
			if err != nil && strings.Contains(err.Error(), "secret") {
				t.Fatal("secret leaked")
			}
			for _, changed := range []bool{false, true} {
				err := ValidateBroker(config.Settings{BrokerHost: "broker", BrokerPort: 1883, Password: test.password, PasswordChanged: changed}, config.TLS{})
				if (err != nil) != (test.bad && changed) {
					t.Fatalf("broker password error = %v", err)
				}
			}
		})
	}
}

func TestCandidateAndSave(t *testing.T) {
	t.Setenv("ONBOARDING_EMPTY", "")
	for _, test := range []struct {
		name      string
		bad, save bool
	}{
		{"cancel", false, false}, {"save", false, true}, {"invalid candidate", true, false}, {"invalid save", true, true},
		{"empty networks", true, true}, {"unsupported network", true, true}, {"literal password", false, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			session, path := prepare(t, "")
			settings := settingsFor(session)
			if test.bad {
				settings.BrokerHost = ""
			}
			switch test.name {
			case "empty networks":
				settings.BrokerHost, settings.AllowedNetworks = "broker", nil
			case "unsupported network":
				settings.BrokerHost = "broker"
				settings.AllowedNetworks = []config.NetworkRule{{Name: "SSID", SSIDs: []string{"home"}}}
			case "literal password":
				settings.PasswordChanged, settings.Password = true, "secret: # literal"
			}
			if test.save {
				err := session.Save(settings, config.TLS{})
				if (err != nil) != test.bad {
					t.Fatalf("Save = %v", err)
				}
			} else {
				cfg, err := session.Candidate(settings, config.TLS{})
				if (err != nil) != test.bad || (cfg == nil) != test.bad {
					t.Fatalf("Candidate = %v, %v", cfg, err)
				}
			}
			_, err := os.Stat(path)
			if test.save && !test.bad {
				if err != nil {
					t.Fatal(err)
				}
				if test.name == "literal password" {
					if session.Draft.Config.MQTT.Password != settings.Password {
						t.Fatal("literal password changed")
					}
				}
			} else if !os.IsNotExist(err) {
				t.Fatalf("unexpected write: %v", err)
			}
		})
	}
	for _, test := range []struct {
		name, password string
		changed        bool
	}{
		{"unchanged reference", "${ONBOARDING_EMPTY}", false},
		{"unchanged mixed reference", "secret${ONBOARDING_EMPTY}suffix", false},
		{"changed reference", "${ONBOARDING_EMPTY}", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			raw := "mqtt:\n  host: broker\n  password: '" + test.password + "'\n"
			session, path := prepare(t, raw)
			settings := settingsFor(session)
			settings.PasswordChanged, settings.Password = test.changed, "secret-${ONBOARDING_EMPTY}"
			cfg, candidateErr := session.Candidate(settings, config.TLS{})
			if cfg != nil || candidateErr == nil {
				t.Fatal("missing reference accepted")
			}
			for _, err := range []error{candidateErr, session.Save(settings, config.TLS{})} {
				if err == nil {
					t.Fatal("missing reference saved")
				}
				if strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "suffix") {
					t.Fatal("literal password text leaked")
				}
			}
			bytes, err := os.ReadFile(path)
			if err != nil || string(bytes) != raw {
				t.Fatal("invalid save changed source")
			}
		})
	}
}

func TestCandidateResolvedPasswordReferences(t *testing.T) {
	t.Setenv("ONBOARDING_PRESENT", "resolved-secret")
	for _, test := range []struct{ name, password, expanded string }{
		{"mixed", "secret${ONBOARDING_PRESENT}suffix", "secretresolved-secretsuffix"},
		{"multiple", "${ONBOARDING_PRESENT}${ONBOARDING_PRESENT}", "resolved-secretresolved-secret"},
	} {
		t.Run(test.name, func(t *testing.T) {
			raw := "mqtt:\n  host: original-broker\n  password: '" + test.password + "' # keep password\n"
			session, path := prepare(t, raw)
			settings := settingsFor(session)
			cfg, err := session.Candidate(settings, config.TLS{})
			if err != nil {
				t.Fatal(err)
			}
			if cfg.MQTT.Password != test.expanded {
				t.Fatal("candidate password expansion differs")
			}
			before, err := os.ReadFile(path)
			if err != nil || string(before) != raw {
				t.Fatal("candidate changed source")
			}
			if err := session.Save(settings, config.TLS{}); err != nil {
				t.Fatal(err)
			}
			after, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(after), "password: '"+test.password+"' # keep password") || strings.Contains(string(after), "resolved-secret") {
				t.Fatal("save rewrote raw password expression")
			}
			if session.Draft.Config.MQTT.Host != settings.BrokerHost {
				t.Fatal("broker edit not applied")
			}
		})
	}
}

func TestCheckDependencies(t *testing.T) {
	for _, test := range []struct {
		name string
		tls  config.TLS
		bad  bool
	}{
		{name: "disabled", tls: config.TLS{CAFile: "missing"}},
		{name: "system roots", tls: config.TLS{Enabled: true}},
		{name: "missing CA", tls: config.TLS{Enabled: true, CAFile: "missing"}, bad: true},
		{name: "directory", tls: config.TLS{Enabled: true, CAFile: "."}, bad: true},
		{name: "unpaired", tls: config.TLS{Enabled: true, CertFile: "client.pem"}, bad: true},
		{name: "relative files", tls: config.TLS{Enabled: true, CAFile: "ca.pem", CertFile: "client.pem", KeyFile: "key.pem"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			session, path := prepare(t, "")
			for _, name := range []string{"ca.pem", "client.pem", "key.pem"} {
				if err := os.WriteFile(filepath.Join(filepath.Dir(path), name), []byte("probe parses PEM"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			settings := settingsFor(session)
			resolved := config.Defaults()
			resolved.MQTT.TLS = test.tls
			for _, field := range []*string{&resolved.MQTT.TLS.CAFile, &resolved.MQTT.TLS.CertFile, &resolved.MQTT.TLS.KeyFile} {
				if *field != "" {
					*field = filepath.Join(filepath.Dir(path), *field)
				}
			}
			if err := CheckDependencies(resolved); (err != nil) != test.bad {
				t.Fatalf("CheckDependencies = %v", err)
			}
			cfg, err := session.Candidate(settings, test.tls)
			if (err != nil) != test.bad {
				t.Fatalf("Candidate dependency = %v", err)
			}
			if !test.bad {
				if err := CheckDependencies(cfg); err != nil {
					t.Fatal(err)
				}
				if test.tls.CAFile != "" && test.tls.Enabled && !filepath.IsAbs(cfg.MQTT.TLS.CAFile) {
					t.Fatal("unresolved path")
				}
			}
			if err := session.Save(settings, test.tls); (err != nil) != test.bad {
				t.Fatalf("Save dependency = %v", err)
			}
		})
	}
}

func TestOtherProblems(t *testing.T) {
	for _, test := range []struct {
		name   string
		change func(*config.Config)
		bad    bool
	}{
		{"editable", func(cfg *config.Config) {
			cfg.MQTT.Host = ""
			cfg.MQTT.Port = 0
			cfg.MQTT.TLS.CertFile = "unpaired"
			cfg.AllowedNetworks = nil
			cfg.Detectors = nil
		}, false},
		{"poll", func(cfg *config.Config) { cfg.Poll.DetectSeconds = 0 }, true},
		{"logging", func(cfg *config.Config) { cfg.Logging.Level = "invalid" }, true},
		{"QoS", func(cfg *config.Config) { cfg.MQTT.QoS = 3 }, true},
		{"unknown detector", func(cfg *config.Config) { cfg.Detectors["unknown"] = config.Detector{} }, true},
		{"discovery prefix", func(cfg *config.Config) { cfg.MQTT.Discovery.Prefix = "bad/#" }, true},
		{"external files left alone", func(cfg *config.Config) { cfg.RulesFile = "absent.yaml"; cfg.Logging.File = "absent/log.txt" }, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			session, _ := prepare(t, "")
			test.change(session.Draft.Config)
			before := *session.Draft.Config
			detectors := make(map[string]config.Detector, len(before.Detectors))
			for name, detector := range before.Detectors {
				detectors[name] = detector
			}
			if err := session.OtherProblems(); (err != nil) != test.bad {
				t.Fatalf("OtherProblems = %v", err)
			}
			if !reflect.DeepEqual(*session.Draft.Config, before) {
				t.Fatal("draft mutated")
			}
			if len(detectors) != len(before.Detectors) {
				t.Fatal("detectors mutated")
			}
			for name, detector := range detectors {
				if before.Detectors[name] != detector {
					t.Fatal("detector flag mutated")
				}
			}
		})
	}
}
