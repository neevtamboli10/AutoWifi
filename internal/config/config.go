// Package config holds the tunable thresholds that drive the engine's
// disruption-avoidance algorithm. Defaults match the table in the plan
// (docs/PLATFORM_NOTES.md / the approved design doc) — conservative on
// purpose, since a missed optimization is far cheaper than a dropped call.
package config

import "time"

type Config struct {
	// ScanInterval is how often the cheap, non-disruptive RSSI scan runs.
	ScanInterval time.Duration

	// NewStrongNetworkDeltaDBm: a candidate that appears with RSSI at least
	// this many dBm stronger than the current connection triggers evaluation
	// (the "just walked in the door" case).
	NewStrongNetworkDeltaDBm int

	// WeakCurrentThresholdDBm / WeakCurrentScans: if the current network's
	// RSSI stays at or below this threshold for this many consecutive
	// scans, and a candidate is above StrongCandidateThresholdDBm, that's
	// a trigger too.
	WeakCurrentThresholdDBm     int
	WeakCurrentScans            int
	StrongCandidateThresholdDBm int

	// CeilingRecheckInterval fires a re-evaluation on a timer regardless of
	// any RSSI trigger, to catch quiet degradation of the current network.
	CeilingRecheckInterval time.Duration

	// IdleGateThresholdMbps / IdleGateSustainWindow: current interface
	// throughput must stay below this rate for this long before a
	// disruptive test is allowed to proceed (proxy for "not on a call").
	// This only works as "sustained" if throughput is actually sampled more
	// often than IdleGateSustainWindow — see ThroughputSampleInterval.
	IdleGateThresholdMbps float64
	IdleGateSustainWindow time.Duration
	IdleGateRetryInterval time.Duration
	IdleGateMaxWait       time.Duration

	// ThroughputSampleInterval is how often the idle-gate throughput tracker
	// is refreshed. This is deliberately decoupled from ScanInterval (which
	// only drives the full scan+trigger tick) and must be shorter than
	// IdleGateSustainWindow — otherwise a single 45s-averaged sample could
	// trivially satisfy a "sustained for 15s" check the instant it dips low,
	// which defeats the point of requiring several consecutive calm samples.
	ThroughputSampleInterval time.Duration

	// Cooldown is the minimum time between disruptive test/switch attempts.
	Cooldown time.Duration

	// SwitchImprovementFactor: a candidate must measure at least this
	// multiple of the current network's Mbps to trigger an actual switch
	// (1.25 = must be 25% faster).
	SwitchImprovementFactor float64

	// SpeedProbeBudget / SpeedProbeConnectTimeout bound how long the
	// disruptive speed test is allowed to run against a single candidate.
	SpeedProbeBudget         time.Duration
	SpeedProbeConnectTimeout time.Duration

	// FailedCandidateBlacklist is how long a candidate that failed to
	// connect (bad password, vanished, unsupported) is excluded from
	// re-trigger.
	FailedCandidateBlacklist time.Duration

	// StaleBaselineThreshold: re-measure the current network's own Mbps if
	// the last measurement is older than this before comparing against a
	// candidate, so the baseline is fair.
	StaleBaselineThreshold time.Duration
}

// DefaultSignalBlind returns Default with a shorter ceiling-recheck
// interval, for platform adapters that have no RSSI signal to trigger on
// (see internal/platform/darwin — macOS's no-signing WiFi lockdown means it
// can't read signal strength at all). On those adapters the periodic
// ceiling check is the *only* re-evaluation trigger rather than a slow
// backstop behind fast RSSI-based triggers, so it needs a shorter interval
// to still catch "walked in the door" scenarios in a reasonable time.
func DefaultSignalBlind() Config {
	c := Default()
	c.CeilingRecheckInterval = 5 * time.Minute
	return c
}

// Default returns the conservative defaults from the approved design doc.
func Default() Config {
	return Config{
		ScanInterval:                45 * time.Second,
		NewStrongNetworkDeltaDBm:    15,
		WeakCurrentThresholdDBm:     -75,
		WeakCurrentScans:            3,
		StrongCandidateThresholdDBm: -65,
		CeilingRecheckInterval:      20 * time.Minute,
		IdleGateThresholdMbps:       2.0,
		IdleGateSustainWindow:       15 * time.Second,
		IdleGateRetryInterval:       30 * time.Second,
		IdleGateMaxWait:             10 * time.Minute,
		ThroughputSampleInterval:    5 * time.Second,
		Cooldown:                    10 * time.Minute,
		SwitchImprovementFactor:     1.25,
		SpeedProbeBudget:            6 * time.Second,
		SpeedProbeConnectTimeout:    3 * time.Second,
		FailedCandidateBlacklist:    1 * time.Hour,
		StaleBaselineThreshold:      30 * time.Minute,
	}
}
