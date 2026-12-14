//go:build windows && tray

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/crs2007/callmqtt/internal/config"
	"github.com/crs2007/callmqtt/internal/onboarding"
	platformwindows "github.com/crs2007/callmqtt/platform/windows"
)

func TestSetupInputAndSummary(t *testing.T) {
	t.Setenv("SETUP_TEST_PASSWORD", "secret-that-must-not-appear")
	path := filepath.Join(t.TempDir(), "config.yaml")
	draft, err := config.Prepare(path)
	if err != nil {
		t.Fatal(err)
	}
	session := onboarding.New(draft, nil)
	fields := platformwindows.SetupFields{
		Broker:               platformwindows.BrokerFields{Host: " broker.local ", Port: 1883},
		UsePasswordReference: true, PasswordReference: "${SETUP_TEST_PASSWORD}",
		Teams: true, Meet: true, Discovery: true,
		ManualNetworks: []platformwindows.SetupManualNetwork{{Name: "Home", CIDR: "192.168.20.0/24"}},
	}
	settings, tls, err := setupInput(session, fields, true)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := session.Candidate(settings, tls)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MQTT.Host != "broker.local" || cfg.MQTT.Password != os.Getenv("SETUP_TEST_PASSWORD") || !cfg.Detectors["teams"].Enabled || cfg.Detectors["zoom"].Enabled || !cfg.Detectors["meet"].Enabled {
		t.Fatal("setup inputs not applied")
	}
	summary := setupSummary(cfg, false, path)
	if !strings.Contains(summary, "Apps: teams, meet\r\n") {
		t.Fatalf("review should list exactly the checked apps: %q", summary)
	}
	if !strings.Contains(summary, path) || !strings.Contains(summary, "Home") || strings.Contains(summary, cfg.MQTT.Password) || strings.Contains(summary, "SETUP_TEST_PASSWORD") {
		t.Fatalf("unexpected review text: %s", summary)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("setup preparation wrote a file")
	}
	if err := session.Save(settings, tls); err != nil {
		t.Fatal(err)
	}
	repaired, err := config.Prepare(path)
	if err != nil {
		t.Fatal(err)
	}
	settings, _, err = setupInput(onboarding.New(repaired, nil), fields, false)
	if err != nil || settings.PasswordChanged {
		t.Fatalf("unchanged password reference should be preserved: %v", err)
	}
}

func TestSetupRejectsUnapprovedAndMissingInputs(t *testing.T) {
	draft, err := config.Prepare(filepath.Join(t.TempDir(), "config.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	session := onboarding.New(draft, nil)
	fields := platformwindows.SetupFields{Broker: platformwindows.BrokerFields{Host: "broker", Port: 1883}}
	if _, _, err := setupInput(session, fields, true); err == nil {
		t.Fatal("empty approval must fail")
	}
	fields.UsePasswordReference = true
	fields.PasswordReference = "invalid reference"
	if _, _, err := setupInput(session, fields, false); err == nil {
		t.Fatal("invalid reference must fail")
	}
}

func TestSetupPasswordModes(t *testing.T) {
	t.Setenv("SETUP_PASSWORD_A", "first")
	t.Setenv("SETUP_PASSWORD_B", "second")
	for _, test := range []struct {
		name      string
		password  string
		reference bool
		wantError bool
	}{
		{name: "literal", password: "plain#password"},
		{name: "literal expansion rejected", password: "${SETUP_PASSWORD_A}", wantError: true},
		{name: "mixed literal rejected", password: "secret${SETUP_PASSWORD_A}suffix", wantError: true},
		{name: "single reference", password: "${SETUP_PASSWORD_A}", reference: true},
		{name: "multiple references", password: "${SETUP_PASSWORD_A}${SETUP_PASSWORD_B}", reference: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			draft, err := config.Prepare(filepath.Join(t.TempDir(), "config.yaml"))
			if err != nil {
				t.Fatal(err)
			}
			fields := platformwindows.SetupFields{
				Broker:               platformwindows.BrokerFields{Host: "broker", Port: 1883, Password: test.password},
				UsePasswordReference: test.reference, PasswordReference: test.password,
			}
			_, _, err = setupInput(onboarding.New(draft, nil), fields, false)
			if (err != nil) != test.wantError {
				t.Fatalf("setupInput error = %v, wantError = %v", err, test.wantError)
			}
		})
	}
}
