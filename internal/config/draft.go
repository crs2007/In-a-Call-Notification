package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"gopkg.in/yaml.v3"
)

// ErrConflict means the destination appeared, disappeared or changed during setup.
var ErrConflict = errors.New("config changed since preparation")

// Draft holds a decoded view and validation problems without changing its source.
type Draft struct {
	Config  *Config
	Problem error

	path     string
	original []byte
	baseline []byte
	exists   bool
	recovery bool
	initial  *Config
}

// Prepare stages an existing mapping or a cleared, annotated starter config.
func Prepare(path string) (*Draft, error) {
	raw, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("read config %s: %w", path, err)
	}
	if err != nil {
		baseline, err := clearedExample()
		if err != nil {
			return nil, err
		}
		return prepareDraft(path, nil, baseline, false, false)
	}
	return prepareDraft(path, raw, raw, true, false)
}

func prepareDraft(path string, original, baseline []byte, exists, recovery bool) (*Draft, error) {
	if _, err := draftDocument(baseline); err != nil {
		return nil, err
	}
	cfg, err := decode(baseline, false)
	if err != nil {
		return nil, err
	}
	initial, err := decode(baseline, false)
	if err != nil {
		return nil, err
	}
	resolveTLS(path, cfg)
	resolveTLS(path, initial)
	return &Draft{
		Config: cfg, Problem: cfg.Validate(), path: path,
		original: original, baseline: baseline, exists: exists,
		recovery: recovery, initial: initial,
	}, nil
}

func draftDocument(raw []byte) (*yaml.Node, error) {
	var doc yaml.Node
	decoder := yaml.NewDecoder(bytes.NewReader(raw))
	if err := decoder.Decode(&doc); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	if documentRoot(&doc) == nil {
		return nil, errors.New("config is not a YAML mapping")
	}
	var extra yaml.Node
	if err := decoder.Decode(&extra); err != io.EOF {
		if err != nil {
			return nil, fmt.Errorf("parse config: %w", err)
		}
		return nil, errors.New("config contains multiple YAML documents")
	}
	return &doc, nil
}

func clearedExample() ([]byte, error) {
	doc, err := draftDocument(Example)
	if err != nil {
		return nil, err
	}
	root := documentRoot(doc)
	for _, field := range []string{"host", "username", "password"} {
		setScalar(root, "!!str", "", "mqtt", field)
	}
	if err := setSequence(root, []NetworkRule{}, "allowed_networks"); err != nil {
		return nil, err
	}
	return marshalDocument(doc)
}

func resolveTLS(path string, cfg *Config) {
	base := filepath.Dir(path)
	cfg.MQTT.TLS.CAFile = resolveRelative(base, cfg.MQTT.TLS.CAFile)
	cfg.MQTT.TLS.CertFile = resolveRelative(base, cfg.MQTT.TLS.CertFile)
	cfg.MQTT.TLS.KeyFile = resolveRelative(base, cfg.MQTT.TLS.KeyFile)
}

// Save validates, checks for concurrent changes, then commits atomically.
func (d *Draft) Save(s Settings, tls TLS, checks ...func(*Config) error) error {
	out, cfg, err := d.candidate(s, tls, checks...)
	if err != nil {
		return err
	}
	initial, err := decode(out, false)
	if err != nil {
		return err
	}
	resolveTLS(d.path, initial)
	if err := d.checkOriginal(); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(d.path), 0o700); err != nil {
		return fmt.Errorf("create config directory: %w", err)
	}
	if d.recovery {
		if err := d.archiveOriginal(); err != nil {
			return err
		}
	}
	if err := writeAtomic(d.path, out, d.recovery); err != nil {
		return err
	}
	d.original, d.exists = out, true
	d.baseline, d.initial = out, initial
	d.Config, d.Problem = cfg, nil
	return nil
}
