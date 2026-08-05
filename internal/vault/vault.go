// Package vault is AutoWifi's own SSID -> password store. It is deliberately
// independent of whatever the OS's own WiFi settings remember — the user
// explicitly adds networks here (via CLI or the tray menu), and this is the
// only source of truth the engine consults for candidate passwords.
//
// Storage rides on the OS-native secret store via go-keyring (macOS
// Keychain / Windows Credential Manager / Linux Secret Service), so
// passwords get real encryption-at-rest for free instead of hand-rolled
// crypto. Because go-keyring has no "list all entries" API, a small index
// entry (just the list of known SSIDs, no secrets) is kept alongside the
// per-network password entries so List() has something to enumerate.
package vault

import (
	"encoding/json"
	"errors"
	"fmt"
	"sync"

	"github.com/zalando/go-keyring"
)

const (
	service      = "autowifi"
	indexAccount = "__ssid_index__"
)

// Vault is an app-managed, OS-keychain-backed store of known network
// passwords. Safe for concurrent use.
type Vault struct {
	mu sync.Mutex
}

// New returns a ready-to-use Vault.
func New() *Vault {
	return &Vault{}
}

// Add stores (or overwrites) the password for ssid and records it in the
// index so List() picks it up.
func (v *Vault) Add(ssid, password string) error {
	if ssid == "" {
		return errors.New("ssid must not be empty")
	}
	v.mu.Lock()
	defer v.mu.Unlock()

	if err := keyring.Set(service, ssid, password); err != nil {
		return fmt.Errorf("store password for %q: %w", ssid, err)
	}

	known, err := v.readIndexLocked()
	if err != nil {
		return err
	}
	if !contains(known, ssid) {
		known = append(known, ssid)
		if err := v.writeIndexLocked(known); err != nil {
			return err
		}
	}
	return nil
}

// Remove deletes ssid's stored password and drops it from the index. It is
// not an error to remove an SSID that isn't present.
func (v *Vault) Remove(ssid string) error {
	v.mu.Lock()
	defer v.mu.Unlock()

	if err := keyring.Delete(service, ssid); err != nil && !errors.Is(err, keyring.ErrNotFound) {
		return fmt.Errorf("delete password for %q: %w", ssid, err)
	}

	known, err := v.readIndexLocked()
	if err != nil {
		return err
	}
	filtered := known[:0]
	for _, s := range known {
		if s != ssid {
			filtered = append(filtered, s)
		}
	}
	return v.writeIndexLocked(filtered)
}

// Password implements engine.PasswordLookup: returns the stored password
// for ssid and whether one is known.
func (v *Vault) Password(ssid string) (string, bool) {
	v.mu.Lock()
	defer v.mu.Unlock()

	pw, err := keyring.Get(service, ssid)
	if err != nil {
		return "", false
	}
	return pw, true
}

// List returns all SSIDs currently in the vault.
func (v *Vault) List() ([]string, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.readIndexLocked()
}

func (v *Vault) readIndexLocked() ([]string, error) {
	raw, err := keyring.Get(service, indexAccount)
	if err != nil {
		if errors.Is(err, keyring.ErrNotFound) {
			return []string{}, nil
		}
		return nil, fmt.Errorf("read network index: %w", err)
	}
	var known []string
	if err := json.Unmarshal([]byte(raw), &known); err != nil {
		return nil, fmt.Errorf("decode network index: %w", err)
	}
	return known, nil
}

func (v *Vault) writeIndexLocked(known []string) error {
	raw, err := json.Marshal(known)
	if err != nil {
		return fmt.Errorf("encode network index: %w", err)
	}
	if err := keyring.Set(service, indexAccount, string(raw)); err != nil {
		return fmt.Errorf("write network index: %w", err)
	}
	return nil
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}
