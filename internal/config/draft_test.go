package config

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDraftDecodeReadOnly(t *testing.T) {
	for _, raw := range []string{"{}", minimal} {
		t.Run(raw, func(t *testing.T) {
			dir := t.TempDir()
			previous := userConfigDir
			userConfigDir = func() (string, error) { return dir, nil }
			t.Cleanup(func() { userConfigDir = previous })
			cfg, err := decode([]byte(raw), false)
			if err != nil || cfg.MQTT.ClientID == "" || cfg.App.DeviceID == "auto" {
				t.Fatalf("decode = %v, %v", cfg, err)
			}
			if _, err := os.Stat(filepath.Join(dir, "callmqtt")); !os.IsNotExist(err) {
				t.Fatalf("decode wrote install directory: %v", err)
			}
			if (cfg.Validate() == nil) != (raw == minimal) {
				t.Fatal("validation did not distinguish an incomplete mapping")
			}
		})
	}
}

func TestPrepare(t *testing.T) {
	tests := []struct {
		name    string
		raw     string
		absent  bool
		problem bool
		fail    bool
	}{
		{name: "absent", absent: true, problem: true},
		{name: "missing broker", raw: "allowed_networks: [{name: Home, cidrs: [192.168.1.0/24]}]", problem: true},
		{name: "missing networks", raw: "mqtt: {host: broker}", problem: true},
		{name: "empty mapping", raw: "{}", problem: true},
		{name: "valid", raw: minimal},
		{name: "broken mapping", raw: "mqtt: [", fail: true},
		{name: "scalar", raw: "hello", fail: true},
		{name: "sequence", raw: "[]", fail: true},
		{name: "null", raw: "null", fail: true},
		{name: "empty", raw: "", fail: true},
		{name: "wrong mapping type", raw: "mqtt: broker", fail: true},
		{name: "wrong scalar type", raw: "mqtt: {port: nope}", fail: true},
		{name: "wrong sequence type", raw: "allowed_networks: home", fail: true},
		{name: "duplicate keys", raw: "mqtt: {}\nmqtt: {}", fail: true},
		{name: "multiple documents", raw: "{}\n---\n{}", fail: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "nested", "config.yaml")
			if !tt.absent {
				path = writeTemp(t, []byte(tt.raw))
			}
			draft, err := Prepare(path)
			if (err != nil) != tt.fail {
				t.Fatalf("Prepare error = %v, want failure %v", err, tt.fail)
			}
			if err == nil {
				if (draft.Problem != nil) != tt.problem {
					t.Fatalf("Problem = %v", draft.Problem)
				}
				if draft.Config.App.DeviceID == "auto" || draft.Config.MQTT.ClientID == "" {
					t.Fatal("derived defaults missing")
				}
				if tt.absent && (draft.Config.MQTT.Host != "" || draft.Config.MQTT.Username != "" || draft.Config.MQTT.Password != "" || len(draft.Config.AllowedNetworks) != 0) {
					t.Fatal("sample connection settings activated")
				}
				if tt.name == "missing broker" && !strings.Contains(draft.Problem.Error(), "mqtt.host") {
					t.Fatal("missing host not reported")
				}
			}
			if tt.absent {
				if _, err := os.Stat(filepath.Dir(path)); !os.IsNotExist(err) {
					t.Fatalf("cancel created directory: %v", err)
				}
			} else if current, err := os.ReadFile(path); err != nil || !bytes.Equal(current, []byte(tt.raw)) {
				t.Fatal("preparation changed destination")
			}
		})
	}
}

func TestPasswordReference(t *testing.T) {
	t.Setenv("DRAFT_PASSWORD", "expanded-secret")
	for _, tt := range []struct{ raw, want string }{
		{"${DRAFT_PASSWORD}", "${DRAFT_PASSWORD}"},
		{"${DRAFT_PASSWORD}${DRAFT_PASSWORD}", "${DRAFT_PASSWORD}${DRAFT_PASSWORD}"},
		{"literal-secret", ""},
		{"literal-secret${DRAFT_PASSWORD}", ""},
		{"", ""},
	} {
		t.Run(tt.raw, func(t *testing.T) {
			draft, err := Prepare(writeTemp(t, []byte(minimal+"  password: '"+tt.raw+"'\n")))
			if err != nil {
				t.Fatal(err)
			}
			if got := draft.PasswordReference(); got != tt.want {
				t.Fatalf("PasswordReference = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestValidatePasswordReferences(t *testing.T) {
	t.Setenv("DRAFT_PASSWORD", "expanded-secret")
	t.Setenv("DRAFT_MISSING", "")
	t.Setenv("DRAFT_UNSET", "")
	if err := os.Unsetenv("DRAFT_UNSET"); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name, password, missing string
	}{
		{name: "empty"},
		{name: "literal", password: "literal-secret"},
		{name: "bare variable", password: "$DRAFT_MISSING"},
		{name: "resolved mixed", password: "literal-secret${DRAFT_PASSWORD}suffix"},
		{name: "multiple resolved", password: "${DRAFT_PASSWORD}${DRAFT_PASSWORD}"},
		{name: "empty variable", password: "${DRAFT_MISSING}", missing: "DRAFT_MISSING"},
		{name: "unset variable", password: "${DRAFT_UNSET}", missing: "DRAFT_UNSET"},
		{name: "mixed missing", password: "literal-secret${DRAFT_MISSING}suffix", missing: "DRAFT_MISSING"},
		{name: "later missing", password: "${DRAFT_PASSWORD}${DRAFT_MISSING}", missing: "DRAFT_MISSING"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			draft, err := Prepare(writeTemp(t, []byte(minimal+"  password: '"+tt.password+"'\n")))
			if err != nil {
				t.Fatal(err)
			}
			err = draft.ValidatePasswordReferences()
			if (err != nil) != (tt.missing != "") {
				t.Fatalf("ValidatePasswordReferences error = %v", err)
			}
			if err != nil {
				if !strings.Contains(err.Error(), tt.missing) {
					t.Fatal("missing variable name not reported")
				}
				for _, secret := range []string{"literal-secret", "expanded-secret", "suffix", "${"} {
					if strings.Contains(err.Error(), secret) {
						t.Fatal("password text leaked")
					}
				}
			}
		})
	}
}
