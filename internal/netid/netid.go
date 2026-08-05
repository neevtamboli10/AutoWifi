// Package netid solves a problem created by macOS's WiFi permission
// lockdown: without Developer ID signing + Location Services authorization,
// nothing (not even Apple's own networksetup/ipconfig CLIs) will tell an
// unsigned process the current SSID. See docs/PLATFORM_NOTES.md for the
// full investigation.
//
// The workaround is to stop asking "what network am I on" by name at all,
// and instead fingerprint a network by its default gateway's MAC address —
// which IS visible via plain `route`/`arp`, no gating whatsoever, and is
// stable for a given physical network across reconnects. This package
// persists the SSID <-> fingerprint mapping learned opportunistically every
// time the engine successfully connects somewhere, so it can later
// recognize "I'm already on HomeWifi" without ever reading an SSID from the
// OS.
//
// This mapping isn't a secret (a router MAC reveals nothing about the WiFi
// password), so unlike internal/vault it's just a small JSON file rather
// than something that needs OS-keychain-grade protection.
package netid

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

// Store persists SSID <-> gateway-fingerprint associations. Safe for
// concurrent use.
type Store struct {
	mu   sync.Mutex
	path string
}

// New resolves the store's file path (under the user's config directory)
// and returns a ready-to-use Store. The file is created lazily on first
// write, not here.
func New() (*Store, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return nil, fmt.Errorf("resolve user config dir: %w", err)
	}
	appDir := filepath.Join(dir, "autowifi")
	if err := os.MkdirAll(appDir, 0o700); err != nil {
		return nil, fmt.Errorf("create %s: %w", appDir, err)
	}
	return &Store{path: filepath.Join(appDir, "network-fingerprints.json")}, nil
}

// Record associates fingerprint with ssid, overwriting any previous name
// recorded for that fingerprint. Keying by fingerprint (rather than by
// SSID) is deliberate: a fingerprint is the one thing guaranteed to
// identify a single physical network, so there's no ambiguity about which
// name wins if the same network gets taught under two different names (e.g.
// a typo'd `learn-current` followed by a corrected one) — whichever was
// recorded most recently simply replaces the old label.
func (s *Store) Record(ssid, fingerprint string) error {
	if ssid == "" || fingerprint == "" {
		return fmt.Errorf("ssid and fingerprint must both be non-empty")
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	m, err := s.readLocked()
	if err != nil {
		return err
	}
	m[fingerprint] = ssid
	return s.writeLocked(m)
}

// Lookup returns the SSID previously recorded for fingerprint, if any.
func (s *Store) Lookup(fingerprint string) (ssid string, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	m, err := s.readLocked()
	if err != nil {
		return "", false
	}
	ssid, ok = m[fingerprint]
	return ssid, ok
}

func (s *Store) readLocked() (map[string]string, error) {
	raw, err := os.ReadFile(s.path)
	if os.IsNotExist(err) {
		return map[string]string{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", s.path, err)
	}
	m := map[string]string{}
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("decode %s: %w", s.path, err)
	}
	return m, nil
}

func (s *Store) writeLocked(m map[string]string) error {
	raw, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return fmt.Errorf("encode fingerprint map: %w", err)
	}
	if err := os.WriteFile(s.path, raw, 0o600); err != nil {
		return fmt.Errorf("write %s: %w", s.path, err)
	}
	return nil
}
