package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func completeDraft(draft *Draft) Settings {
	settings := draft.Config.Settings()
	settings.BrokerHost = "broker"
	settings.AllowedNetworks = []NetworkRule{{Name: "Home", CIDRs: []string{"192.168.1.0/24"}}}
	return settings
}

func TestDraftCandidate(t *testing.T) {
	checkError := errors.New("platform rejected network")
	for _, tt := range []struct {
		name   string
		tls    TLS
		check  bool
		bad    bool
		denied bool
	}{
		{name: "defaults"},
		{name: "relative TLS", tls: TLS{Enabled: true, CAFile: "ca.pem", CertFile: "client.pem", KeyFile: "key.pem"}, check: true},
		{name: "absolute TLS", tls: TLS{Enabled: true, CAFile: filepath.Join(t.TempDir(), "ca.pem")}},
		{name: "unpaired certificate", tls: TLS{Enabled: true, CertFile: "client.pem"}, bad: true},
		{name: "invalid settings", bad: true},
		{name: "extra check rejected", denied: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "nested", "config.yaml")
			draft, err := Prepare(path)
			if err != nil {
				t.Fatal(err)
			}
			settings := completeDraft(draft)
			if tt.name == "invalid settings" {
				settings.BrokerHost = ""
			}
			called := false
			cfg, err := draft.Candidate(settings, tt.tls, func(cfg *Config) error {
				called = true
				if tt.check && cfg.MQTT.TLS.CAFile != filepath.Join(filepath.Dir(path), "ca.pem") {
					t.Error("check saw unresolved TLS path")
				}
				if tt.denied {
					return checkError
				}
				return nil
			})
			if (err != nil) != (tt.bad || tt.denied) {
				t.Fatalf("Candidate error = %v", err)
			}
			if tt.denied && !errors.Is(err, checkError) {
				t.Fatal("check error not wrapped")
			}
			if called == tt.bad {
				t.Fatal("checks must run only after strict validation")
			}
			if cfg != nil && cfg.MQTT.TLS.CAFile != resolveRelative(filepath.Dir(path), tt.tls.CAFile) {
				t.Fatal("TLS path differs from Load semantics")
			}
			if _, err := os.Stat(filepath.Dir(path)); !os.IsNotExist(err) {
				t.Fatalf("Candidate created directory: %v", err)
			}
			if draft.Problem == nil {
				t.Fatal("candidate mutated draft validation status")
			}
		})
	}
}

func TestDraftExistingTLS(t *testing.T) {
	t.Setenv("DRAFT_CA", "ca.pem")
	for _, ca := range []string{"ca.pem", "${DRAFT_CA}"} {
		t.Run(ca, func(t *testing.T) {
			path := writeTemp(t, []byte(minimal+"  tls: {enabled: true, ca_file: '"+ca+"'} # TLS comment\n"))
			draft, err := Prepare(path)
			if err != nil {
				t.Fatal(err)
			}
			settings := draft.Config.Settings()
			settings.Discovery = false
			cfg, err := draft.Candidate(settings, draft.Config.MQTT.TLS)
			if err != nil || cfg.MQTT.TLS.CAFile != filepath.Join(filepath.Dir(path), "ca.pem") {
				t.Fatalf("Candidate = %v, %v", cfg, err)
			}
			if err := draft.Save(settings, draft.Config.MQTT.TLS); err != nil {
				t.Fatal(err)
			}
			raw, _ := os.ReadFile(path)
			if !strings.Contains(string(raw), ca) || !strings.Contains(string(raw), "# TLS comment") {
				t.Fatal("TLS source or comment rewritten")
			}
			loaded, err := Load(path)
			if err != nil || loaded.MQTT.TLS != cfg.MQTT.TLS {
				t.Fatalf("Load disagrees with candidate: %v", err)
			}
		})
	}
}
