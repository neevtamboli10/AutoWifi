//go:build !darwin

package main

import (
	"fmt"
	"runtime"

	"github.com/ktamboli/autowifi/internal/config"
	"github.com/ktamboli/autowifi/internal/platform"
)

// Windows and Linux adapters are Build Phases 3-4 in the plan — not yet
// implemented. This stub keeps the CLI (add/remove/list/vault commands)
// usable everywhere while making the gap explicit rather than silently
// failing on scan/connect.
func newWiFi() (platform.WiFi, error) {
	return nil, fmt.Errorf("AutoWifi doesn't support GOOS=%s yet — only macOS is implemented so far (Windows/Linux are planned next)", runtime.GOOS)
}

func recommendedConfig() config.Config {
	return config.Default()
}

// learnCurrent is a no-op stub: only the macOS adapter needs this bootstrap
// (see wifi_darwin.go) because it can't read a real SSID from the OS.
func learnCurrent(ssid string) error {
	return fmt.Errorf("learn-current isn't needed on GOOS=%s (only macOS's vault-driven adapter requires it)", runtime.GOOS)
}
