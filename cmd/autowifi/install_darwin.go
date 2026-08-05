//go:build darwin

// LaunchAgent self-install: what makes `autowifi tray` actually "run in the
// back" per the original ask, instead of only working while a terminal
// stays open. Uses the modern, non-deprecated `launchctl bootstrap`/`bootout`
// verbs (not `launchctl load`, which is deprecated and inconsistent on
// Apple Silicon).
package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

const launchAgentLabel = "com.autowifi.agent"

func launchAgentPlistPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home directory: %w", err)
	}
	return filepath.Join(home, "Library", "LaunchAgents", launchAgentLabel+".plist"), nil
}

func cmdInstall(_ []string) error {
	exePath, err := os.Executable()
	if err != nil {
		return fmt.Errorf("resolve executable path: %w", err)
	}
	if resolved, err := filepath.EvalSymlinks(exePath); err == nil {
		exePath = resolved
	}

	home, err := os.UserHomeDir()
	if err != nil {
		return fmt.Errorf("resolve home directory: %w", err)
	}
	logDir := filepath.Join(home, "Library", "Logs", "autowifi")
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		return fmt.Errorf("create log dir %s: %w", logDir, err)
	}
	stdoutLog := filepath.Join(logDir, "autowifi.log")
	stderrLog := filepath.Join(logDir, "autowifi.err.log")

	plistPath, err := launchAgentPlistPath()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(plistPath), 0o755); err != nil {
		return fmt.Errorf("create LaunchAgents dir: %w", err)
	}

	plist := fmt.Sprintf(launchAgentPlistTemplate, launchAgentLabel, exePath, stdoutLog, stderrLog)
	if err := os.WriteFile(plistPath, []byte(plist), 0o644); err != nil {
		return fmt.Errorf("write %s: %w", plistPath, err)
	}

	domain := fmt.Sprintf("gui/%d", os.Getuid())
	target := domain + "/" + launchAgentLabel
	// Ignore failure: fine if it wasn't already loaded from a previous install.
	_ = exec.Command("launchctl", "bootout", target).Run()
	if out, err := exec.Command("launchctl", "bootstrap", domain, plistPath).CombinedOutput(); err != nil {
		return fmt.Errorf("launchctl bootstrap: %w (%s)", err, strings.TrimSpace(string(out)))
	}

	fmt.Printf("installed LaunchAgent at %s\nAutoWifi will now start automatically at login and is running now.\nLogs: %s\n", plistPath, stdoutLog)
	return nil
}

func cmdUninstall(_ []string) error {
	plistPath, err := launchAgentPlistPath()
	if err != nil {
		return err
	}

	domain := fmt.Sprintf("gui/%d", os.Getuid())
	target := domain + "/" + launchAgentLabel
	if out, err := exec.Command("launchctl", "bootout", target).CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "warning: launchctl bootout: %v (%s)\n", err, strings.TrimSpace(string(out)))
	}
	if err := os.Remove(plistPath); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove %s: %w", plistPath, err)
	}
	fmt.Println("uninstalled LaunchAgent")
	return nil
}

const launchAgentPlistTemplate = `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key>
	<string>%s</string>
	<key>ProgramArguments</key>
	<array>
		<string>%s</string>
		<string>tray</string>
	</array>
	<key>RunAtLoad</key>
	<true/>
	<key>KeepAlive</key>
	<dict>
		<key>SuccessfulExit</key>
		<false/>
	</dict>
	<key>StandardOutPath</key>
	<string>%s</string>
	<key>StandardErrorPath</key>
	<string>%s</string>
</dict>
</plist>
`
