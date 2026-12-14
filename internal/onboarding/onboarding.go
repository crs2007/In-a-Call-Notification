// Package onboarding validates setup choices without approving networks or starting services.
package onboarding

import (
	"errors"
	"fmt"
	"net/netip"
	"os"
	"regexp"
	"slices"
	"strings"

	"github.com/crs2007/callmqtt/internal/config"
	"github.com/crs2007/callmqtt/internal/network"
)

type Choice struct {
	Label    string
	Rule     config.NetworkRule
	Selected bool
}

type Session struct {
	Draft   *config.Draft
	Choices []Choice
}

func New(draft *config.Draft, infos []network.Info) *Session {
	session := &Session{Draft: draft}
	seen := make(map[netip.Prefix]bool)
	for _, rule := range draft.Config.AllowedNetworks {
		session.Choices = append(session.Choices, Choice{Label: rule.Name, Rule: copyRule(rule), Selected: true})
		for _, cidr := range rule.CIDRs {
			if prefix, err := netip.ParsePrefix(cidr); err == nil {
				seen[prefix.Masked()] = true
			}
		}
	}
	for _, info := range infos {
		if !info.Connected || !info.Prefix.IsValid() || config.ClassifyCIDR(info.Prefix) == config.CIDRTooWide {
			continue
		}
		prefix := info.Prefix.Masked()
		if seen[prefix] {
			continue
		}
		seen[prefix] = true
		label := strings.TrimSpace(info.Interface + " " + prefix.String())
		session.Choices = append(session.Choices, Choice{Label: label, Rule: config.NetworkRule{Name: label, CIDRs: []string{prefix.String()}}})
	}
	return session
}

func (s *Session) Networks(indices []int, manual []config.NetworkRule) ([]config.NetworkRule, error) {
	var rules []config.NetworkRule
	seen := make(map[int]bool)
	for _, index := range indices {
		if index < 0 || index >= len(s.Choices) {
			return nil, errors.New("network selection is out of range")
		}
		if !seen[index] {
			rules = append(rules, copyRule(s.Choices[index].Rule))
			seen[index] = true
		}
	}
	for _, rule := range manual {
		if strings.TrimSpace(rule.Name) == "" || len(rule.CIDRs) == 0 {
			return nil, errors.New("manual network requires a name and CIDR")
		}
		rules = append(rules, copyRule(rule))
	}
	cfg := validationConfig()
	cfg.AllowedNetworks = rules
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if err := network.CheckCapabilities(rules, network.LocalChecker{}.Capabilities()); err != nil {
		return nil, err
	}
	return rules, nil
}

func copyRule(rule config.NetworkRule) config.NetworkRule {
	rule.SSIDs = slices.Clone(rule.SSIDs)
	rule.BSSIDs = slices.Clone(rule.BSSIDs)
	rule.CIDRs = slices.Clone(rule.CIDRs)
	rule.Gateways = slices.Clone(rule.Gateways)
	return rule
}

func validationConfig() *config.Config {
	cfg := config.Defaults()
	cfg.App.DeviceID = "setup"
	cfg.MQTT.Host = "broker"
	cfg.AllowedNetworks = []config.NetworkRule{{Name: "setup", CIDRs: []string{"192.168.1.0/24"}}}
	return cfg
}

var references = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)

func CheckPasswordReferences(password string) error {
	for _, match := range references.FindAllStringSubmatch(password, -1) {
		if value, exists := os.LookupEnv(match[1]); !exists || value == "" {
			return errors.New("password environment reference is missing or empty")
		}
	}
	return nil
}

func expand(value string) string {
	return references.ReplaceAllStringFunc(value, func(reference string) string {
		return os.Getenv(reference[2 : len(reference)-1])
	})
}

func ValidateBroker(settings config.Settings, tls config.TLS) error {
	if settings.PasswordChanged {
		if err := CheckPasswordReferences(settings.Password); err != nil {
			return err
		}
	}
	cfg := validationConfig()
	cfg.MQTT.Host = expand(settings.BrokerHost)
	cfg.MQTT.Port = settings.BrokerPort
	cfg.MQTT.Username = expand(settings.Username)
	tls.CAFile, tls.CertFile, tls.KeyFile = expand(tls.CAFile), expand(tls.CertFile), expand(tls.KeyFile)
	cfg.MQTT.TLS = tls
	return cfg.Validate()
}

func (s *Session) Candidate(settings config.Settings, tls config.TLS) (*config.Config, error) {
	if settings.PasswordChanged {
		if err := CheckPasswordReferences(settings.Password); err != nil {
			return nil, err
		}
	} else if err := s.Draft.ValidatePasswordReferences(); err != nil {
		return nil, err
	}
	return s.Draft.Candidate(settings, tls, network.CheckConfig, CheckDependencies)
}

func CheckDependencies(cfg *config.Config) error {
	if !cfg.MQTT.TLS.Enabled {
		return nil
	}
	tls := cfg.MQTT.TLS
	if (tls.CertFile == "") != (tls.KeyFile == "") {
		return errors.New("TLS certificate and key must both be configured")
	}
	var problems []error
	for _, file := range []struct{ name, path string }{{"CA", tls.CAFile}, {"certificate", tls.CertFile}, {"key", tls.KeyFile}} {
		if file.path == "" {
			continue
		}
		info, err := os.Stat(file.path)
		if err != nil || !info.Mode().IsRegular() {
			problems = append(problems, fmt.Errorf("TLS %s file is unavailable or not a regular file", file.name))
		}
	}
	return errors.Join(problems...)
}

func (s *Session) Save(settings config.Settings, tls config.TLS) error {
	if _, err := s.Candidate(settings, tls); err != nil {
		return err
	}
	return s.Draft.Save(settings, tls, network.CheckConfig, CheckDependencies)
}

func (s *Session) OtherProblems() error {
	cfg := *s.Draft.Config
	cfg.MQTT.Host, cfg.MQTT.Port = "broker", 1883
	cfg.MQTT.TLS = config.TLS{}
	cfg.MQTT.Discovery.Enabled = false
	cfg.AllowedNetworks = validationConfig().AllowedNetworks
	cfg.Detectors = make(map[string]config.Detector, len(s.Draft.Config.Detectors)+1)
	for name := range s.Draft.Config.Detectors {
		cfg.Detectors[name] = config.Detector{Enabled: true}
	}
	cfg.Detectors["teams"] = config.Detector{Enabled: true}
	return cfg.Validate()
}
