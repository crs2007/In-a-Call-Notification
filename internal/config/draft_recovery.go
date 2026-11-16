package config

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// PrepareReset stages a cleared starter and retains the readable original for archival.
func PrepareReset(path string) (*Draft, error) {
	original, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config %s: %w", path, err)
	}
	baseline, err := clearedExample()
	if err != nil {
		return nil, err
	}
	return prepareDraft(path, original, baseline, true, true)
}

// PrepareBackup stages a valid .bak without modifying it or the readable destination.
func PrepareBackup(path string) (*Draft, error) {
	original, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config %s: %w", path, err)
	}
	baseline, err := os.ReadFile(path + backupSuffix)
	if err != nil {
		return nil, fmt.Errorf("read config backup %s: %w", path+backupSuffix, err)
	}
	draft, err := prepareDraft(path, original, baseline, true, true)
	if err != nil {
		return nil, err
	}
	if draft.Problem != nil {
		return nil, fmt.Errorf("validate config backup: %w", draft.Problem)
	}
	return draft, nil
}

func (d *Draft) checkOriginal() error {
	current, err := os.ReadFile(d.path)
	if !d.exists && errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		if d.exists && errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("save config %s: %w", d.path, ErrConflict)
		}
		return fmt.Errorf("read config %s: %w", d.path, err)
	}
	if !d.exists || !bytes.Equal(current, d.original) {
		return fmt.Errorf("save config %s: %w", d.path, ErrConflict)
	}
	return nil
}

func (d *Draft) archiveOriginal() error {
	archive, err := os.CreateTemp(filepath.Dir(d.path), filepath.Base(d.path)+".bak-*")
	if err != nil {
		return fmt.Errorf("create config archive: %w", err)
	}
	name := archive.Name()
	complete := false
	defer func() {
		archive.Close()
		if !complete {
			_ = os.Remove(name)
		}
	}()
	if _, err := archive.Write(d.original); err != nil {
		return fmt.Errorf("write config archive: %w", err)
	}
	if err := archive.Sync(); err != nil {
		return fmt.Errorf("flush config archive: %w", err)
	}
	if err := archive.Close(); err != nil {
		return fmt.Errorf("close config archive: %w", err)
	}
	complete = true
	return nil
}
