package engine

import (
	"context"
	"fmt"
	"log"
	"time"

	"github.com/ktamboli/autowifi/internal/config"
	"github.com/ktamboli/autowifi/internal/platform"
)

// Trigger reasons, exported so tests and logs can match on them.
const (
	ReasonNewStrongNetwork = "new_strong_network"
	ReasonWeakCurrent      = "weak_current"
	ReasonCeilingCheck     = "ceiling_check"
	ReasonNotConnected     = "not_connected"
)

// Decision actions, exported for tests and logging.
const (
	ActionNone             = "none"              // nothing eligible, no-op tick
	ActionDeferredCooldown = "deferred_cooldown" // trigger fired but cooldown hasn't cleared
	ActionDeferredBusy     = "deferred_busy"     // trigger fired but idle gate hasn't passed
	ActionTriggerDropped   = "trigger_dropped"   // idle gate never cleared within max wait
	ActionBaselineFailed   = "baseline_failed"   // couldn't measure current network's own speed
	ActionCandidateFailed  = "candidate_failed"  // candidate connect/speedtest failed, rolled back
	ActionSwitch           = "switch"            // switched to the candidate
	ActionStay             = "stay"              // candidate tested but didn't beat the threshold
	ActionError            = "error"
)

// Decision records what a single Tick did, for logging and testing.
type Decision struct {
	Action        string
	Reason        string
	CandidateSSID string
	CandidateMbps float64
	CurrentMbps   float64
}

// PasswordLookup is the minimal vault contract the evaluator needs: given an
// SSID, return the stored password (if any). internal/vault.Vault satisfies
// this; tests use a trivial map-backed fake.
type PasswordLookup interface {
	Password(ssid string) (password string, known bool)
}

// SpeedTester measures the throughput of whatever network the device is
// currently associated with. internal/engine.CloudflareSpeedTest satisfies
// this in production; tests inject a fake that returns canned values.
type SpeedTester interface {
	Measure(ctx context.Context, budget time.Duration) (mbps float64, err error)
}

// Evaluator ties the platform adapter, vault, speed tester, and State
// together to run the tier 1/2/3 decision algorithm described in the plan.
type Evaluator struct {
	Config    config.Config
	WiFi      platform.WiFi
	Passwords PasswordLookup
	SpeedTest SpeedTester
	State     *State
	Logger    *log.Logger // may be nil; Tick logs nothing in that case

	// Now is the injectable clock. Defaults to time.Now in NewEvaluator;
	// tests override it for deterministic trigger/cooldown/idle behavior.
	Now func() time.Time
}

// NewEvaluator wires up an Evaluator with the real wall clock.
func NewEvaluator(cfg config.Config, wifi platform.WiFi, passwords PasswordLookup, speedTest SpeedTester, logger *log.Logger) *Evaluator {
	return &Evaluator{
		Config:    cfg,
		WiFi:      wifi,
		Passwords: passwords,
		SpeedTest: speedTest,
		State:     NewState(),
		Logger:    logger,
		Now:       time.Now,
	}
}

func (e *Evaluator) logf(format string, args ...any) {
	if e.Logger != nil {
		e.Logger.Printf(format, args...)
	}
}

// samplePassive reads current connection status and updates the two pieces
// of State that depend on it — the weak-RSSI streak and the idle-gate
// throughput tracker — without touching scans, triggers, or the WiFi
// connection itself. It's split out from Tick so callers can refresh the
// idle-gate tracker on a tighter cadence than the full scan/trigger cycle;
// see SamplePassive and the ThroughputSampleInterval doc in internal/config.
func (e *Evaluator) samplePassive(ctx context.Context, now time.Time) (platform.CurrentStatus, error) {
	current, err := e.WiFi.CurrentStatus(ctx)
	if err != nil {
		return platform.CurrentStatus{}, err
	}

	isWeak := current.Connected && current.RSSI <= e.Config.WeakCurrentThresholdDBm
	e.State.recordWeakStreak(isWeak)

	mbps := current.BytesPerSecond * 8 / 1_000_000
	e.State.recordThroughput(mbps, e.Config.IdleGateThresholdMbps, now)

	return current, nil
}

// SamplePassive is the exported, standalone form of the above: call this on
// a fast, independent ticker (Config.ThroughputSampleInterval) so the idle
// gate's "sustained" check is measured against real elapsed time rather
// than against Tick's much coarser ScanInterval — a 45s-averaged sample
// dipping low for one Tick would otherwise trivially satisfy a 15s
// "sustained calm" requirement the instant it happened. Safe to call
// concurrently with Tick; never touches the WiFi connection.
func (e *Evaluator) SamplePassive(ctx context.Context) error {
	_, err := e.samplePassive(ctx, e.Now())
	return err
}

// Tick runs one pass of the engine: a cheap scan + passive current-status
// read always happen; a disruptive candidate test only happens if a trigger
// has fired AND the idle gate AND cooldown gate both pass. Call this on
// Config.ScanInterval cadence — it also doubles as the idle-gate retry
// mechanism, since a pending trigger simply gets re-checked on the next
// tick rather than via a separate timer.
func (e *Evaluator) Tick(ctx context.Context) (Decision, error) {
	now := e.Now()

	scans, err := e.WiFi.Scan(ctx)
	if err != nil {
		return Decision{Action: ActionError}, fmt.Errorf("scan: %w", err)
	}
	e.State.setObserved(scans)

	current, err := e.samplePassive(ctx, now)
	if err != nil {
		return Decision{Action: ActionError}, fmt.Errorf("current status: %w", err)
	}

	ssid, reason, since, hasPending := e.State.pendingTrigger()
	if !hasPending {
		cssid, creason, found := e.evaluateTrigger(current, scans, now)
		if !found {
			return Decision{Action: ActionNone}, nil
		}
		e.State.setPendingTrigger(cssid, creason, now)
		ssid, reason, since = cssid, creason, now
		e.logf("trigger fired: candidate=%s reason=%s", ssid, reason)
	}

	if !e.State.cooldownPassed(now, e.Config.Cooldown) {
		return Decision{Action: ActionDeferredCooldown, CandidateSSID: ssid, Reason: reason}, nil
	}

	if !e.State.isIdle(now, e.Config.IdleGateSustainWindow) {
		if now.Sub(since) > e.Config.IdleGateMaxWait {
			e.State.clearPendingTrigger()
			e.logf("trigger dropped (sustained activity): candidate=%s reason=%s", ssid, reason)
			return Decision{Action: ActionTriggerDropped, CandidateSSID: ssid, Reason: reason}, nil
		}
		return Decision{Action: ActionDeferredBusy, CandidateSSID: ssid, Reason: reason}, nil
	}

	e.State.clearPendingTrigger()
	e.State.recordAttempt(now)

	var decision Decision
	if current.Connected {
		decision, err = e.runCandidateTest(ctx, ssid, reason, current, now)
	} else {
		// Nothing to compare against — any usable network beats none, so
		// skip the Mbps-threshold dance entirely and just connect.
		decision, err = e.connectWhenDisconnected(ctx, ssid, reason, now)
	}
	if err != nil {
		e.logf("candidate test error: %v", err)
	}
	return decision, err
}

// connectWhenDisconnected handles the ReasonNotConnected trigger: there is
// no current network to measure a baseline against, so any successful
// connect to an eligible candidate counts as a switch.
func (e *Evaluator) connectWhenDisconnected(ctx context.Context, ssid, reason string, now time.Time) (Decision, error) {
	probeCtx, cancel := context.WithTimeout(ctx, e.Config.SpeedProbeConnectTimeout)
	defer cancel()

	if err := e.WiFi.Connect(probeCtx, ssid, e.passwordFor(ssid)); err != nil {
		e.State.blacklist(ssid, now, e.Config.FailedCandidateBlacklist)
		return Decision{Action: ActionCandidateFailed, CandidateSSID: ssid, Reason: reason}, fmt.Errorf("connect to %s: %w", ssid, err)
	}
	e.logf("connected to %s (was previously disconnected)", ssid)
	return Decision{Action: ActionSwitch, CandidateSSID: ssid, Reason: reason}, nil
}

// evaluateTrigger implements the tier-2 trigger conditions from the plan.
// It is a pure function of its inputs (aside from consuming State's
// ceiling-check timer and weak streak, both already updated by Tick before
// this is called), which keeps it directly unit-testable.
func (e *Evaluator) evaluateTrigger(current platform.CurrentStatus, scans []platform.Network, now time.Time) (ssid, reason string, found bool) {
	if current.Connected && current.SSID == "" {
		// Safety guard: some adapters (see internal/platform/darwin) can
		// only identify a network by matching it against previously-learned
		// state, and report Connected=true with an empty SSID when the
		// current network isn't recognized. We have no name/password to
		// reconnect with if we left it, so never trigger a test while on
		// an unidentified-but-working connection — that would risk
		// stranding the user on a candidate with no way back.
		return "", "", false
	}

	best, ok := e.bestEligibleCandidate(current.SSID, scans, now)

	if !current.Connected {
		if !ok {
			return "", "", false
		}
		return best.SSID, ReasonNotConnected, true
	}

	ceilingDue := e.State.ceilingDue(now, e.Config.CeilingRecheckInterval)

	if !ok {
		return "", "", false
	}

	if best.RSSI >= current.RSSI+e.Config.NewStrongNetworkDeltaDBm {
		return best.SSID, ReasonNewStrongNetwork, true
	}
	if e.State.WeakStreak >= e.Config.WeakCurrentScans && best.RSSI >= e.Config.StrongCandidateThresholdDBm {
		return best.SSID, ReasonWeakCurrent, true
	}
	if ceilingDue {
		return best.SSID, ReasonCeilingCheck, true
	}
	return "", "", false
}

// bestEligibleCandidate returns the strongest-RSSI network that is a valid
// candidate: not the currently-connected SSID, not blacklisted, not
// enterprise security, and either open or a network we hold a password for.
func (e *Evaluator) bestEligibleCandidate(currentSSID string, scans []platform.Network, now time.Time) (platform.Network, bool) {
	var best platform.Network
	found := false
	for _, n := range scans {
		if n.SSID == "" || n.SSID == currentSSID {
			continue
		}
		if n.Security == platform.SecurityEnterprise {
			continue
		}
		if e.State.isBlacklisted(n.SSID, now) {
			continue
		}
		if n.Security != platform.SecurityOpen {
			if _, known := e.Passwords.Password(n.SSID); !known {
				continue
			}
		}
		if !found || n.RSSI > best.RSSI {
			best = n
			found = true
		}
	}
	return best, found
}

// passwordFor looks up the password to use when (re)connecting to ssid,
// falling back to "open network, no password" if it's not in the vault and
// wasn't seen as secured in the last scan.
func (e *Evaluator) passwordFor(ssid string) string {
	if pw, known := e.Passwords.Password(ssid); known {
		return pw
	}
	return ""
}

// runCandidateTest is the disruptive tier-3 step: measure the current
// network's baseline if it's missing/stale, connect to the candidate and
// measure it, then keep whichever wins by the configured margin — rolling
// back to the original network otherwise.
func (e *Evaluator) runCandidateTest(ctx context.Context, candidateSSID, reason string, current platform.CurrentStatus, now time.Time) (Decision, error) {
	probeCtx, cancel := context.WithTimeout(ctx, e.Config.SpeedProbeBudget+e.Config.SpeedProbeConnectTimeout)
	defer cancel()

	currentMbps, err := e.currentBaseline(probeCtx, current, now)
	if err != nil {
		return Decision{Action: ActionBaselineFailed, CandidateSSID: candidateSSID, Reason: reason}, err
	}

	if err := e.WiFi.Connect(probeCtx, candidateSSID, e.passwordFor(candidateSSID)); err != nil {
		e.State.blacklist(candidateSSID, now, e.Config.FailedCandidateBlacklist)
		e.rollback(probeCtx, current)
		return Decision{Action: ActionCandidateFailed, CandidateSSID: candidateSSID, Reason: reason, CurrentMbps: currentMbps}, fmt.Errorf("connect to candidate %s: %w", candidateSSID, err)
	}

	candidateMbps, err := e.SpeedTest.Measure(probeCtx, e.Config.SpeedProbeBudget)
	if err != nil {
		e.State.blacklist(candidateSSID, now, e.Config.FailedCandidateBlacklist)
		e.rollback(probeCtx, current)
		return Decision{Action: ActionCandidateFailed, CandidateSSID: candidateSSID, Reason: reason, CurrentMbps: currentMbps}, fmt.Errorf("speed test on candidate %s: %w", candidateSSID, err)
	}
	e.State.setBaseline(candidateSSID, candidateMbps, now)

	if candidateMbps > currentMbps*e.Config.SwitchImprovementFactor {
		e.logf("switching: %s -> %s (%.1f -> %.1f Mbps)", current.SSID, candidateSSID, currentMbps, candidateMbps)
		return Decision{Action: ActionSwitch, CandidateSSID: candidateSSID, Reason: reason, CurrentMbps: currentMbps, CandidateMbps: candidateMbps}, nil
	}

	e.logf("staying on %s: candidate %s did not beat threshold (%.1f vs %.1f Mbps)", current.SSID, candidateSSID, candidateMbps, currentMbps)
	e.rollback(probeCtx, current)
	return Decision{Action: ActionStay, CandidateSSID: candidateSSID, Reason: reason, CurrentMbps: currentMbps, CandidateMbps: candidateMbps}, nil
}

func (e *Evaluator) currentBaseline(ctx context.Context, current platform.CurrentStatus, now time.Time) (float64, error) {
	if current.Connected {
		if b, ok := e.State.baselineFor(current.SSID); ok && now.Sub(b.At) < e.Config.StaleBaselineThreshold {
			return b.Mbps, nil
		}
	}
	mbps, err := e.SpeedTest.Measure(ctx, e.Config.SpeedProbeBudget)
	if err != nil {
		return 0, fmt.Errorf("measure current network: %w", err)
	}
	if current.Connected {
		e.State.setBaseline(current.SSID, mbps, now)
	}
	return mbps, nil
}

func (e *Evaluator) rollback(ctx context.Context, current platform.CurrentStatus) {
	if !current.Connected || current.SSID == "" {
		return
	}
	if err := e.WiFi.Connect(ctx, current.SSID, e.passwordFor(current.SSID)); err != nil {
		e.logf("rollback to %s failed: %v", current.SSID, err)
	}
}
