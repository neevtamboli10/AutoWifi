//go:build darwin

// Package darwin implements platform.WiFi for macOS.
//
// IMPORTANT — this is NOT a real RF scanner. An earlier version of this
// adapter used CoreWLAN to do real scanning/RSSI reads, but modern macOS
// only returns real SSID/BSSID/RSSI data to a process that is Developer
// ID-signed, notarized, and has been granted Location Services
// authorization — confirmed by hand on this machine, where even Apple's
// own `networksetup`/`ipconfig`/`system_profiler` CLIs redact the SSID for
// an unauthorized caller. Paying for/pursuing that signing was explicitly
// deferred (see docs/PLATFORM_NOTES.md).
//
// Instead, this adapter is entirely vault-driven and RSSI-blind:
//   - "Scanning" means offering the SSIDs already in the vault (we already
//     know their names because the user typed them in) rather than
//     discovering what's actually in range. This means open/unknown
//     hotspots can never be auto-discovered on macOS in this mode — only
//     networks the user has explicitly registered.
//   - "Current network identity" is derived from the default gateway's MAC
//     address (via `route`/`arp`, which are NOT gated) rather than the
//     SSID, and looked up against a locally-learned SSID<->fingerprint
//     mapping (internal/netid). If the current network's fingerprint isn't
//     recognized, CurrentStatus deliberately reports it as connected-but-
//     unidentified — see the safety note on evaluateTrigger in
//     internal/engine/evaluator.go for why the engine must never try to
//     switch away from a network it can't name and reconnect to.
//   - RSSI is always reported as 0 (unavailable), which naturally disables
//     the RSSI-based triggers in the engine and leaves only the periodic
//     ceiling check and the not-connected trigger active — see
//     config.DefaultSignalBlind.
package darwin

import (
	"context"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ktamboli/autowifi/internal/netid"
	"github.com/ktamboli/autowifi/internal/platform"
)

// NetworkSource is the minimal vault contract this adapter needs: the list
// of registered SSIDs and whether a given one has a password. Satisfied by
// *vault.Vault; defined here (rather than importing vault directly) to keep
// platform/darwin's dependency surface obvious and testable.
type NetworkSource interface {
	List() ([]string, error)
	Password(ssid string) (string, bool)
}

// Adapter is the macOS platform.WiFi implementation.
type Adapter struct {
	ifname   string
	source   NetworkSource
	identity *netid.Store

	mu           sync.Mutex
	rotation     int
	lastCounters ifCounters
	lastSampleAt time.Time
}

// New resolves the machine's WiFi hardware port (e.g. "en0") and returns a
// ready-to-use Adapter backed by source for candidate discovery and
// identity for recognizing already-known networks by gateway fingerprint.
func New(source NetworkSource, identity *netid.Store) (*Adapter, error) {
	ifname, err := defaultWiFiInterface()
	if err != nil {
		return nil, err
	}
	return &Adapter{ifname: ifname, source: source, identity: identity}, nil
}

// Scan implements platform.WiFi. See the package doc: this returns vault
// candidates, not a live RF scan. Candidates are rotated on each call so
// that, absent any RSSI signal to prefer by, repeated periodic checks
// eventually try every known network rather than always picking the same
// one first.
func (a *Adapter) Scan(ctx context.Context) ([]platform.Network, error) {
	known, err := a.source.List()
	if err != nil {
		return nil, fmt.Errorf("list known networks: %w", err)
	}
	if len(known) == 0 {
		return nil, nil
	}

	current, _ := a.CurrentStatus(ctx) // best effort; excluding current is an optimization, not a safety requirement

	rotated := rotate(known, a.nextRotation())
	out := make([]platform.Network, 0, len(rotated))
	for _, ssid := range rotated {
		if ssid == current.SSID {
			continue
		}
		security := platform.SecurityPSK
		if pw, _ := a.source.Password(ssid); pw == "" {
			security = platform.SecurityOpen
		}
		out = append(out, platform.Network{SSID: ssid, RSSI: 0, Security: security})
	}
	return out, nil
}

func (a *Adapter) nextRotation() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	r := a.rotation
	a.rotation++
	return r
}

func rotate(s []string, n int) []string {
	if len(s) == 0 {
		return s
	}
	n %= len(s)
	out := make([]string, len(s))
	copy(out, s[n:])
	copy(out[len(s)-n:], s[:n])
	return out
}

// CurrentStatus implements platform.WiFi. Connected is derived from
// whether the interface has a working IPv4 lease; SSID is populated only if
// the current gateway fingerprint matches a previously-learned network —
// otherwise it's deliberately left empty (connected-but-unidentified).
func (a *Adapter) CurrentStatus(ctx context.Context) (platform.CurrentStatus, error) {
	ip, err := currentIPv4(a.ifname)
	if err != nil || ip == "" {
		return platform.CurrentStatus{Connected: false}, nil
	}

	status := platform.CurrentStatus{Connected: true}
	if fp, err := gatewayFingerprint(); err == nil && fp != "" {
		if ssid, ok := a.identity.Lookup(fp); ok {
			status.SSID = ssid
		}
	}

	if bps, err := a.throughputSample(); err == nil {
		status.BytesPerSecond = bps
	}
	return status, nil
}

// LearnCurrent records ssid as the name of whatever network the interface
// is presently associated with, without connecting/disconnecting anything
// — it just reads the current gateway fingerprint and stores the mapping.
// This is the safe bootstrap for the very first run (see package doc and
// docs/PLATFORM_NOTES.md): the engine refuses to test/switch away from an
// unidentified-but-working connection, so a network needs to be identified
// this way — or by a previous successful Connect() — before the engine
// will ever act while sitting on it.
func (a *Adapter) LearnCurrent(ssid string) error {
	if _, err := currentIPv4(a.ifname); err != nil {
		return fmt.Errorf("not currently connected to anything: %w", err)
	}
	fp, err := gatewayFingerprint()
	if err != nil {
		return fmt.Errorf("read current network fingerprint: %w", err)
	}
	return a.identity.Record(ssid, fp)
}

// Connect implements platform.WiFi via `networksetup -setairportnetwork`
// (a write action, unaffected by the SSID-read gating described in the
// package doc), then verifies the switch actually happened before trusting
// it, and records the resulting gateway fingerprint against ssid so
// CurrentStatus can recognize it next time.
//
// CRITICAL: `networksetup -setairportnetwork` reports success (exit 0) even
// when the join fails authentication (e.g. a wrong password) — confirmed
// the hard way: a wrong-password attempt against a real network left macOS
// silently still associated with the *previous* network, and merely
// checking "do we have a working IP/gateway now" falsely looked like
// success, because the old connection was never actually dropped. The fix
// is to compare the gateway fingerprint from *before* the attempt against
// the one *after*: if they're identical and ssid wasn't already the name
// recorded for that fingerprint, the device never actually moved, so the
// join must have failed regardless of what networksetup's exit code says.
func (a *Adapter) Connect(ctx context.Context, ssid, password string) error {
	beforeFP, _ := gatewayFingerprint() // best-effort; "" if not currently connected to anything
	alreadyOnTarget := beforeFP != "" && func() bool {
		name, ok := a.identity.Lookup(beforeFP)
		return ok && name == ssid
	}()

	args := []string{"-setairportnetwork", a.ifname, ssid}
	if password != "" {
		args = append(args, password)
	}
	out, err := exec.CommandContext(ctx, "networksetup", args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("networksetup -setairportnetwork: %w (%s)", err, strings.TrimSpace(string(out)))
	}

	afterFP, err := a.waitForWorkingConnection(ctx)
	if err != nil {
		return fmt.Errorf("joined %q but never got a working connection: %w", ssid, err)
	}

	if !alreadyOnTarget && beforeFP != "" && afterFP == beforeFP {
		return fmt.Errorf("joined %q reported success but the gateway fingerprint never changed — "+
			"still on the same network as before (wrong password, or %q is unreachable)", ssid, ssid)
	}

	if err := a.identity.Record(ssid, afterFP); err != nil {
		// Non-fatal: we're still connected, we just won't recognize this
		// network by fingerprint next time without a fresh Connect.
	}
	return nil
}

// waitForWorkingConnection polls for an IPv4 lease + resolvable gateway
// fingerprint after a connect attempt, since association and DHCP aren't
// instantaneous.
func (a *Adapter) waitForWorkingConnection(ctx context.Context) (string, error) {
	deadline := time.Now().Add(8 * time.Second)
	for {
		if ip, err := currentIPv4(a.ifname); err == nil && ip != "" {
			if fp, err := gatewayFingerprint(); err == nil && fp != "" {
				return fp, nil
			}
		}
		if time.Now().After(deadline) {
			return "", fmt.Errorf("timed out waiting for a working connection")
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// Disconnect implements platform.WiFi. networksetup has no direct
// "disassociate only" verb, so this cycles the WiFi radio off/on.
func (a *Adapter) Disconnect(ctx context.Context) error {
	if out, err := exec.CommandContext(ctx, "networksetup", "-setairportpower", a.ifname, "off").CombinedOutput(); err != nil {
		return fmt.Errorf("airport power off: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	if out, err := exec.CommandContext(ctx, "networksetup", "-setairportpower", a.ifname, "on").CombinedOutput(); err != nil {
		return fmt.Errorf("airport power on: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// defaultWiFiInterface parses `networksetup -listallhardwareports` to find
// the device name (e.g. "en0") for the "Wi-Fi" hardware port. Unlike
// -getairportnetwork, this listing is not gated — it's just enumerating
// hardware, not reading WiFi association state.
func defaultWiFiInterface() (string, error) {
	out, err := exec.Command("networksetup", "-listallhardwareports").Output()
	if err != nil {
		return "", fmt.Errorf("networksetup -listallhardwareports: %w", err)
	}
	lines := strings.Split(string(out), "\n")
	for i, line := range lines {
		if strings.TrimSpace(line) != "Hardware Port: Wi-Fi" || i+1 >= len(lines) {
			continue
		}
		dev := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(lines[i+1]), "Device:"))
		if dev != "" {
			return dev, nil
		}
	}
	return "", fmt.Errorf("no WiFi hardware port found (is WiFi hardware present?)")
}

// currentIPv4 returns the interface's current IPv4 address, or an error if
// it has no active lease (i.e. not associated with any network).
func currentIPv4(ifname string) (string, error) {
	out, err := exec.Command("ipconfig", "getifaddr", ifname).Output()
	if err != nil {
		return "", fmt.Errorf("ipconfig getifaddr %s: %w", ifname, err)
	}
	return strings.TrimSpace(string(out)), nil
}

// gatewayFingerprint returns the MAC address of the current default
// gateway, lowercased — a stable per-network identifier that requires no
// special authorization to read (unlike SSID).
func gatewayFingerprint() (string, error) {
	gwIP, err := defaultGatewayIP()
	if err != nil {
		return "", err
	}
	return arpLookup(gwIP)
}

func defaultGatewayIP() (string, error) {
	out, err := exec.Command("route", "-n", "get", "default").Output()
	if err != nil {
		return "", fmt.Errorf("route -n get default: %w", err)
	}
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if gw, ok := strings.CutPrefix(line, "gateway:"); ok {
			return strings.TrimSpace(gw), nil
		}
	}
	return "", fmt.Errorf("no default gateway found (not connected?)")
}

// arpLookup resolves ip's MAC address, first pinging it once to make sure
// the ARP cache entry is fresh rather than stale from a network we've since
// left (which would otherwise fingerprint the wrong router after a switch).
func arpLookup(ip string) (string, error) {
	_ = exec.Command("ping", "-c", "1", "-t", "1", ip).Run() // best-effort cache warm; ignore failure
	out, err := exec.Command("arp", "-n", ip).Output()
	if err != nil {
		return "", fmt.Errorf("arp -n %s: %w", ip, err)
	}
	fields := strings.Fields(string(out))
	for i, f := range fields {
		if f != "at" || i+1 >= len(fields) {
			continue
		}
		mac := fields[i+1]
		if mac == "(incomplete)" {
			return "", fmt.Errorf("arp entry for %s is incomplete", ip)
		}
		return strings.ToLower(mac), nil
	}
	return "", fmt.Errorf("could not parse arp output: %q", string(out))
}

// ifCounters is a snapshot of an interface's cumulative byte counters, used
// to derive a passive bytes/sec throughput sample between two ticks.
type ifCounters struct {
	ibytes, obytes uint64
}

// throughputSample returns bytes/sec observed since the previous call, by
// diffing `netstat -I <ifname> -b` cumulative counters. The first call
// after startup has no prior sample to diff against and returns 0 (treated
// as idle, the safe default for the idle gate).
func (a *Adapter) throughputSample() (float64, error) {
	counters, err := readIfCounters(a.ifname)
	if err != nil {
		return 0, err
	}
	now := time.Now()

	a.mu.Lock()
	defer a.mu.Unlock()

	prev, prevAt := a.lastCounters, a.lastSampleAt
	a.lastCounters, a.lastSampleAt = counters, now

	if prevAt.IsZero() {
		return 0, nil
	}
	elapsed := now.Sub(prevAt).Seconds()
	if elapsed <= 0 {
		return 0, nil
	}
	if counters.ibytes < prev.ibytes || counters.obytes < prev.obytes {
		// Counters reset (interface re-up, e.g. right after a switch) —
		// don't report a bogus/negative delta.
		return 0, nil
	}
	deltaBytes := (counters.ibytes - prev.ibytes) + (counters.obytes - prev.obytes)
	return float64(deltaBytes) / elapsed, nil
}

func readIfCounters(ifname string) (ifCounters, error) {
	out, err := exec.Command("netstat", "-I", ifname, "-b").Output()
	if err != nil {
		return ifCounters{}, fmt.Errorf("netstat: %w", err)
	}
	return parseNetstatCounters(string(out), ifname)
}

// parseNetstatCounters parses `netstat -I <ifname> -b` output. Column
// positions are resolved from the header rather than hardcoded, since the
// exact column set has varied across macOS versions.
func parseNetstatCounters(output, ifname string) (ifCounters, error) {
	lines := strings.Split(strings.TrimSpace(output), "\n")
	if len(lines) < 2 {
		return ifCounters{}, fmt.Errorf("unexpected netstat output: %q", output)
	}
	header := strings.Fields(lines[0])
	ibytesIdx, obytesIdx := -1, -1
	for i, col := range header {
		switch col {
		case "Ibytes":
			ibytesIdx = i
		case "Obytes":
			obytesIdx = i
		}
	}
	if ibytesIdx == -1 || obytesIdx == -1 {
		return ifCounters{}, fmt.Errorf("could not find Ibytes/Obytes columns in netstat header: %q", lines[0])
	}

	for _, line := range lines[1:] {
		fields := strings.Fields(line)
		if len(fields) <= obytesIdx || fields[0] != ifname {
			continue
		}
		ib, err := strconv.ParseUint(fields[ibytesIdx], 10, 64)
		if err != nil {
			continue
		}
		ob, err := strconv.ParseUint(fields[obytesIdx], 10, 64)
		if err != nil {
			continue
		}
		return ifCounters{ibytes: ib, obytes: ob}, nil
	}
	return ifCounters{}, fmt.Errorf("no netstat row found for interface %q", ifname)
}
