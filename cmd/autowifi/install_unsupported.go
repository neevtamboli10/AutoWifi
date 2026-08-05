//go:build !darwin

package main

import (
	"fmt"
	"runtime"
)

// Windows (Scheduled Task) and Linux (systemd --user) persistence are
// Build Phases 3-4 in the plan — not yet implemented.
func cmdInstall(_ []string) error {
	return fmt.Errorf("install isn't implemented for GOOS=%s yet (Windows/Linux persistence is planned next)", runtime.GOOS)
}

func cmdUninstall(_ []string) error {
	return fmt.Errorf("uninstall isn't implemented for GOOS=%s yet", runtime.GOOS)
}
