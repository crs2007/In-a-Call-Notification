// Command callmqtt detects whether you are in a Zoom, Teams or Slack call and
// publishes that state to a local MQTT broker, so Home Assistant can drive a
// "do not disturb" light for exactly as long as the call lasts.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/crs2007/callmqtt/internal/config"
	"github.com/crs2007/callmqtt/internal/detectors"
	"github.com/crs2007/callmqtt/internal/engine"
	"github.com/crs2007/callmqtt/internal/model"
	"github.com/crs2007/callmqtt/internal/mqtt"
	"github.com/crs2007/callmqtt/internal/network"
	"github.com/crs2007/callmqtt/internal/probe"
	"github.com/crs2007/callmqtt/internal/rules"
	"github.com/crs2007/callmqtt/internal/simulate"
	"github.com/crs2007/callmqtt/internal/supervisor"
)

// version is overridden at build time with -ldflags "-X main.version=2026.12.17.0".
var version = "dev"

// appTitle is the user-facing name: the title of every dialog the GUI build
// pops, and what the first-launch smoke test looks for on screen.
const appTitle = "In a Call Notification"

type flags struct {
	configPath     string
	debug          bool
	validateConfig bool
	printConfig    bool
	once           bool
	simulate       bool
	probe          bool
	probeCount     int
	probeOut       string
	showVersion    bool
}

func main() {
	if err := run(); err != nil {
		// A failed write means nobody could see it — the Windows GUI build
		// launched by a double-click has no stderr at all — so it goes in a
		// dialog instead. On macOS the write to a Finder- or login-launched
		// app's /dev/null succeeds just as invisibly, so there the test is
		// whether a terminal is attached (see consoleAttached). Otherwise
		// the text is already in front of whoever ran us and no dialog pops.
		if _, werr := fmt.Fprintln(os.Stderr, appTitle+":", err); needDialog(werr, consoleAttached()) {
			reportError(err)
		}
		os.Exit(1)
	}
}

// needDialog reports whether a message just printed must also be shown in a
// dialog: when printing it failed, or when no console is attached to see it.
func needDialog(writeErr error, console bool) bool {
	return writeErr != nil || !console
}

func run() error {
	var f flags
	flag.StringVar(&f.configPath, "config", defaultConfigPath(), "path to config.yaml")
	flag.BoolVar(&f.debug, "debug", false, "log every poll to stderr")
	flag.BoolVar(&f.validateConfig, "validate-config", false, "check the config and exit")
	flag.BoolVar(&f.printConfig, "print-config", false, "print the effective config, secrets redacted, and exit")
	flag.BoolVar(&f.once, "once", false, "run one detection cycle, print the result, and exit")
	flag.BoolVar(&f.simulate, "simulate", false, "fake a call every 30s, to test a Home Assistant automation without joining one")
	flag.BoolVar(&f.probe, "probe", false, "dump visible window titles and microphone/camera owners to a file, then exit (contains window titles)")
	flag.IntVar(&f.probeCount, "count", 15, "number of snapshots --probe takes, 2s apart")
	flag.StringVar(&f.probeOut, "probe-out", "", "file --probe writes to (default: probe-<timestamp>.txt next to the config)")
	flag.BoolVar(&f.showVersion, "version", false, "print the version and exit")
	flag.Usage = usage
	flag.Parse()

	if f.showVersion {
		fmt.Println("In a Call Notification", version)
		return nil
	}

	configPath, err := absolutePath(f.configPath)
	if err != nil {
		return err
	}
	f.configPath = configPath

	// Only a non-default config is worth baking into the autostart entry; the
	// default is found again at login anyway.
	if defaultPath, err := absolutePath(defaultConfigPath()); err != nil || !strings.EqualFold(defaultPath, configPath) {
		startupConfigPath = configPath
	}

	if f.probe {
		return runProbe(probeContext(), f)
	}

	if flag.Arg(0) == "startup" {
		return startupCommand(flag.Arg(1))
	}

	if flag.Arg(0) == "init" {
		return initConfig(f.configPath)
	}

	// Only a plain launch bootstraps a missing config; the inspection flags
	// answer questions about what is there and must not create anything.
	cfg, cancelled, err := loadLaunchConfig(f)
	if err != nil {
		return err
	}
	if cancelled {
		return nil
	}
	cfg.Logging.File, err = absolutePath(cfg.Logging.File)
	if err != nil {
		return fmt.Errorf("resolve log path: %w", err)
	}

	if f.validateConfig {
		if err := network.CheckConfig(cfg); err != nil {
			return err
		}
		warnings := cfg.Warnings()
		if len(warnings) == 0 {
			fmt.Printf("%s is valid\n", f.configPath)
			return nil
		}
		fmt.Printf("%s is valid, with warnings:\n", f.configPath)
		for _, w := range warnings {
			fmt.Printf("  - %s\n", w)
		}
		return nil
	}
	if f.printConfig {
		return printConfig(cfg)
	}

	log, closeLog, err := newLogger(cfg, f.debug)
	if err != nil {
		return err
	}
	defer closeLog()
	// The tray library and platform adapters log through slog's default
	// logger. Without this, their output — e.g. the shell rejecting a tray
	// icon update — goes to a stderr no GUI build has.
	slog.SetDefault(log)

	if cfg.PasswordIsLiteral() {
		log.Warn("mqtt password is written directly in the config file; " + literalPasswordAdvice)
	}
	for _, w := range cfg.Warnings() {
		log.Warn("config: " + w)
	}

	// Signals are handled before anything connects, so an interrupt during a
	// slow broker connection still shuts down cleanly.
	//
	// This only reaches the process from a console: a -H=windowsgui tray
	// build has no console to send Ctrl-C from, and Windows has no SIGTERM
	// equivalent (WM_CLOSE/logoff handling is out of scope). If a signal
	// does arrive in a tray build, tray.Run watches this same ctx and quits
	// the message loop the same way its own "Quit" menu item does.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if f.once {
		detectors, err := buildDetectors(cfg, f)
		if err != nil {
			return err
		}
		return runOnce(ctx, cfg, log, detectors)
	}

	return runAgent(ctx, cfg, log, f)
}

// runAgent runs the supervisor — engine plus MQTT client, rebuildable live —
// and, in a tray build, the tray UI on top of it. detectors and the publisher
// are rebuilt by the supervisor on every config reload, so the closures here
// are the only place that needs to know how to build them.
func runAgent(ctx context.Context, cfg *config.Config, log *slog.Logger, f flags) error {
	agentRunning = true
	sup := supervisor.New(supervisor.Options{
		Logger:  log,
		Version: version,
		Checker: network.LocalChecker{},
		NewDetectors: func(cfg *config.Config) ([]model.Detector, error) {
			return buildDetectors(cfg, f)
		},
		NewPublisher: func(ctx context.Context, cfg *config.Config, log *slog.Logger, version string) (supervisor.Publisher, error) {
			return mqtt.New(ctx, mqtt.Options{Config: cfg, Logger: log, Version: version})
		},
	})

	if err := sup.Start(ctx, cfg); err != nil {
		return err
	}

	log.Info("In a Call Notification started",
		"version", version, "device_id", cfg.App.DeviceID,
		"broker", fmt.Sprintf("%s:%d", cfg.MQTT.Host, cfg.MQTT.Port))

	offerScreenRecording(log, f.configPath)

	uiErr := runUI(ctx, sup, log, f.configPath, cfg.Logging.File)

	// Shutdown gets its own context: ctx may already be cancelled (SIGINT, or
	// the tray's Quit), and publishing "offline" on the way out is what
	// releases the light immediately instead of waiting for the heartbeat to
	// lapse.
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := sup.Close(shutdownCtx); err != nil {
		log.Warn("shutdown", "error", err)
	}
	log.Info("In a Call Notification stopped")

	if errors.Is(uiErr, context.Canceled) {
		return nil
	}
	return uiErr
}

// runOnce evaluates once and prints what it found, without touching the
// broker. It is the quickest way to check wiring on a new machine.
func runOnce(ctx context.Context, cfg *config.Config, log *slog.Logger, detectors []model.Detector) error {
	eng, err := engine.New(engine.Options{
		Config:    cfg,
		Logger:    log,
		Detectors: detectors,
		Checker:   network.LocalChecker{},
		Publisher: discardPublisher{},
	})
	if err != nil {
		return err
	}

	eng.Evaluate(ctx, time.Now())
	s := eng.Status()

	fmt.Printf("state:      %s\n", s.State)
	if s.App != "" {
		fmt.Printf("app:        %s\n", s.App)
	}
	fmt.Printf("confidence: %.2f\n", s.Confidence)
	fmt.Printf("interface:  %s\n", orDash(s.Network.Interface))
	fmt.Printf("address:    %s\n", orDash(addrString(s.Network)))
	fmt.Printf("network:    %s\n", orDash(s.NetworkRule))
	fmt.Printf("publishing: %v\n", s.Allowed)
	if len(s.Reasons) > 0 {
		fmt.Printf("reasons:    %v\n", s.Reasons)
	}
	return nil
}

func probeContext() context.Context {
	ctx, _ := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	return ctx
}

// runProbe is the opt-in diagnostic behind the FAQ's missed-call advice. The
// release build has no console, so output goes to a file as well as stdout.
// The file contains window titles; the banner at its top says so.
func runProbe(ctx context.Context, f flags) error {
	if f.probeCount < 1 {
		return errors.New("--count must be at least 1")
	}
	out := f.probeOut
	if out == "" {
		out = filepath.Join(filepath.Dir(f.configPath), "probe-"+time.Now().Format("20060102-150405")+".txt")
	}
	file, err := os.Create(out)
	if err != nil {
		return fmt.Errorf("create probe file: %w", err)
	}
	defer file.Close()

	fmt.Printf("probing %d times, 2s apart; join or leave the call now.\nWriting %s (contains window titles; review before sharing)\n", f.probeCount, out)
	probe.Run(io.MultiWriter(os.Stdout, file), f.probeCount, 2*time.Second, ctx.Done())
	return nil
}

func usage() {
	fmt.Fprintf(os.Stderr, `In a Call Notification %s - publish desktop call presence to MQTT

Usage:
  callmqtt [flags]              run the agent
  callmqtt init                 write a starter config and print where it went
  callmqtt startup enable       launch callmqtt at login
  callmqtt startup disable      stop launching callmqtt at login
  callmqtt startup status       report whether start-at-login is enabled

Flags:
`, version)
	flag.PrintDefaults()
}

// startupConfigPath is the --config to bake into the autostart entry, or ""
// when the default config path is in use. Set once in run().
var startupConfigPath string

// agentRunning is set once runAgent starts, before the tray exists, so the
// startup adapter can tell the tray's "Start at login" checkbox in a running
// agent apart from the `callmqtt startup` CLI. Only macOS acts on it (see
// startup_darwin.go).
var agentRunning bool

// startupCommand implements `callmqtt startup enable|disable|status`. It
// talks to the same build-tag-selected adapter the tray uses, so the CLI and
// the tray checkbox can never disagree about how autostart is wired up.
func startupCommand(action string) error {
	switch action {
	case "enable":
		if err := startup.Enable(); err != nil {
			return fmt.Errorf("enable start at login: %w", err)
		}
		fmt.Println("start at login: enabled")
		return nil
	case "disable":
		if err := startup.Disable(); err != nil {
			return fmt.Errorf("disable start at login: %w", err)
		}
		fmt.Println("start at login: disabled")
		return nil
	case "status":
		enabled, stale, target, err := startup.Status()
		if err != nil {
			return fmt.Errorf("check start at login: %w", err)
		}
		if enabled && stale {
			fmt.Printf("start at login: disabled (stale: points to %s; run `callmqtt startup enable` to repair)\n", target)
		} else if enabled {
			fmt.Println("start at login: enabled")
		} else {
			fmt.Println("start at login: disabled")
		}
		return nil
	default:
		return fmt.Errorf("usage: callmqtt startup enable|disable|status")
	}
}

// loadConfig loads the config at path. When there is no file there and
// bootstrap is set, it writes the starter config in its place and returns an
// error saying so: on a fresh install the shipped exe is double-clicked with
// no config anywhere, and "wrote you one, now edit it" is the one message
// that first launch can usefully produce. The error is deliberate — the
// starter holds placeholder values (a broker address, a subnet) that must
// be edited before the agent could do anything but fail to connect, so it
// is not loaded. The GUI build shows the error in a MessageBox; see main.
//
// With bootstrap unset a missing file is the plain error it always was.
func loadConfig(path string, bootstrap bool) (*config.Config, error) {
	cfg, err := config.Load(path)
	if err == nil || !os.IsNotExist(errors.Unwrap(err)) {
		return cfg, err
	}
	if !bootstrap {
		return nil, fmt.Errorf("no config at %s\n\nRun `callmqtt init` to create a starter config, then edit it", path)
	}
	if err := writeStarterConfig(path); err != nil {
		return nil, fmt.Errorf("no config at %s, and could not write a starter one: %w", path, err)
	}
	return nil, fmt.Errorf(`no config yet, so a starter one was written to:

  %s

Edit that file and set:
  mqtt.host          your broker's address
  mqtt.username      if your broker requires one
  allowed_networks   the subnets you are willing to publish from

then start %s again.`, path, appTitle)
}

// writeStarterConfig writes the annotated example config to path, refusing
// to overwrite anything that is already there.
func writeStarterConfig(path string) error {
	if _, err := os.Stat(path); err == nil {
		return fmt.Errorf("%s already exists; edit it, or delete it first", path)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("create config directory: %w", err)
	}
	if err := os.WriteFile(path, config.Example, 0o600); err != nil {
		return fmt.Errorf("write config: %w", err)
	}
	return nil
}

// initConfig implements `callmqtt init`: it writes the starter config and
// tells the user the two things they now have to decide — where their
// broker is, and which networks they are willing to publish from. The
// message is printed and — if nobody can see that, as in the GUI build (see
// needDialog) — shown in a dialog, since otherwise `init` looks like it did
// nothing.
func initConfig(path string) error {
	if err := writeStarterConfig(path); err != nil {
		return err
	}

	message := initMessage(path, config.AutoDeviceID())
	if _, err := fmt.Print(message); needDialog(err, consoleAttached()) {
		reportInfo(message)
	}
	return nil
}

// initMessage is what `callmqtt init` tells the user. Only the password
// paragraph differs per OS (passwordAdvice), since how a secret reaches the
// agent depends on how the OS starts it.
func initMessage(path, deviceID string) string {
	return fmt.Sprintf(`Wrote %s

This machine will appear as device id %q, so its topics are:
  desktop-presence/%s/call
  desktop-presence/%s/availability

Before starting, edit that file and set:
  mqtt.host          your broker's address
  mqtt.username      if your broker requires one
  allowed_networks   the subnets you are willing to publish from

%sThen check your work with:  callmqtt --validate-config
`, path, deviceID, deviceID, deviceID, passwordAdvice)
}

// discardPublisher lets --once exercise the whole engine without a broker.
type discardPublisher struct{}

func (discardPublisher) PublishState(context.Context, mqtt.Payload) error { return nil }

func buildDetectors(cfg *config.Config, f flags) ([]model.Detector, error) {
	if f.simulate {
		return []model.Detector{simulate.NewDetector()}, nil
	}

	rulesCfg, err := loadRules(cfg, f)
	if err != nil {
		return nil, fmt.Errorf("load detection rules: %w", err)
	}

	enabled := func(app string) bool { return cfg.Detectors[app].Enabled }
	return detectors.New(rulesCfg, cfg.Detection.ActiveThreshold, cfg.Detection.InactiveThreshold, enabled, detectors.OSSnapshot(), time.Now), nil
}

// loadRules picks the shipped rule set, or cfg.RulesFile if the user set one,
// resolving a relative path against the config file's own directory so
// "rules_file: my-rules.yaml" means "next to config.yaml", not the process's
// working directory.
func loadRules(cfg *config.Config, f flags) (*rules.Config, error) {
	if cfg.RulesFile == "" {
		return rules.Default()
	}

	path := cfg.RulesFile
	if !filepath.IsAbs(path) {
		path = filepath.Join(filepath.Dir(f.configPath), path)
	}
	return rules.LoadFile(path)
}

// maxLogSize is the size threshold at which the log file is rotated. One
// generation of history is kept (<file>.1); anything older is simply lost,
// which is an acceptable tradeoff for a desktop agent's log and avoids
// pulling in a rotation dependency for something this simple.
const maxLogSize = 5 * 1024 * 1024

// rotateLogIfLarge renames path to path+".1" (overwriting any previous
// generation) when it has grown past maxLogSize. Without this, a broker
// outage that keeps 3.1's retry warning firing every poll — or just a long
// enough uptime — would grow the log file without bound.
func rotateLogIfLarge(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if info.Size() < maxLogSize {
		return nil
	}
	return os.Rename(path, path+".1")
}

// newLogger writes human-readable output to stderr and, when configured, JSON
// to a log file. Info level records state transitions only, so the log stays
// readable across a full working day. The file is rotated at startup (see
// rotateLogIfLarge) and again in place by rotatingFile as it grows, so it
// stays bounded however long the process runs.
func newLogger(cfg *config.Config, debug bool) (*slog.Logger, func(), error) {
	level := slog.LevelInfo
	if debug {
		level = slog.LevelDebug
	} else {
		switch cfg.Logging.Level {
		case "debug":
			level = slog.LevelDebug
		case "warn":
			level = slog.LevelWarn
		case "error":
			level = slog.LevelError
		}
	}

	handlers := []slog.Handler{
		slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}),
	}
	closeFn := func() {}

	if cfg.Logging.File != "" {
		if err := os.MkdirAll(filepath.Dir(cfg.Logging.File), 0o755); err != nil {
			return nil, nil, fmt.Errorf("create log directory: %w", err)
		}
		if err := rotateLogIfLarge(cfg.Logging.File); err != nil {
			return nil, nil, fmt.Errorf("rotate log file: %w", err)
		}
		file, err := newRotatingFile(cfg.Logging.File, maxLogSize)
		if err != nil {
			return nil, nil, fmt.Errorf("open log file: %w", err)
		}
		handlers = append(handlers, slog.NewJSONHandler(file, &slog.HandlerOptions{Level: level}))
		closeFn = func() { _ = file.Close() }
	}

	return slog.New(multiHandler(handlers)), closeFn, nil
}

func printConfig(cfg *config.Config) error {
	redacted := cfg.Redacted()
	body, err := json.MarshalIndent(struct {
		DeviceID string               `json:"device_id"`
		Topics   config.Topics        `json:"topics"`
		MQTT     config.MQTT          `json:"mqtt"`
		Poll     config.Poll          `json:"poll"`
		Detect   config.Detection     `json:"detection"`
		Networks []config.NetworkRule `json:"allowed_networks"`
		Logging  config.Logging       `json:"logging"`
	}{
		DeviceID: redacted.App.DeviceID,
		Topics:   redacted.Topics,
		MQTT:     redacted.MQTT,
		Poll:     redacted.Poll,
		Detect:   redacted.Detection,
		Networks: redacted.AllowedNetworks,
		Logging:  redacted.Logging,
	}, "", "  ")
	if err != nil {
		return fmt.Errorf("render config: %w", err)
	}
	fmt.Println(string(body))
	return nil
}

// defaultConfigPath puts the config beside the log, in the per-user config
// directory, so nothing needs administrator rights.
func defaultConfigPath() string {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "config.yaml"
	}
	return filepath.Join(dir, "callmqtt", "config.yaml")
}

func absolutePath(path string) (string, error) {
	if path == "" {
		return "", nil
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("resolve path %q: %w", path, err)
	}
	return absolute, nil
}

func addrString(info network.Info) string {
	if !info.LocalIP.IsValid() {
		return ""
	}
	if info.Prefix.IsValid() {
		return fmt.Sprintf("%s (%s)", info.LocalIP, info.Prefix)
	}
	return info.LocalIP.String()
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// multiHandler fans one record out to several handlers, so the same event can
// be human-readable on stderr and structured in the log file.
type multiHandler []slog.Handler

func (m multiHandler) Enabled(ctx context.Context, level slog.Level) bool {
	for _, h := range m {
		if h.Enabled(ctx, level) {
			return true
		}
	}
	return false
}

func (m multiHandler) Handle(ctx context.Context, r slog.Record) error {
	var errs []error
	for _, h := range m {
		if h.Enabled(ctx, r.Level) {
			errs = append(errs, h.Handle(ctx, r.Clone()))
		}
	}
	return errors.Join(errs...)
}

func (m multiHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	out := make(multiHandler, len(m))
	for i, h := range m {
		out[i] = h.WithAttrs(attrs)
	}
	return out
}

func (m multiHandler) WithGroup(name string) slog.Handler {
	out := make(multiHandler, len(m))
	for i, h := range m {
		out[i] = h.WithGroup(name)
	}
	return out
}
