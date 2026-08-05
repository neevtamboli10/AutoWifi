//go:build darwin

package main

import (
	"github.com/ktamboli/autowifi/internal/config"
	"github.com/ktamboli/autowifi/internal/netid"
	"github.com/ktamboli/autowifi/internal/platform"
	"github.com/ktamboli/autowifi/internal/platform/darwin"
	"github.com/ktamboli/autowifi/internal/vault"
)

func newWiFi() (platform.WiFi, error) {
	ids, err := netid.New()
	if err != nil {
		return nil, err
	}
	return darwin.New(vault.New(), ids)
}

// recommendedConfig returns config.DefaultSignalBlind: on macOS this
// adapter has no RSSI to trigger on (see internal/platform/darwin package
// doc), so the periodic ceiling check needs a shorter interval to still
// catch "walked in the door" scenarios promptly.
func recommendedConfig() config.Config {
	return config.DefaultSignalBlind()
}

// learnCurrent teaches the vault-driven macOS adapter that ssid is the name
// of whatever network it's currently on, without touching the connection —
// see darwin.Adapter.LearnCurrent. Required bootstrap step on macOS (see
// docs/PLATFORM_NOTES.md); a no-op concept on platforms that can read the
// real SSID directly.
func learnCurrent(ssid string) error {
	ids, err := netid.New()
	if err != nil {
		return err
	}
	wifi, err := darwin.New(vault.New(), ids)
	if err != nil {
		return err
	}
	return wifi.LearnCurrent(ssid)
}
