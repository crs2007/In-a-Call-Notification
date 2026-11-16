package config

import (
	"fmt"
	"os"
	"reflect"
)

// PasswordReference returns only raw environment expressions, never literal secret text.
func (d *Draft) PasswordReference() string {
	if doc, err := draftDocument(d.baseline); err == nil {
		var raw Config
		if err := doc.Decode(&raw); err == nil && raw.MQTT.Password != "" && envPattern.ReplaceAllString(raw.MQTT.Password, "") == "" {
			return raw.MQTT.Password
		}
	}
	return ""
}

func (d *Draft) ValidatePasswordReferences() error {
	doc, err := draftDocument(d.baseline)
	if err != nil {
		return fmt.Errorf("decode password references: invalid config document")
	}
	var raw Config
	if err := doc.Decode(&raw); err != nil {
		return fmt.Errorf("decode password references: invalid config values")
	}
	for _, match := range envPattern.FindAllStringSubmatch(raw.MQTT.Password, -1) {
		if value, exists := os.LookupEnv(match[1]); !exists || value == "" {
			return fmt.Errorf("password environment variable %q is missing or empty", match[1])
		}
	}
	return nil
}

// Candidate strictly validates the rendered settings and resolves TLS paths before checks.
// It does not write files or replace the draft's decoded view.
func (d *Draft) Candidate(s Settings, tls TLS, checks ...func(*Config) error) (*Config, error) {
	_, cfg, err := d.candidate(s, tls, checks...)
	return cfg, err
}

func (d *Draft) candidate(s Settings, tls TLS, checks ...func(*Config) error) ([]byte, *Config, error) {
	doc, err := draftDocument(d.baseline)
	if err != nil {
		return nil, nil, err
	}
	root := documentRoot(doc)
	before := d.initial.Settings()
	fields := []struct {
		tag    string
		value  string
		change bool
		path   []string
	}{
		{"!!str", s.BrokerHost, s.BrokerHost != before.BrokerHost, []string{"mqtt", "host"}},
		{"!!int", fmt.Sprint(s.BrokerPort), s.BrokerPort != before.BrokerPort, []string{"mqtt", "port"}},
		{"!!str", s.Username, s.Username != before.Username, []string{"mqtt", "username"}},
		{"!!str", s.Password, s.PasswordChanged, []string{"mqtt", "password"}},
		{"!!bool", fmt.Sprint(s.Discovery), s.Discovery != before.Discovery, []string{"mqtt", "discovery", "enabled"}},
		{"!!bool", fmt.Sprint(tls.Enabled), tls.Enabled != d.initial.MQTT.TLS.Enabled, []string{"mqtt", "tls", "enabled"}},
		{"!!bool", fmt.Sprint(tls.InsecureSkipVerify), tls.InsecureSkipVerify != d.initial.MQTT.TLS.InsecureSkipVerify, []string{"mqtt", "tls", "insecure_skip_verify"}},
		{"!!str", tls.CAFile, tls.CAFile != d.initial.MQTT.TLS.CAFile, []string{"mqtt", "tls", "ca_file"}},
		{"!!str", tls.CertFile, tls.CertFile != d.initial.MQTT.TLS.CertFile, []string{"mqtt", "tls", "cert_file"}},
		{"!!str", tls.KeyFile, tls.KeyFile != d.initial.MQTT.TLS.KeyFile, []string{"mqtt", "tls", "key_file"}},
	}
	for _, field := range fields {
		if field.change {
			setScalar(root, field.tag, field.value, field.path...)
		}
	}
	for name, enabled := range s.Detectors {
		previous, exists := before.Detectors[name]
		if !exists || enabled != previous {
			setScalar(root, "!!bool", fmt.Sprint(enabled), "detectors", name, "enabled")
		}
	}
	if !reflect.DeepEqual(s.AllowedNetworks, before.AllowedNetworks) {
		if err := setSequence(root, s.AllowedNetworks, "allowed_networks"); err != nil {
			return nil, nil, err
		}
	}
	out, err := marshalDocument(doc)
	if err != nil {
		return nil, nil, err
	}
	cfg, err := parse(out, false)
	if err != nil {
		return nil, nil, fmt.Errorf("validate config candidate: %w", err)
	}
	resolveTLS(d.path, cfg)
	for _, check := range checks {
		if err := check(cfg); err != nil {
			return nil, nil, fmt.Errorf("validate config candidate: %w", err)
		}
	}
	return out, cfg, nil
}
