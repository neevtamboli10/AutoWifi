// Package platform defines the OS-agnostic contract that internal/engine
// depends on. Each OS gets its own implementation (darwin, windows, linux)
// behind this interface so the decision logic in internal/engine never has
// to know how scanning/connecting actually happens on a given machine.
package platform

import "context"

// Security describes the authentication type of a network, as reported by
// the OS's own WiFi scan. The engine uses this to decide candidacy: open
// networks and PSK networks we hold a password for are candidates; 802.1x
// enterprise networks are excluded entirely (see Non-Goals in the plan).
type Security int

const (
	SecurityUnknown Security = iota
	SecurityOpen
	SecurityPSK        // WPA/WPA2/WPA3 personal — needs a password from the vault
	SecurityEnterprise // 802.1x — not supported, always excluded from candidacy
)

func (s Security) String() string {
	switch s {
	case SecurityOpen:
		return "open"
	case SecurityPSK:
		return "psk"
	case SecurityEnterprise:
		return "enterprise"
	default:
		return "unknown"
	}
}

// Network is a single WiFi network observed during a scan.
type Network struct {
	SSID     string
	BSSID    string // may be empty if the OS redacts it (see macOS Location Services caveat)
	RSSI     int    // dBm, more negative = weaker (-30 excellent, -90 unusable)
	Security Security
}

// CurrentStatus describes the network the device is presently associated
// with, along with the passive signal reading the engine polls cheaply on
// every scan tick.
type CurrentStatus struct {
	Connected bool
	SSID      string
	RSSI      int
	// BytesPerSecond is a passive throughput sample (rx+tx) read from OS
	// interface counters over a short recent window — NOT an active probe.
	// Used only for the idle gate (deferring disruptive tests while the
	// user is actively on a call/download).
	BytesPerSecond float64
}

// WiFi is the interface every OS-specific adapter implements. All methods
// should be safe to call repeatedly; Connect/Disconnect may block briefly
// while the OS associates/disassociates.
type WiFi interface {
	// Scan returns all networks currently visible to the radio. Must not
	// disrupt any existing connection — this is the "cheap" tier-1 call
	// the engine runs every 45s.
	Scan(ctx context.Context) ([]Network, error)

	// CurrentStatus reports the presently-associated network and a passive
	// throughput sample. Cheap; safe to call as often as Scan.
	CurrentStatus(ctx context.Context) (CurrentStatus, error)

	// Connect associates with ssid using password (empty for open networks).
	// This is the disruptive tier-3 operation: it will drop whatever the
	// device is currently connected to.
	Connect(ctx context.Context, ssid, password string) error

	// Disconnect releases the current association, if any. Used to roll
	// back to a known-good network after a failed/rejected candidate test.
	Disconnect(ctx context.Context) error
}
