// Package config loads, defaults and validates the CallMQTT YAML configuration.
//
// Validation reports every problem at once rather than stopping at the first,
// because a user fixing their broker settings should not have to run the agent
// six times to discover six typos.
package config

import (
	_ "embed"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"gopkg.in/yaml.v3"

	"github.com/crs2007/callmqtt/internal/rules"
)

// Example is the annotated starter configuration written by `callmqtt init`.
// It is embedded so the binary is self-sufficient: a user who downloaded only
// the exe can still produce a working config.
//
//go:embed example.yaml
var Example []byte

// Config is the whole of CallMQTT's configuration.
type Config struct {
	App             App                 `yaml:"app"`
	Poll            Poll                `yaml:"poll"`
	Detection       Detection           `yaml:"detection"`
	AllowedNetworks []NetworkRule       `yaml:"allowed_networks"`
	MQTT            MQTT                `yaml:"mqtt"`
	Topics          Topics              `yaml:"topics"`
	Detectors       map[string]Detector `yaml:"detectors"`
	RulesFile       string              `yaml:"rules_file"`
	Logging         Logging             `yaml:"logging"`

	// passwordFromEnv records whether mqtt.password referenced ${VAR} in the
	// file. It can only be determined before expansion, so Parse captures it.
	passwordFromEnv bool
	// passwordFromKeychain records that mqtt.password was a keychain:<service>
	// reference (see keychain.go); keychainService is the <service> part.
	// Load swaps the reference for the secret, so these are all that is left
	// of it afterwards.
	passwordFromKeychain bool
	keychainService      string
}

// App identifies this machine.
type App struct {
	// DeviceID identifies this machine in MQTT topics. "auto" derives it from
	// the hostname.
	DeviceID string `yaml:"device_id"`
}

// Poll controls how often the agent looks at the world.
type Poll struct {
	DetectSeconds    int `yaml:"detect_seconds"`
	NetworkSeconds   int `yaml:"network_seconds"`
	HeartbeatSeconds int `yaml:"heartbeat_seconds"`
}

// Detect returns the detector poll interval.
func (p Poll) Detect() time.Duration { return time.Duration(p.DetectSeconds) * time.Second }

// Network returns the network check interval.
func (p Poll) Network() time.Duration { return time.Duration(p.NetworkSeconds) * time.Second }

// Heartbeat returns the interval at which current state is republished.
func (p Poll) Heartbeat() time.Duration { return time.Duration(p.HeartbeatSeconds) * time.Second }

// HeartbeatExpireSafetyFactor is the margin Home Assistant's expire_after
// keeps over heartbeat_seconds, so a heartbeat-fresh, perfectly healthy agent
// is never declared unavailable between beats.
//
// internal/mqtt/discovery.go's BuildDiscovery computes
// expire_after = heartbeat_seconds * HeartbeatExpireSafetyFactor and uses
// this exact constant, rather than a parallel magic number, so the two never
// drift apart. It lives here rather than in internal/mqtt because
// internal/mqtt already imports internal/config (see client.go), not the
// other way around.
const HeartbeatExpireSafetyFactor = 1.5

// minDetectCyclesBeforeExpire is how many detect_seconds cycles the
// expire_after window (heartbeat_seconds * HeartbeatExpireSafetyFactor) must
// comfortably outlast. Without this, a heartbeat interval that is technically
// valid on its own (>= 1s) but tiny relative to a much slower detect interval
// could let expire_after lapse between two real detect cycles, flapping the
// Home Assistant entity to unavailable even though the agent is healthy.
// Used only by Validate's cross-field check below.
const minDetectCyclesBeforeExpire = 2

// maxPollSeconds and maxDebounceSeconds bound the *_seconds fields well
// within int64 nanosecond range. Without an upper bound, a value above
// math.MaxInt64/1e9 (~9.2e9s, ~292 years) overflows the time.Duration
// multiplication in Detect/Network/Heartbeat/EnterDebounce/ExitDebounce,
// silently turning it negative — which panics in time.NewTicker at startup
// with nothing in the log on the GUI build, or (for a debounce) makes every
// candidate state transition accepted instantly. Neither bound is meant to
// be a meaningful operating point for this agent; they only need to be far
// below the overflow threshold.
const (
	maxPollSeconds     = 86400 // 24h
	maxDebounceSeconds = 3600  // 1h
)

// Detection holds the thresholds that turn a confidence score into a state.
//
// The debounces are deliberately asymmetric: entering a call should feel
// immediate, while leaving one is held briefly so that a brief reconnect or a
// camera toggle cannot flicker the light.
type Detection struct {
	ActiveThreshold      float64 `yaml:"active_threshold"`
	InactiveThreshold    float64 `yaml:"inactive_threshold"`
	EnterDebounceSeconds int     `yaml:"enter_debounce_seconds"`
	ExitDebounceSeconds  int     `yaml:"exit_debounce_seconds"`
}

// EnterDebounce returns how long an active reading must persist before it counts.
func (d Detection) EnterDebounce() time.Duration {
	return time.Duration(d.EnterDebounceSeconds) * time.Second
}

// ExitDebounce returns how long an inactive reading must persist before it counts.
func (d Detection) ExitDebounce() time.Duration {
	return time.Duration(d.ExitDebounceSeconds) * time.Second
}

// NetworkRule describes one network on which publishing is permitted.
// The fields are alternatives: matching any one of them matches the rule.
// omitempty keeps the file tidy when the tray rewrites the allow-list: a rule
// matched purely by subnet should not sprout three empty lists.
type NetworkRule struct {
	Name     string   `yaml:"name"`
	SSIDs    []string `yaml:"ssids,omitempty"`
	BSSIDs   []string `yaml:"bssids,omitempty"`
	CIDRs    []string `yaml:"cidrs,omitempty"`
	Gateways []string `yaml:"gateways,omitempty"`
}

// MQTT holds broker connection settings.
type MQTT struct {
	Host      string    `yaml:"host"`
	Port      int       `yaml:"port"`
	Username  string    `yaml:"username"`
	Password  string    `yaml:"password"`
	ClientID  string    `yaml:"client_id"`
	QoS       byte      `yaml:"qos"`
	Retain    bool      `yaml:"retain"`
	TLS       TLS       `yaml:"tls"`
	Discovery Discovery `yaml:"discovery"`
	// PublishMeetingTitle includes a recognized Teams meeting title in MQTT state.
	PublishMeetingTitle bool `yaml:"publish_meeting_title,omitempty"`
}

// TLS controls transport security to the broker.
type TLS struct {
	Enabled            bool `yaml:"enabled"`
	InsecureSkipVerify bool `yaml:"insecure_skip_verify"`

	// CAFile, if set, is a PEM file whose certificates are trusted for
	// verifying the broker, in addition to the system trust store. This is
	// the preferred way to talk to a broker with a self-signed or
	// private-CA-issued certificate — it keeps verification honest, unlike
	// InsecureSkipVerify, which turns it off entirely. Relative to this
	// config file's directory, the same as rules_file.
	CAFile string `yaml:"ca_file"`
	// CertFile and KeyFile, if both set, are a PEM certificate and private
	// key presented to the broker for client-certificate authentication.
	// Optional: most setups only need the broker to prove itself to the
	// client (CAFile, or the system trust store), not the other way round.
	// Both must be set together, or neither — see Validate. Relative to this
	// config file's directory, the same as rules_file.
	CertFile string `yaml:"cert_file"`
	KeyFile  string `yaml:"key_file"`
}

// Discovery controls Home Assistant MQTT Discovery, which creates the
// binary_sensor entity automatically so no hand-written HA YAML is needed.
type Discovery struct {
	Enabled bool   `yaml:"enabled"`
	Prefix  string `yaml:"prefix"`
}

// Topics names the two topics the agent publishes to.
type Topics struct {
	State        string `yaml:"state"`
	Availability string `yaml:"availability"`
}

// Detector switches one application's detection on or off.
type Detector struct {
	Enabled bool `yaml:"enabled"`
}

// Logging controls log verbosity and destination.
type Logging struct {
	Level string `yaml:"level"`
	File  string `yaml:"file"`
}

// envPattern matches ${NAME} only. A bare $NAME is left alone so that Windows
// paths and detection regexes in the config cannot be mangled by accident.
var envPattern = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)

// expandField replaces every ${NAME} in value with the environment value, or
// with the empty string if unset (Validate then catches the resulting empty
// required field, which gives a better message than "unknown variable"
// would). field is used only in the warning log line: an unset variable
// otherwise fails silently and empty, which is how people spend an hour on
// "auth failed".
//
// This runs on already-parsed string fields, never on the raw YAML source —
// substituting into the source before parsing let a password containing a
// YAML metacharacter (#, ": ", a leading */&/[, a newline) truncate itself or
// corrupt the document.
func expandField(field, value string) string {
	return envPattern.ReplaceAllStringFunc(value, func(match string) string {
		name := envPattern.FindStringSubmatch(match)[1]
		val, ok := os.LookupEnv(name)
		if !ok {
			slog.Warn("config: environment variable referenced but not set", "field", field, "variable", name)
		}
		return val
	})
}

// Load reads, defaults and validates the configuration at path.
//
// Unlike Parse, Load knows where the config file lives, so it is also
// responsible for resolving the handful of fields that are allowed to be
// written relative to that directory rather than to whatever directory the
// process happens to be started from — the TLS PEM files, the same way
// cmd/callmqtt resolves rules_file relative to the config path.
func Load(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config %s: %w", path, err)
	}
	cfg, err := Parse(raw)
	if err != nil {
		// Save keeps the previous generation at path+backupSuffix, so a
		// config that fails to parse here — e.g. left empty or truncated by
		// a power loss mid-write — is not necessarily the user's only copy.
		// Only mention it when it actually exists; most parse failures are
		// just a hand-edit typo with no backup involved at all.
		if _, statErr := os.Stat(path + backupSuffix); statErr == nil {
			return nil, fmt.Errorf("%w (a previous version is available at %s)", err, path+backupSuffix)
		}
		return nil, err
	}

	// Only Load resolves a keychain: password: Parse also validates what
	// Save is about to write, and that must not call out to the keychain.
	if err := cfg.resolveKeychain(); err != nil {
		return nil, err
	}

	baseDir := filepath.Dir(path)
	cfg.MQTT.TLS.CAFile = resolveRelative(baseDir, cfg.MQTT.TLS.CAFile)
	cfg.MQTT.TLS.CertFile = resolveRelative(baseDir, cfg.MQTT.TLS.CertFile)
	cfg.MQTT.TLS.KeyFile = resolveRelative(baseDir, cfg.MQTT.TLS.KeyFile)

	return cfg, nil
}

// resolveRelative joins path onto baseDir, unless path is empty or already
// absolute. It exists so mqtt.tls.ca_file, cert_file and key_file can be
// written relative to config.yaml, the same convention rules_file already
// uses (see cmd/callmqtt's loadRules).
func resolveRelative(baseDir, path string) string {
	if path == "" || filepath.IsAbs(path) {
		return path
	}
	return filepath.Join(baseDir, path)
}

// Parse defaults and validates an in-memory configuration. Load is the usual
// entry point; Parse exists so that tests need no temporary files.
func Parse(raw []byte) (*Config, error) {
	return parse(raw, true)
}

func parse(raw []byte, persist bool) (*Config, error) {
	cfg, err := decode(raw, persist)
	if err != nil {
		return nil, err
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

func decode(raw []byte, persist bool) (*Config, error) {
	cfg := Defaults()
	if err := yaml.Unmarshal(raw, cfg); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	// passwordFromEnv must be read before expansion below overwrites it.
	cfg.passwordFromEnv = envPattern.MatchString(cfg.MQTT.Password)
	cfg.parseKeychainRef()

	// ${VAR} is expanded only in the fields where an environment override
	// makes sense, and only after YAML parsing has already tokenized the
	// file — so a value containing #, ": ", a leading */&/[, or a newline
	// can never be mistaken for YAML syntax.
	cfg.MQTT.Host = expandField("mqtt.host", cfg.MQTT.Host)
	cfg.MQTT.Username = expandField("mqtt.username", cfg.MQTT.Username)
	if !cfg.passwordFromKeychain {
		cfg.MQTT.Password = expandField("mqtt.password", cfg.MQTT.Password)
	}
	cfg.MQTT.ClientID = expandField("mqtt.client_id", cfg.MQTT.ClientID)
	cfg.Logging.File = expandField("logging.file", cfg.Logging.File)
	cfg.RulesFile = expandField("rules_file", cfg.RulesFile)
	cfg.MQTT.TLS.CAFile = expandField("mqtt.tls.ca_file", cfg.MQTT.TLS.CAFile)
	cfg.MQTT.TLS.CertFile = expandField("mqtt.tls.cert_file", cfg.MQTT.TLS.CertFile)
	cfg.MQTT.TLS.KeyFile = expandField("mqtt.tls.key_file", cfg.MQTT.TLS.KeyFile)

	if persist {
		cfg.applyDerivedDefaults()
	} else {
		cfg.applyDerivedDefaultsWithSuffix(readOnlyInstallSuffix)
	}
	return cfg, nil
}

// Defaults returns a configuration that needs only an MQTT host and one
// allowed network to be usable.
func Defaults() *Config {
	return &Config{
		App:  App{DeviceID: "auto"},
		Poll: Poll{DetectSeconds: 2, NetworkSeconds: 10, HeartbeatSeconds: 60},
		Detection: Detection{
			ActiveThreshold:      0.70,
			InactiveThreshold:    0.30,
			EnterDebounceSeconds: 2,
			ExitDebounceSeconds:  8,
		},
		MQTT: MQTT{
			Port:      1883,
			QoS:       1,
			Retain:    true,
			Discovery: Discovery{Enabled: true, Prefix: "homeassistant"},
		},
		Topics: Topics{
			State:        "desktop-presence/{device_id}/call",
			Availability: "desktop-presence/{device_id}/availability",
		},
		Detectors: map[string]Detector{
			"teams": {Enabled: true},
			"zoom":  {Enabled: true},
			"slack": {Enabled: true},
			"meet":  {Enabled: true},
		},
		Logging: Logging{Level: "info"},
	}
}

// applyDerivedDefaults fills in values that depend on the host or on other
// fields, and can therefore only be computed after parsing.
func (c *Config) applyDerivedDefaults() {
	c.applyDerivedDefaultsWithSuffix(installSuffix)
}

func (c *Config) applyDerivedDefaultsWithSuffix(suffix func() string) {
	if c.App.DeviceID == "" || strings.EqualFold(c.App.DeviceID, "auto") {
		c.App.DeviceID = autoDeviceID()
	} else {
		// A hand-written device_id goes into MQTT topics and the Home
		// Assistant entity id, so it gets the same treatment as a derived one.
		c.App.DeviceID = slugify(c.App.DeviceID)
	}
	if c.MQTT.ClientID == "" {
		// The suffix keeps two installs with the same device id (duplicate
		// hostnames, two user sessions) from taking over each other's broker
		// session. Topics keep the plain device id.
		c.MQTT.ClientID = "callmqtt-" + c.App.DeviceID + "-" + suffix()
	}
	if c.Logging.File == "" {
		if dir, err := os.UserConfigDir(); err == nil {
			c.Logging.File = filepath.Join(dir, "callmqtt", "callmqtt.log")
		}
	}
	c.Topics.State = c.resolveTopic(c.Topics.State)
	c.Topics.Availability = c.resolveTopic(c.Topics.Availability)
}

func (c *Config) resolveTopic(topic string) string {
	return strings.ReplaceAll(topic, "{device_id}", c.App.DeviceID)
}

// AutoDeviceID reports the identifier this machine would use when device_id
// is "auto". Exposed so `callmqtt init` can tell the user which machine the
// topics and Home Assistant entity will belong to.
func AutoDeviceID() string { return autoDeviceID() }

// autoDeviceID derives a topic-safe identifier from the hostname.
func autoDeviceID() string {
	host, err := os.Hostname()
	if err != nil || host == "" {
		return "unknown-host"
	}
	return deviceIDFromHost(host)
}

// deviceIDFromHost slugifies a hostname. One with no ASCII letters or digits
// (Hebrew, Cyrillic, CJK) slugifies to nothing; fall back rather than failing
// the default config.
func deviceIDFromHost(host string) string {
	if id := slugify(host); id != "" {
		return id
	}
	return "unknown-host"
}

// slugify reduces a string to lowercase alphanumerics and single hyphens, so
// it is safe to embed in an MQTT topic and in a Home Assistant entity id.
func slugify(s string) string {
	var b strings.Builder
	// lastWasSep tracks whether a hyphen should be suppressed: either nothing
	// has been written yet, or the last rune written was already a hyphen.
	// Starting true covers "nothing written yet" so a leading separator run
	// never produces a leading hyphen, exactly as checking b.String() != ""
	// did before.
	lastWasSep := true
	for _, r := range strings.ToLower(s) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
			lastWasSep = false
		default:
			// Collapse any run of separators into a single hyphen. Checking
			// lastWasSep instead of re-deriving it from b.String() keeps this
			// O(1) per rune instead of O(n): Builder.String() copies the
			// accumulated bytes on every call, which made a long run of
			// separators quadratic.
			if !lastWasSep {
				b.WriteRune('-')
				lastWasSep = true
			}
		}
	}
	return strings.Trim(b.String(), "-")
}

// validateBrokerHost rejects mqtt.host values that would build a wrong broker
// address: a scheme, port or path, whitespace, or URL delimiters. A colon is
// only allowed as part of an IPv6 literal, with or without brackets.
func validateBrokerHost(h string) error {
	bad := errors.New("mqtt.host must be a host name or IP address only, no scheme, port or path")
	if strings.ContainsAny(h, " \t\r\n/\\#?@") {
		return bad
	}
	if strings.ContainsAny(h, ":[]") {
		lit := h
		if strings.HasPrefix(lit, "[") && strings.HasSuffix(lit, "]") {
			lit = lit[1 : len(lit)-1]
		}
		if a, err := netip.ParseAddr(lit); err != nil || !a.Is6() {
			return bad
		}
	}
	return nil
}

// validateTopicName rejects strings that are not legal MQTT topic names for
// PUBLISH. The broker answers a bad one with a protocol-error DISCONNECT, which
// the agent would otherwise retry forever (MQTT v5 §3.3.2.1, §1.5.4).
func validateTopicName(t string) error {
	switch {
	case len(t) > 65535:
		return errors.New("is longer than the 65535-byte MQTT limit")
	case !utf8.ValidString(t):
		return errors.New("is not valid UTF-8")
	case strings.ContainsAny(t, "+#"):
		return errors.New("must not contain the wildcards '+' or '#'; a publish topic is not a subscription filter")
	case strings.HasPrefix(t, "$"):
		return errors.New("must not start with '$'; those topics are reserved for the broker")
	}
	for _, r := range t {
		if unicode.IsControl(r) {
			return fmt.Errorf("must not contain control character U+%04X", r)
		}
	}
	return nil
}

// Validate reports every problem with the configuration at once.
func (c *Config) Validate() error {
	var problems []error
	add := func(format string, args ...any) {
		problems = append(problems, fmt.Errorf(format, args...))
	}

	if c.App.DeviceID == "" {
		add("device_id resolves to empty; set app.device_id explicitly")
	}

	if c.MQTT.Host == "" {
		add("mqtt.host is required")
	} else if err := validateBrokerHost(c.MQTT.Host); err != nil {
		add("%v", err)
	}
	if c.MQTT.Port < 1 || c.MQTT.Port > 65535 {
		add("mqtt.port %d is out of range 1-65535", c.MQTT.Port)
	}
	if c.MQTT.QoS > 2 {
		add("mqtt.qos %d is out of range 0-2", c.MQTT.QoS)
	}
	if c.MQTT.Discovery.Enabled && c.MQTT.Discovery.Prefix == "" {
		add("mqtt.discovery.prefix is required when discovery is enabled")
	}
	if c.MQTT.Discovery.Prefix != "" {
		if err := validateTopicName(c.MQTT.Discovery.Prefix); err != nil {
			add("mqtt.discovery.prefix %q: %v", c.MQTT.Discovery.Prefix, err)
		} else if strings.HasPrefix(c.MQTT.Discovery.Prefix, "/") || strings.HasSuffix(c.MQTT.Discovery.Prefix, "/") {
			add("mqtt.discovery.prefix %q must not start or end with '/'", c.MQTT.Discovery.Prefix)
		}
	}
	c.validateKeychainRef(add)
	if (c.MQTT.TLS.CertFile == "") != (c.MQTT.TLS.KeyFile == "") {
		add("mqtt.tls.cert_file and mqtt.tls.key_file must both be set, or both left empty")
	}

	if c.Topics.State == "" {
		add("topics.state is required")
	} else if err := validateTopicName(c.Topics.State); err != nil {
		add("topics.state %q: %v", c.Topics.State, err)
	}
	if c.Topics.Availability == "" {
		add("topics.availability is required")
	} else if err := validateTopicName(c.Topics.Availability); err != nil {
		add("topics.availability %q: %v", c.Topics.Availability, err)
	}
	if c.Topics.State != "" && c.Topics.State == c.Topics.Availability {
		add("topics.state and topics.availability must differ")
	}

	// An empty allow-list denies everything. That is the safe direction to
	// fail, but in a file the user wrote by hand it is almost always a
	// mistake, so it is reported rather than silently honoured.
	if len(c.AllowedNetworks) == 0 {
		add("allowed_networks is empty, so nothing would ever be published")
	}
	for i, rule := range c.AllowedNetworks {
		label := rule.Name
		if label == "" {
			label = fmt.Sprintf("#%d", i)
			add("allowed_networks[%d].name is required", i)
		}
		if len(rule.SSIDs)+len(rule.BSSIDs)+len(rule.CIDRs)+len(rule.Gateways) == 0 {
			add("allowed_networks %q has no ssids, bssids, cidrs or gateways to match on", label)
		}
		for _, cidr := range rule.CIDRs {
			prefix, err := netip.ParsePrefix(cidr)
			if err != nil {
				add("allowed_networks %q: invalid cidr %q", label, cidr)
				continue
			}
			// A prefix this broad contains every network the machine could
			// plausibly join, so the rule would publish from anywhere while
			// the tray still names it as if it identified one place.
			if ClassifyCIDR(prefix) == CIDRTooWide {
				add("allowed_networks %q: cidr %q is too wide to identify a network (it must be at least /%d for IPv4, /%d for IPv6)",
					label, cidr, minIPv4Bits, minIPv6Bits)
			}
		}
		for _, gw := range rule.Gateways {
			if _, err := netip.ParseAddr(gw); err != nil {
				add("allowed_networks %q: invalid gateway address %q", label, gw)
			}
		}
	}

	if c.Detection.ActiveThreshold <= 0 || c.Detection.ActiveThreshold > 1 {
		add("detection.active_threshold %v must be within (0, 1]", c.Detection.ActiveThreshold)
	}
	if c.Detection.InactiveThreshold < 0 || c.Detection.InactiveThreshold >= 1 {
		add("detection.inactive_threshold %v must be within [0, 1)", c.Detection.InactiveThreshold)
	}
	if c.Detection.InactiveThreshold >= c.Detection.ActiveThreshold {
		add("detection.inactive_threshold %v must be below active_threshold %v",
			c.Detection.InactiveThreshold, c.Detection.ActiveThreshold)
	}
	if c.Detection.EnterDebounceSeconds < 0 {
		add("detection.enter_debounce_seconds must not be negative")
	}
	if c.Detection.EnterDebounceSeconds > maxDebounceSeconds {
		add("detection.enter_debounce_seconds must be at most %d", maxDebounceSeconds)
	}
	if c.Detection.ExitDebounceSeconds < 0 {
		add("detection.exit_debounce_seconds must not be negative")
	}
	if c.Detection.ExitDebounceSeconds > maxDebounceSeconds {
		add("detection.exit_debounce_seconds must be at most %d", maxDebounceSeconds)
	}

	if c.Poll.DetectSeconds < 1 {
		add("poll.detect_seconds must be at least 1")
	}
	if c.Poll.DetectSeconds > maxPollSeconds {
		add("poll.detect_seconds must be at most %d", maxPollSeconds)
	}
	if c.Poll.NetworkSeconds < 1 {
		add("poll.network_seconds must be at least 1")
	}
	if c.Poll.NetworkSeconds > maxPollSeconds {
		add("poll.network_seconds must be at most %d", maxPollSeconds)
	}
	if c.Poll.HeartbeatSeconds < 1 {
		add("poll.heartbeat_seconds must be at least 1")
	}
	if c.Poll.HeartbeatSeconds > maxPollSeconds {
		add("poll.heartbeat_seconds must be at most %d", maxPollSeconds)
	}
	// Cross-field, on top of the per-field minimums above: not currently
	// reachable with the defaults or their individual minimums alone, but
	// nothing stops a user setting a low heartbeat_seconds alongside a
	// relatively high detect_seconds. Ties heartbeat_seconds to
	// detect_seconds the same way internal/mqtt/discovery.go's
	// BuildDiscovery ties expire_after to heartbeat_seconds, so the two
	// packages' notions of "comfortably outlasts" stay in step.
	if float64(c.Poll.HeartbeatSeconds)*HeartbeatExpireSafetyFactor < float64(c.Poll.DetectSeconds)*minDetectCyclesBeforeExpire {
		add("poll.heartbeat_seconds (%d) is too low relative to poll.detect_seconds (%d); "+
			"Home Assistant's expire_after window could lapse between detect cycles — "+
			"raise heartbeat_seconds or lower detect_seconds",
			c.Poll.HeartbeatSeconds, c.Poll.DetectSeconds)
	}

	switch strings.ToLower(c.Logging.Level) {
	case "debug", "info", "warn", "error":
	default:
		add("logging.level %q must be one of debug, info, warn, error", c.Logging.Level)
	}

	if len(c.EnabledDetectors()) == 0 {
		add("no detectors are enabled, so no call could ever be detected")
	}

	// rules.Default() parses an embedded, compile-time-fixed YAML, so it
	// failing here would mean the binary itself is broken, not the user's
	// config. Skip the typo check in that case rather than mask it as a
	// config problem.
	if rulesCfg, err := rules.Default(); err == nil {
		known := make(map[string]bool, len(rulesCfg.Rules))
		for _, rule := range rulesCfg.Rules {
			known[rule.App] = true
		}
		names := make([]string, 0, len(c.Detectors))
		for name := range c.Detectors {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			if !known[name] {
				add("detectors.%s does not match a known detection rule (typo?)", name)
			}
		}
	}

	return errors.Join(problems...)
}

// EnabledDetectors returns the names of the detectors the user has switched on.
func (c *Config) EnabledDetectors() []string {
	names := make([]string, 0, len(c.Detectors))
	for name, d := range c.Detectors {
		if d.Enabled {
			names = append(names, name)
		}
	}
	return names
}

// PasswordIsLiteral reports whether the MQTT password was written directly into
// the config file rather than referenced from the environment or the macOS
// keychain. Callers warn on this; it is not an error, because it is a
// defensible choice on a single-user machine.
func (c *Config) PasswordIsLiteral() bool {
	return c.MQTT.Password != "" && !c.passwordFromEnv && !c.passwordFromKeychain
}

// Redacted returns a copy of the configuration that is safe to print or log.
func (c *Config) Redacted() Config {
	clone := *c
	if clone.MQTT.Password != "" {
		clone.MQTT.Password = "********"
	}
	return clone
}

// Warnings reports configuration choices that are valid but weaken the
// privacy gate. Validate leaves them to the caller, like PasswordIsLiteral,
// so they can reach the log file (or --validate-config's output) rather than
// whatever slog default happens to be installed when the config is parsed.
func (c *Config) Warnings() []string {
	var warnings []string
	for i, rule := range c.AllowedNetworks {
		label := rule.Name
		if label == "" {
			label = fmt.Sprintf("#%d", i)
		}
		for _, cidr := range rule.CIDRs {
			prefix, err := netip.ParsePrefix(cidr)
			if err != nil || ClassifyCIDR(prefix) != CIDRWide {
				continue
			}
			warnings = append(warnings, fmt.Sprintf(
				"allowed_networks %q: cidr %q is very wide (shorter than /%d for IPv4, /%d for IPv6), so unrelated networks inside it, such as a hotel, office or VPN, count as allowed",
				label, cidr, wideIPv4Bits, wideIPv6Bits))
		}
	}
	return warnings
}

// CIDRWidth classifies how much of the address space an allowed_networks
// prefix covers.
type CIDRWidth int

const (
	// CIDRNormal is narrow enough to plausibly identify one network.
	CIDRNormal CIDRWidth = iota
	// CIDRWide is broader than a typical home LAN — the RFC 1918 blocks
	// every hotel, office and hotspot also uses. Accepted, with a warning.
	CIDRWide
	// CIDRTooWide covers so much of the address space that it identifies
	// nothing. Rejected by Validate.
	CIDRTooWide
)

const (
	minIPv4Bits  = 8
	wideIPv4Bits = 16
	minIPv6Bits  = 32
	wideIPv6Bits = 48
)

// ClassifyCIDR reports how wide p is: shorter than /8 (IPv4) or /32 (IPv6)
// is too wide, shorter than /16 or /48 is wide. An IPv4-mapped IPv6 prefix
// (::ffff:a.b.c.d/n) is judged by its IPv4 portion.
func ClassifyCIDR(p netip.Prefix) CIDRWidth {
	bits := p.Bits()
	minBits, wideBits := minIPv6Bits, wideIPv6Bits
	switch {
	case p.Addr().Is4():
		minBits, wideBits = minIPv4Bits, wideIPv4Bits
	case p.Addr().Is4In6():
		// Shorter than /96 spans more than the mapped range, so it goes
		// negative and is judged too wide.
		bits -= 96
		minBits, wideBits = minIPv4Bits, wideIPv4Bits
	}
	switch {
	case bits < minBits:
		return CIDRTooWide
	case bits < wideBits:
		return CIDRWide
	default:
		return CIDRNormal
	}
}
