//go:build windows && tray

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"reflect"
	"regexp"
	"strings"
	"sync"

	"github.com/crs2007/callmqtt/internal/config"
	"github.com/crs2007/callmqtt/internal/mqtt"
	"github.com/crs2007/callmqtt/internal/network"
	"github.com/crs2007/callmqtt/internal/onboarding"
	"github.com/crs2007/callmqtt/internal/tray"
	platformwindows "github.com/crs2007/callmqtt/platform/windows"
)

func loadLaunchConfig(f flags) (*config.Config, bool, error) {
	if f.validateConfig || f.printConfig || f.once {
		cfg, err := loadConfig(f.configPath, false)
		return cfg, false, err
	}
	var draft *config.Draft
	for {
		if draft == nil {
			prepared, err := config.Prepare(f.configPath)
			if err != nil {
				next, cancelled, err := recoverSetup(f.configPath, err)
				if err != nil || cancelled {
					return nil, cancelled, err
				}
				draft = next
				continue
			}
			draft = prepared
			if draft.Problem == nil && network.CheckConfig(draft.Config) == nil {
				if _, err := onboarding.New(draft, nil).Candidate(draft.Config.Settings(), draft.Config.MQTT.TLS); err == nil {
					if _, err := loadRules(draft.Config, f); err == nil {
						cfg, err := config.Load(f.configPath)
						return cfg, false, err
					}
				}
			}
		}
		infos, _ := (network.LocalChecker{}).Current(context.Background())
		session := onboarding.New(draft, infos)
		problem := session.OtherProblems()
		if problem == nil {
			_, problem = loadRules(draft.Config, f)
		}
		if problem != nil {
			next, cancelled, err := recoverSetup(f.configPath, problem)
			if err != nil || cancelled {
				return nil, cancelled, err
			}
			draft = next
			continue
		}
		opts := setupOptions(session, f)
		saved, err := platformwindows.ShowSetupDialog(opts)
		if err != nil || !saved {
			return nil, !saved && err == nil, err
		}
		cfg, err := config.Load(f.configPath)
		return cfg, false, err
	}
}

func recoverSetup(path string, problem error) (*config.Draft, bool, error) {
	for {
		_, readErr := os.ReadFile(path)
		backup, backupErr := config.PrepareBackup(path)
		action, err := platformwindows.ShowSetupRecovery(appTitle, path, problem.Error(), readErr == nil, backupErr == nil, tray.ApplicationIconPNG())
		if err != nil {
			return nil, false, err
		}
		switch action {
		case platformwindows.SetupRecoveryCancel:
			return nil, true, nil
		case platformwindows.SetupRecoveryRetry:
			return nil, false, nil
		case platformwindows.SetupRecoveryOpen:
			if err := platformwindows.OpenSetupConfig(path); err != nil {
				problem = err
			}
		case platformwindows.SetupRecoveryReset:
			draft, err := config.PrepareReset(path)
			if err == nil {
				return draft, false, nil
			}
			problem = err
		case platformwindows.SetupRecoveryBackup:
			if backupErr == nil {
				return backup, false, nil
			}
			problem = backupErr
		}
	}
}

func setupOptions(session *onboarding.Session, f flags) platformwindows.SetupOptions {
	var sessionMu sync.Mutex
	cfg := session.Draft.Config
	settings := cfg.Settings()
	initial := platformwindows.SetupFields{
		Broker: platformwindows.BrokerFields{
			Host: settings.BrokerHost, Port: settings.BrokerPort,
			Username: settings.Username, Password: settings.Password,
		},
		TLS: cfg.MQTT.TLS.Enabled, CAFile: cfg.MQTT.TLS.CAFile,
		CertFile: cfg.MQTT.TLS.CertFile, KeyFile: cfg.MQTT.TLS.KeyFile,
		Teams: settings.Detectors["teams"], Zoom: settings.Detectors["zoom"],
		Slack: settings.Detectors["slack"], Meet: settings.Detectors["meet"],
		Discovery:         settings.Discovery,
		PasswordReference: session.Draft.PasswordReference(),
	}
	initial.UsePasswordReference = initial.PasswordReference != ""
	initial.StartAtLogin, _ = startup.IsEnabled()
	choices := make([]platformwindows.SetupNetwork, len(session.Choices))
	for index, choice := range session.Choices {
		label := choice.Label
		if len(choice.Rule.CIDRs) > 0 && !strings.Contains(label, strings.Join(choice.Rule.CIDRs, ", ")) {
			label += " (" + strings.Join(choice.Rule.CIDRs, ", ") + ")"
		}
		choices[index] = platformwindows.SetupNetwork{Label: label, Selected: choice.Selected}
		if choice.Selected {
			initial.SelectedNetworks = append(initial.SelectedNetworks, index)
		}
	}
	return platformwindows.SetupOptions{
		Title: appTitle, ConfigPath: f.configPath, Icon: tray.ApplicationIconPNG(), Initial: initial, Networks: choices,
		RefreshNetworks: func() ([]platformwindows.SetupNetwork, error) {
			sessionMu.Lock()
			defer sessionMu.Unlock()
			infos, err := (network.LocalChecker{}).Current(context.Background())
			if err != nil {
				return nil, fmt.Errorf("refresh networks: %w", err)
			}
			for _, choice := range onboarding.New(session.Draft, infos).Choices {
				found := false
				for _, previous := range session.Choices {
					if reflect.DeepEqual(previous.Rule, choice.Rule) {
						found = true
						break
					}
				}
				if !found {
					session.Choices = append(session.Choices, choice)
					choices = append(choices, platformwindows.SetupNetwork{Label: choice.Label})
				}
			}
			return choices, nil
		},
		Validate: func(step int, fields platformwindows.SetupFields) error {
			sessionMu.Lock()
			defer sessionMu.Unlock()
			next, tls, err := setupInput(session, fields, step > 0)
			if err != nil {
				return err
			}
			if err := onboarding.ValidateBroker(next, tls); err != nil {
				return err
			}
			if step >= 2 {
				_, err = session.Candidate(next, tls)
			}
			return err
		},
		Review: func(fields platformwindows.SetupFields) (string, error) {
			sessionMu.Lock()
			defer sessionMu.Unlock()
			next, tls, err := setupInput(session, fields, true)
			if err != nil {
				return "", err
			}
			candidate, err := session.Candidate(next, tls)
			if err != nil {
				return "", err
			}
			return setupSummary(candidate, fields.StartAtLogin, f.configPath), nil
		},
		TestConnection: func(ctx context.Context, fields platformwindows.SetupFields) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			candidate, err := func() (*config.Config, error) {
				sessionMu.Lock()
				defer sessionMu.Unlock()
				next, tls, err := setupInput(session, fields, true)
				if err != nil {
					return nil, err
				}
				return session.Candidate(next, tls)
			}()
			if err != nil {
				return err
			}
			infos, err := (network.LocalChecker{}).Current(ctx)
			if err != nil {
				return fmt.Errorf("check current network: %w", err)
			}
			matcher, err := network.NewMatcher(candidate.AllowedNetworks)
			if err != nil {
				return err
			}
			if _, allowed := matcher.MatchAny(infos); !allowed {
				return errors.New("connection test unavailable: the current network is not approved")
			}
			return mqtt.TestConnection(ctx, candidate)
		},
		Save: func(fields platformwindows.SetupFields) error {
			sessionMu.Lock()
			defer sessionMu.Unlock()
			next, tls, err := setupInput(session, fields, true)
			if err != nil {
				return err
			}
			if err := session.Save(next, tls); err != nil {
				return err
			}
			if fields.StartAtLogin != initial.StartAtLogin {
				for {
					if fields.StartAtLogin {
						err = startup.Enable()
					} else {
						err = startup.Disable()
					}
					if err == nil {
						break
					}
					action, dialogErr := platformwindows.ShowSetupRecovery(appTitle, f.configPath,
						"Settings were saved, but start at login could not be changed. Retry or Cancel to continue with the saved settings.\r\n\r\n"+err.Error(), false, false, tray.ApplicationIconPNG())
					if dialogErr != nil || action != platformwindows.SetupRecoveryRetry {
						break
					}
				}
			}
			return nil
		},
	}
}

var setupReference = regexp.MustCompile(`^(\$\{[A-Za-z_][A-Za-z0-9_]*\})+$`)
var setupExpansion = regexp.MustCompile(`\$\{[A-Za-z_][A-Za-z0-9_]*\}`)

func setupInput(session *onboarding.Session, fields platformwindows.SetupFields, includeNetworks bool) (config.Settings, config.TLS, error) {
	next := session.Draft.Config.Settings()
	next.BrokerHost, next.BrokerPort = strings.TrimSpace(fields.Broker.Host), fields.Broker.Port
	next.Username = fields.Broker.Username
	reference := session.Draft.PasswordReference()
	if fields.UsePasswordReference {
		value := strings.TrimSpace(fields.PasswordReference)
		if !setupReference.MatchString(value) {
			return next, config.TLS{}, errors.New("password reference must use ${VARIABLE_NAME}")
		}
		if err := onboarding.CheckPasswordReferences(value); err != nil {
			return next, config.TLS{}, err
		}
		next.Password, next.PasswordChanged = value, value != reference
	} else {
		next.Password = fields.Broker.Password
		next.PasswordChanged = reference != "" || next.Password != session.Draft.Config.MQTT.Password
		if next.PasswordChanged && setupExpansion.MatchString(next.Password) {
			return next, config.TLS{}, errors.New("passwords containing ${VARIABLE_NAME} use environment expansion; select Environment variable instead")
		}
	}
	if !next.PasswordChanged {
		if err := session.Draft.ValidatePasswordReferences(); err != nil {
			return next, config.TLS{}, err
		}
	}
	next.Detectors["teams"], next.Detectors["zoom"], next.Detectors["slack"], next.Detectors["meet"] = fields.Teams, fields.Zoom, fields.Slack, fields.Meet
	next.Discovery = fields.Discovery
	tls := session.Draft.Config.MQTT.TLS
	tls.Enabled, tls.CAFile, tls.CertFile, tls.KeyFile = fields.TLS, fields.CAFile, fields.CertFile, fields.KeyFile
	if includeNetworks {
		manual := make([]config.NetworkRule, len(fields.ManualNetworks))
		for index, rule := range fields.ManualNetworks {
			manual[index] = config.NetworkRule{Name: strings.TrimSpace(rule.Name), CIDRs: []string{strings.TrimSpace(rule.CIDR)}}
		}
		rules, err := session.Networks(fields.SelectedNetworks, manual)
		if err != nil {
			return next, tls, err
		}
		next.AllowedNetworks = rules
	}
	return next, tls, nil
}

func setupSummary(cfg *config.Config, login bool, path string) string {
	var text strings.Builder
	fmt.Fprintf(&text, "Device: %s\r\nBroker: %s:%d\r\nTLS: %t\r\n\r\nApproved networks:\r\n", cfg.App.DeviceID, cfg.MQTT.Host, cfg.MQTT.Port, cfg.MQTT.TLS.Enabled)
	for _, rule := range cfg.AllowedNetworks {
		fmt.Fprintf(&text, "  %s", rule.Name)
		if len(rule.CIDRs) > 0 {
			fmt.Fprintf(&text, " (%s)", strings.Join(rule.CIDRs, ", "))
		}
		text.WriteString("\r\n")
	}
	text.WriteString("\r\nApps: ")
	var apps []string
	for _, name := range []string{"teams", "zoom", "slack", "meet"} {
		if cfg.Detectors[name].Enabled {
			apps = append(apps, name)
		}
	}
	fmt.Fprintf(&text, "%s\r\nHome Assistant discovery: %t\r\nStart at login: %t\r\n\r\nConfig: %s", strings.Join(apps, ", "), cfg.MQTT.Discovery.Enabled, login, path)
	if warnings := cfg.Warnings(); len(warnings) > 0 {
		text.WriteString("\r\n\r\nWarnings:\r\n" + strings.Join(warnings, "\r\n"))
	}
	return text.String()
}
