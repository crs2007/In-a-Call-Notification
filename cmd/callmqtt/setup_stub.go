//go:build !windows || !tray

package main

import "github.com/crs2007/callmqtt/internal/config"

func loadLaunchConfig(f flags) (*config.Config, bool, error) {
	cfg, err := loadConfig(f.configPath, !(f.validateConfig || f.printConfig || f.once))
	return cfg, false, err
}
