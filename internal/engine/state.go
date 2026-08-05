package engine

import (
	"sync"
	"time"

	"github.com/ktamboli/autowifi/internal/platform"
)

// mbpsSample is a speed measurement pinned to the time it was taken, used
// to decide whether a "known good" baseline is stale enough to re-measure
// before a fair comparison (StaleBaselineThreshold in config).
type mbpsSample struct {
	Mbps float64
	At   time.Time
}

// State is the engine's in-memory memory of the world: what's been seen on
// recent scans, how the current network has been behaving, and the
// timers/blacklist that keep the evaluator from thrashing. It has no
// knowledge of *how* to scan or connect — internal/platform does that; State
// just remembers what happened.
type State struct {
	mu sync.Mutex

	// Observed is the most recent scan snapshot, keyed by SSID.
	Observed map[string]platform.Network

	// WeakStreak counts consecutive scan ticks where the current
	// connection's RSSI was at or below the "weak" threshold.
	WeakStreak int

	// LastBusyAt is the last time observed throughput exceeded the idle
	// threshold. Zero value means "never observed busy" i.e. idle since
	// the engine started.
	LastBusyAt time.Time

	// LastAttempt is the last time a disruptive candidate test was run
	// (success or failure) — drives the cooldown gate.
	LastAttempt time.Time

	// LastCeilingCheck is the last time the periodic no-trigger-needed
	// re-evaluation fired.
	LastCeilingCheck time.Time

	// PendingTriggerSSID/Since track a trigger that fired but is waiting
	// on the idle gate or cooldown to clear. If it waits longer than
	// IdleGateMaxWait, it's dropped (logged, not acted on) rather than
	// held forever.
	PendingTriggerSSID   string
	PendingTriggerReason string
	PendingTriggerSince  time.Time

	// Blacklist holds SSIDs that recently failed to connect, mapped to
	// the time the blacklist expires.
	Blacklist map[string]time.Time

	// Baseline holds the last known-good Mbps measurement per SSID.
	Baseline map[string]mbpsSample
}

// NewState returns an empty, ready-to-use State.
func NewState() *State {
	return &State{
		Observed:  make(map[string]platform.Network),
		Blacklist: make(map[string]time.Time),
		Baseline:  make(map[string]mbpsSample),
	}
}

func (s *State) setObserved(scan []platform.Network) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := make(map[string]platform.Network, len(scan))
	for _, n := range scan {
		m[n.SSID] = n
	}
	s.Observed = m
}

func (s *State) observedSnapshot() []platform.Network {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]platform.Network, 0, len(s.Observed))
	for _, n := range s.Observed {
		out = append(out, n)
	}
	return out
}

func (s *State) wasObservedLastScan(ssid string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.Observed[ssid]
	return ok
}

func (s *State) recordWeakStreak(isWeak bool) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if isWeak {
		s.WeakStreak++
	} else {
		s.WeakStreak = 0
	}
	return s.WeakStreak
}

func (s *State) recordThroughput(mbps, idleThresholdMbps float64, now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if mbps > idleThresholdMbps {
		s.LastBusyAt = now
	}
}

// isIdle reports whether throughput has been below the idle threshold for
// at least sustainWindow. A zero LastBusyAt (never busy) counts as idle.
func (s *State) isIdle(now time.Time, sustainWindow time.Duration) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.LastBusyAt.IsZero() {
		return true
	}
	return now.Sub(s.LastBusyAt) >= sustainWindow
}

func (s *State) cooldownPassed(now time.Time, cooldown time.Duration) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.LastAttempt.IsZero() {
		return true
	}
	return now.Sub(s.LastAttempt) >= cooldown
}

func (s *State) recordAttempt(now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.LastAttempt = now
}

// ceilingDue reports whether the periodic no-trigger-needed re-evaluation
// is due, and if so resets the window immediately (consume-on-check) so it
// fires on the configured cadence rather than every tick until acted on.
func (s *State) ceilingDue(now time.Time, interval time.Duration) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.LastCeilingCheck.IsZero() {
		// Don't fire a ceiling check the instant the engine starts;
		// treat startup as the first checkpoint.
		s.LastCeilingCheck = now
		return false
	}
	if now.Sub(s.LastCeilingCheck) >= interval {
		s.LastCeilingCheck = now
		return true
	}
	return false
}

func (s *State) isBlacklisted(ssid string, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	until, ok := s.Blacklist[ssid]
	if !ok {
		return false
	}
	if now.After(until) {
		delete(s.Blacklist, ssid)
		return false
	}
	return true
}

func (s *State) blacklist(ssid string, now time.Time, duration time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Blacklist[ssid] = now.Add(duration)
}

func (s *State) setPendingTrigger(ssid, reason string, now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.PendingTriggerSSID == ssid {
		return // already pending on this candidate, keep original Since
	}
	s.PendingTriggerSSID = ssid
	s.PendingTriggerReason = reason
	s.PendingTriggerSince = now
}

func (s *State) clearPendingTrigger() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.PendingTriggerSSID = ""
	s.PendingTriggerReason = ""
	s.PendingTriggerSince = time.Time{}
}

func (s *State) pendingTrigger() (ssid, reason string, since time.Time, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.PendingTriggerSSID == "" {
		return "", "", time.Time{}, false
	}
	return s.PendingTriggerSSID, s.PendingTriggerReason, s.PendingTriggerSince, true
}

func (s *State) baselineFor(ssid string) (mbpsSample, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.Baseline[ssid]
	return b, ok
}

func (s *State) setBaseline(ssid string, mbps float64, now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Baseline[ssid] = mbpsSample{Mbps: mbps, At: now}
}
