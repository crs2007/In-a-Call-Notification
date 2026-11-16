package config

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestDraftRecovery(t *testing.T) {
	for _, prepare := range []struct {
		name string
		fn   func(string) (*Draft, error)
	}{
		{"reset", PrepareReset},
		{"backup", PrepareBackup},
	} {
		for _, action := range []string{"cancel", "invalid", "check rejected", "conflict", "save"} {
			t.Run(prepare.name+"/"+action, func(t *testing.T) {
				original := []byte("mqtt: [broken")
				path := writeTemp(t, original)
				backup := []byte(minimal)
				if err := os.WriteFile(path+backupSuffix, backup, 0o600); err != nil {
					t.Fatal(err)
				}
				priorArchive := path + ".bak-existing"
				if err := os.WriteFile(priorArchive, []byte("keep archive"), 0o600); err != nil {
					t.Fatal(err)
				}
				draft, err := prepare.fn(path)
				if err != nil {
					t.Fatal(err)
				}
				if (draft.Problem == nil) != (prepare.name == "backup") {
					t.Fatalf("Problem = %v", draft.Problem)
				}
				settings := completeDraft(draft)
				if action == "invalid" {
					settings.BrokerHost = ""
				}
				if action == "conflict" {
					original = []byte("external")
					if err := os.WriteFile(path, original, 0o600); err != nil {
						t.Fatal(err)
					}
				}
				if action != "cancel" {
					err = draft.Save(settings, TLS{}, func(*Config) error {
						if action == "check rejected" {
							return errors.New("denied")
						}
						return nil
					})
					if (err == nil) != (action == "save") {
						t.Fatalf("Save = %v", err)
					}
				}
				currentBackup, _ := os.ReadFile(path + backupSuffix)
				if !bytes.Equal(currentBackup, backup) {
					t.Fatal("existing backup overwritten")
				}
				prior, _ := os.ReadFile(priorArchive)
				if string(prior) != "keep archive" {
					t.Fatal("existing archive overwritten")
				}
				allArchives, err := filepath.Glob(path + ".bak-*")
				if err != nil {
					t.Fatal(err)
				}
				var archives []string
				for _, archive := range allArchives {
					if archive != priorArchive {
						archives = append(archives, archive)
					}
				}
				if action == "save" {
					if len(archives) != 1 {
						t.Fatalf("archives = %v", archives)
					}
					archived, _ := os.ReadFile(archives[0])
					if !bytes.Equal(archived, original) {
						t.Fatal("archive does not contain original")
					}
					if _, err := Load(path); err != nil {
						t.Fatal(err)
					}
				} else {
					current, _ := os.ReadFile(path)
					if len(archives) != 0 || !bytes.Equal(current, original) {
						t.Fatal("unfinished recovery wrote to disk")
					}
				}
			})
		}
	}
}

func TestPrepareReadErrors(t *testing.T) {
	for _, fn := range []func(string) (*Draft, error){Prepare, PrepareReset, PrepareBackup} {
		if _, err := fn(t.TempDir()); err == nil {
			t.Fatal("directory read error treated as missing config")
		}
	}
	for _, raw := range []string{"absent", "{}", "mqtt: [", "null", minimal} {
		t.Run(raw, func(t *testing.T) {
			path := writeTemp(t, []byte("broken"))
			if raw != "absent" {
				if err := os.WriteFile(path+backupSuffix, []byte(raw), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := PrepareBackup(path); (err == nil) != (raw == minimal) {
				t.Fatalf("PrepareBackup = %v", err)
			}
		})
	}
}
