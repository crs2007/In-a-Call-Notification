package config

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDraftSave(t *testing.T) {
	for _, name := range []string{"new", "incomplete", "invalid", "check rejected", "appeared", "changed", "removed"} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "nested", "config.yaml")
			if name == "incomplete" || name == "changed" || name == "removed" {
				path = writeTemp(t, []byte("{}"))
			}
			draft, err := Prepare(path)
			if err != nil {
				t.Fatal(err)
			}
			settings := completeDraft(draft)
			if name == "invalid" {
				settings.AllowedNetworks = nil
			}
			if name == "appeared" || name == "changed" {
				if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte("external"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if name == "removed" {
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			}
			err = draft.Save(settings, TLS{}, func(*Config) error {
				if name == "check rejected" {
					return errors.New("denied")
				}
				return nil
			})
			success := name == "new" || name == "incomplete"
			if (err == nil) != success {
				t.Fatalf("Save = %v", err)
			}
			if name == "appeared" || name == "changed" || name == "removed" {
				if !errors.Is(err, ErrConflict) {
					t.Fatalf("expected conflict, got %v", err)
				}
			}
			if success {
				if _, err := Load(path); err != nil {
					t.Fatal(err)
				}
			} else if name == "invalid" || name == "check rejected" {
				if _, err := os.Stat(filepath.Dir(path)); !os.IsNotExist(err) {
					t.Fatalf("rejected save created directory: %v", err)
				}
			} else if name != "removed" {
				if raw, _ := os.ReadFile(path); string(raw) != "external" {
					t.Fatal("conflict overwrote destination")
				}
			}
		})
	}
}

func TestDraftSavePreservation(t *testing.T) {
	t.Setenv("DRAFT_HOST", "broker")
	t.Setenv("DRAFT_USER", "user")
	t.Setenv("DRAFT_PASSWORD", "expanded-secret")
	for _, name := range []string{"unchanged", "changed host", "changed password"} {
		t.Run(name, func(t *testing.T) {
			raw := []byte(strings.ReplaceAll(string(Example), "192.168.1.10", "${DRAFT_HOST}"))
			raw = bytes.ReplaceAll(raw, []byte("username: callmqtt"), []byte("username: ${DRAFT_USER}"))
			raw = bytes.ReplaceAll(raw, []byte("${CALLMQTT_MQTT_PASSWORD}"), []byte("${DRAFT_PASSWORD}"))
			raw = append(raw, []byte("\ncustom: {value: keep} # advanced extension\n")...)
			path := writeTemp(t, raw)
			draft, err := Prepare(path)
			if err != nil {
				t.Fatal(err)
			}
			settings := draft.Config.Settings()
			settings.Detectors["zoom"] = false
			if name == "changed host" {
				settings.BrokerHost = "new-broker"
			}
			if name == "changed password" {
				settings.Password, settings.PasswordChanged = "${NEW_PASSWORD}", true
			}
			if err := draft.Save(settings, draft.Config.MQTT.TLS); err != nil {
				t.Fatal(err)
			}
			saved, _ := os.ReadFile(path)
			for _, want := range []string{"${DRAFT_USER}", "custom: {value: keep} # advanced extension", "Presence is published ONLY", "exit_debounce_seconds: 8"} {
				if !bytes.Contains(saved, []byte(want)) {
					t.Errorf("lost %q", want)
				}
			}
			if bytes.Contains(saved, []byte("expanded-secret")) {
				t.Fatal("save leaked expanded password")
			}
			if bytes.Contains(saved, []byte("${DRAFT_HOST}")) != (name != "changed host") {
				t.Fatal("host rewrite did not match edit")
			}
			wantPassword := "${DRAFT_PASSWORD}"
			if name == "changed password" {
				wantPassword = "${NEW_PASSWORD}"
			}
			if !bytes.Contains(saved, []byte(wantPassword)) {
				t.Fatal("password expression not preserved")
			}
			if draft.PasswordReference() != wantPassword {
				t.Fatal("saved draft retained stale password reference")
			}
			if err := draft.Save(draft.Config.Settings(), draft.Config.MQTT.TLS); err != nil {
				t.Fatal(err)
			}
			again, _ := os.ReadFile(path)
			if !bytes.Equal(again, saved) {
				t.Fatal("repeated save changed the document")
			}
		})
	}
}
