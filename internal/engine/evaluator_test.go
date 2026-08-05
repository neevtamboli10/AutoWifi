package engine

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/ktamboli/autowifi/internal/config"
	"github.com/ktamboli/autowifi/internal/platform"
)

// --- fakes -------------------------------------------------------------

type connectCall struct {
	SSID     string
	Password string
}

type fakeWiFi struct {
	scanResult []platform.Network
	scanErr    error
	current    platform.CurrentStatus
	statusErr  error

	// connectErrFor, if set for an SSID, makes Connect fail for that SSID
	// only; other SSIDs succeed and update `current`.
	connectErrFor map[string]error
	rssiFor       map[string]int

	connectCalls []connectCall
}

func (f *fakeWiFi) Scan(ctx context.Context) ([]platform.Network, error) {
	return f.scanResult, f.scanErr
}

func (f *fakeWiFi) CurrentStatus(ctx context.Context) (platform.CurrentStatus, error) {
	return f.current, f.statusErr
}

func (f *fakeWiFi) Connect(ctx context.Context, ssid, password string) error {
	f.connectCalls = append(f.connectCalls, connectCall{SSID: ssid, Password: password})
	if err, ok := f.connectErrFor[ssid]; ok {
		return err
	}
	f.current = platform.CurrentStatus{Connected: true, SSID: ssid, RSSI: f.rssiFor[ssid]}
	return nil
}

func (f *fakeWiFi) Disconnect(ctx context.Context) error {
	f.current = platform.CurrentStatus{}
	return nil
}

type fakePasswords map[string]string

func (f fakePasswords) Password(ssid string) (string, bool) {
	pw, ok := f[ssid]
	return pw, ok
}

type speedResult struct {
	mbps float64
	err  error
}

type fakeSpeedTest struct {
	queue []speedResult
	calls int
}

func (f *fakeSpeedTest) Measure(ctx context.Context, budget time.Duration) (float64, error) {
	if f.calls >= len(f.queue) {
		return 0, fmt.Errorf("fakeSpeedTest: no more queued results (call #%d)", f.calls+1)
	}
	r := f.queue[f.calls]
	f.calls++
	return r.mbps, r.err
}

// testClock gives tests deterministic control over Evaluator.Now.
type testClock struct {
	now time.Time
}

func newTestClock() *testClock {
	return &testClock{now: time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)}
}

func (c *testClock) Now() time.Time          { return c.now }
func (c *testClock) Advance(d time.Duration) { c.now = c.now.Add(d) }

// newTestEvaluator wires an Evaluator with fakes and default config, ready
// for tests to override individual fields.
func newTestEvaluator(wifi *fakeWiFi, passwords fakePasswords, st *fakeSpeedTest, clock *testClock) *Evaluator {
	return &Evaluator{
		Config:    config.Default(),
		WiFi:      wifi,
		Passwords: passwords,
		SpeedTest: st,
		State:     NewState(),
		Now:       clock.Now,
	}
}

// --- tests ---------------------------------------------------------------

func TestTick_NoEligibleCandidates_NoOp(t *testing.T) {
	wifi := &fakeWiFi{
		scanResult: []platform.Network{
			{SSID: "Enterprise-Net", RSSI: -40, Security: platform.SecurityEnterprise},
			{SSID: "Unknown-PSK", RSSI: -35, Security: platform.SecurityPSK}, // no password known
		},
		current: platform.CurrentStatus{Connected: true, SSID: "Home", RSSI: -60},
	}
	e := newTestEvaluator(wifi, fakePasswords{}, &fakeSpeedTest{}, newTestClock())

	d, err := e.Tick(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if d.Action != ActionNone {
		t.Fatalf("want ActionNone, got %+v", d)
	}
	if len(wifi.connectCalls) != 0 {
		t.Fatalf("expected no connect attempts, got %v", wifi.connectCalls)
	}
}

func TestTick_NewStrongNetworkTrigger_SwitchesWhenFaster(t *testing.T) {
	wifi := &fakeWiFi{
		scanResult: []platform.Network{
			{SSID: "HomeWifi", RSSI: -50, Security: platform.SecurityPSK},
		},
		current: platform.CurrentStatus{Connected: true, SSID: "Xfinity", RSSI: -70}, // delta = 20 >= 15
		rssiFor: map[string]int{"HomeWifi": -50, "Xfinity": -70},
	}
	passwords := fakePasswords{"HomeWifi": "hunter2"}
	st := &fakeSpeedTest{queue: []speedResult{
		{mbps: 10}, // current (Xfinity) baseline
		{mbps: 20}, // candidate (HomeWifi) — 20 > 10*1.25
	}}
	e := newTestEvaluator(wifi, passwords, st, newTestClock())

	d, err := e.Tick(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if d.Action != ActionSwitch {
		t.Fatalf("want ActionSwitch, got %+v", d)
	}
	if d.CandidateSSID != "HomeWifi" {
		t.Fatalf("want candidate HomeWifi, got %q", d.CandidateSSID)
	}
	if len(wifi.connectCalls) != 1 || wifi.connectCalls[0].SSID != "HomeWifi" || wifi.connectCalls[0].Password != "hunter2" {
		t.Fatalf("unexpected connect calls: %+v", wifi.connectCalls)
	}
	if !wifi.current.Connected || wifi.current.SSID != "HomeWifi" {
		t.Fatalf("expected to end up connected to HomeWifi, got %+v", wifi.current)
	}
}

func TestTick_Hysteresis_StaysWhenCandidateNotEnoughFaster(t *testing.T) {
	wifi := &fakeWiFi{
		scanResult: []platform.Network{
			{SSID: "HomeWifi", RSSI: -50, Security: platform.SecurityPSK},
		},
		current: platform.CurrentStatus{Connected: true, SSID: "Xfinity", RSSI: -70},
		rssiFor: map[string]int{"HomeWifi": -50, "Xfinity": -70},
	}
	passwords := fakePasswords{"HomeWifi": "hunter2", "Xfinity": ""}
	st := &fakeSpeedTest{queue: []speedResult{
		{mbps: 10}, // current baseline
		{mbps: 11}, // candidate — only 10% faster, threshold needs 25%
	}}
	e := newTestEvaluator(wifi, passwords, st, newTestClock())

	d, err := e.Tick(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if d.Action != ActionStay {
		t.Fatalf("want ActionStay, got %+v", d)
	}
	// Should have connected to the candidate to test it, then rolled back.
	if len(wifi.connectCalls) != 2 {
		t.Fatalf("want 2 connect calls (test + rollback), got %+v", wifi.connectCalls)
	}
	if wifi.connectCalls[0].SSID != "HomeWifi" {
		t.Fatalf("expected first connect to test candidate HomeWifi, got %+v", wifi.connectCalls[0])
	}
	if wifi.connectCalls[1].SSID != "Xfinity" {
		t.Fatalf("expected rollback connect to Xfinity, got %+v", wifi.connectCalls[1])
	}
	if !wifi.current.Connected || wifi.current.SSID != "Xfinity" {
		t.Fatalf("expected to end back on Xfinity, got %+v", wifi.current)
	}
}

func TestTick_CooldownDefersEvaluation(t *testing.T) {
	wifi := &fakeWiFi{
		scanResult: []platform.Network{
			{SSID: "HomeWifi", RSSI: -50, Security: platform.SecurityPSK},
		},
		current: platform.CurrentStatus{Connected: true, SSID: "Xfinity", RSSI: -70},
	}
	passwords := fakePasswords{"HomeWifi": "hunter2"}
	st := &fakeSpeedTest{} // should never be called
	clock := newTestClock()
	e := newTestEvaluator(wifi, passwords, st, clock)

	// Simulate a disruptive test having just run.
	e.State.recordAttempt(clock.Now())

	d, err := e.Tick(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if d.Action != ActionDeferredCooldown {
		t.Fatalf("want ActionDeferredCooldown, got %+v", d)
	}
	if len(wifi.connectCalls) != 0 {
		t.Fatalf("expected no connect attempts during cooldown, got %v", wifi.connectCalls)
	}
	if st.calls != 0 {
		t.Fatalf("expected no speed test calls during cooldown, got %d", st.calls)
	}
}

func TestTick_IdleGate_DefersThenDropsAfterMaxWait(t *testing.T) {
	// current.BytesPerSecond corresponds to > 2 Mbps (default idle threshold)
	// so recordThroughput marks every tick as "busy".
	busyBytesPerSec := 1_000_000.0 // 8 Mbps

	wifi := &fakeWiFi{
		scanResult: []platform.Network{
			{SSID: "HomeWifi", RSSI: -50, Security: platform.SecurityPSK},
		},
		current: platform.CurrentStatus{Connected: true, SSID: "Xfinity", RSSI: -70, BytesPerSecond: busyBytesPerSec},
	}
	passwords := fakePasswords{"HomeWifi": "hunter2"}
	st := &fakeSpeedTest{}
	clock := newTestClock()
	e := newTestEvaluator(wifi, passwords, st, clock)

	d, err := e.Tick(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if d.Action != ActionDeferredBusy {
		t.Fatalf("want ActionDeferredBusy on first tick, got %+v", d)
	}

	// Advance well past IdleGateMaxWait while staying "busy" every tick.
	clock.Advance(e.Config.IdleGateMaxWait + time.Minute)
	wifi.current.BytesPerSecond = busyBytesPerSec // still busy

	d, err = e.Tick(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if d.Action != ActionTriggerDropped {
		t.Fatalf("want ActionTriggerDropped after max wait, got %+v", d)
	}
	if len(wifi.connectCalls) != 0 {
		t.Fatalf("expected no connect attempts, got %v", wifi.connectCalls)
	}
	if _, _, _, ok := e.State.pendingTrigger(); ok {
		t.Fatalf("expected pending trigger to be cleared after drop")
	}
}

func TestTick_CandidateConnectFailure_RollsBackAndBlacklists(t *testing.T) {
	wifi := &fakeWiFi{
		scanResult: []platform.Network{
			{SSID: "FlakyNet", RSSI: -50, Security: platform.SecurityPSK},
		},
		current:       platform.CurrentStatus{Connected: true, SSID: "Xfinity", RSSI: -70},
		connectErrFor: map[string]error{"FlakyNet": errors.New("auth failed")},
	}
	passwords := fakePasswords{"FlakyNet": "wrongpw"}
	st := &fakeSpeedTest{queue: []speedResult{{mbps: 10}}} // only the current-baseline measurement happens
	clock := newTestClock()
	e := newTestEvaluator(wifi, passwords, st, clock)

	d, err := e.Tick(context.Background())
	if err == nil {
		t.Fatalf("expected an error from failed candidate connect")
	}
	if d.Action != ActionCandidateFailed {
		t.Fatalf("want ActionCandidateFailed, got %+v", d)
	}
	if len(wifi.connectCalls) != 2 {
		t.Fatalf("want 2 connect calls (failed candidate + rollback), got %+v", wifi.connectCalls)
	}
	if wifi.connectCalls[1].SSID != "Xfinity" {
		t.Fatalf("expected rollback to Xfinity, got %+v", wifi.connectCalls[1])
	}
	if !e.State.isBlacklisted("FlakyNet", clock.Now()) {
		t.Fatalf("expected FlakyNet to be blacklisted after connect failure")
	}
}

func TestTick_CandidateSpeedTestFailure_RollsBackAndBlacklists(t *testing.T) {
	wifi := &fakeWiFi{
		scanResult: []platform.Network{
			{SSID: "DeadEnd", RSSI: -50, Security: platform.SecurityOpen},
		},
		current: platform.CurrentStatus{Connected: true, SSID: "Xfinity", RSSI: -70},
		rssiFor: map[string]int{"DeadEnd": -50},
	}
	st := &fakeSpeedTest{queue: []speedResult{
		{mbps: 10},                            // current baseline succeeds
		{mbps: 0, err: errors.New("timeout")}, // candidate probe fails
	}}
	clock := newTestClock()
	e := newTestEvaluator(wifi, fakePasswords{}, st, clock)

	d, err := e.Tick(context.Background())
	if err == nil {
		t.Fatalf("expected an error from failed candidate speed test")
	}
	if d.Action != ActionCandidateFailed {
		t.Fatalf("want ActionCandidateFailed, got %+v", d)
	}
	if !e.State.isBlacklisted("DeadEnd", clock.Now()) {
		t.Fatalf("expected DeadEnd to be blacklisted after speed test failure")
	}
	if !wifi.current.Connected || wifi.current.SSID != "Xfinity" {
		t.Fatalf("expected rollback to Xfinity, got %+v", wifi.current)
	}
}

func TestTick_NotConnected_ConnectsWithoutSpeedComparison(t *testing.T) {
	wifi := &fakeWiFi{
		scanResult: []platform.Network{
			{SSID: "AnyOpenNet", RSSI: -80, Security: platform.SecurityOpen}, // weak, but anything beats nothing
		},
		current: platform.CurrentStatus{Connected: false},
		rssiFor: map[string]int{"AnyOpenNet": -80},
	}
	st := &fakeSpeedTest{} // must not be called — no baseline to compare against
	clock := newTestClock()
	e := newTestEvaluator(wifi, fakePasswords{}, st, clock)

	d, err := e.Tick(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if d.Action != ActionSwitch {
		t.Fatalf("want ActionSwitch, got %+v", d)
	}
	if d.Reason != ReasonNotConnected {
		t.Fatalf("want reason %q, got %q", ReasonNotConnected, d.Reason)
	}
	if st.calls != 0 {
		t.Fatalf("expected no speed test calls when there's no baseline to compare, got %d", st.calls)
	}
	if len(wifi.connectCalls) != 1 || wifi.connectCalls[0].SSID != "AnyOpenNet" {
		t.Fatalf("unexpected connect calls: %+v", wifi.connectCalls)
	}
}

func TestSamplePassive_TracksIdleGateIndependentlyOfTick(t *testing.T) {
	// Simulates the real fix: a fast independent sampler (config's
	// ThroughputSampleInterval) keeps the idle-gate tracker fresh at real
	// wall-clock granularity, rather than the idle gate trivially passing
	// the instant a single coarse Tick-cadence sample dips low.
	wifi := &fakeWiFi{
		current: platform.CurrentStatus{Connected: true, SSID: "Xfinity", RSSI: -70},
	}
	clock := newTestClock()
	e := newTestEvaluator(wifi, fakePasswords{}, &fakeSpeedTest{}, clock)

	busyMbpsBytesPerSec := 1_000_000.0 // well over the 2 Mbps default threshold

	// Three fast samples, 5s apart (less than the 15s sustain window),
	// all busy: idle gate must not pass yet.
	wifi.current.BytesPerSecond = busyMbpsBytesPerSec
	for i := 0; i < 3; i++ {
		if err := e.SamplePassive(context.Background()); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		clock.Advance(5 * time.Second)
	}
	if e.State.isIdle(clock.Now(), e.Config.IdleGateSustainWindow) {
		t.Fatalf("expected not idle immediately after sustained busy samples")
	}

	// Usage stops; go quiet for less than the sustain window — still not
	// idle yet (this is the case the bug would have gotten wrong: a single
	// low sample used to trivially satisfy the window).
	wifi.current.BytesPerSecond = 0
	if err := e.SamplePassive(context.Background()); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	clock.Advance(5 * time.Second)
	if e.State.isIdle(clock.Now(), e.Config.IdleGateSustainWindow) {
		t.Fatalf("expected still not idle — only 5s quiet, sustain window is 15s")
	}

	// Now enough real quiet time has passed at fast-sample granularity.
	clock.Advance(15 * time.Second)
	if err := e.SamplePassive(context.Background()); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !e.State.isIdle(clock.Now(), e.Config.IdleGateSustainWindow) {
		t.Fatalf("expected idle after a genuine sustained quiet period")
	}
}

func TestTick_UnidentifiedCurrentNetwork_NeverTriggers(t *testing.T) {
	// Connected=true but SSID=="" is how adapters like darwin report "on a
	// working network we can't name" (see netid package / evaluateTrigger's
	// safety guard). We must never test/switch away from it — if the test
	// went badly we'd have no name/password to reconnect with.
	wifi := &fakeWiFi{
		scanResult: []platform.Network{
			{SSID: "HomeWifi", RSSI: -50, Security: platform.SecurityPSK},
		},
		current: platform.CurrentStatus{Connected: true, SSID: ""},
	}
	passwords := fakePasswords{"HomeWifi": "hunter2"}
	st := &fakeSpeedTest{} // must never be called
	clock := newTestClock()
	e := newTestEvaluator(wifi, passwords, st, clock)

	// Even after the ceiling interval elapses (which would otherwise force
	// a re-evaluation), an unidentified current network must stay untouched.
	clock.Advance(e.Config.CeilingRecheckInterval * 2)

	d, err := e.Tick(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if d.Action != ActionNone {
		t.Fatalf("want ActionNone, got %+v", d)
	}
	if len(wifi.connectCalls) != 0 {
		t.Fatalf("expected no connect attempts on an unidentified network, got %v", wifi.connectCalls)
	}
	if st.calls != 0 {
		t.Fatalf("expected no speed test calls, got %d", st.calls)
	}
}

func TestTick_CeilingCheck_FiresPeriodicallyWithNoRSSITrigger(t *testing.T) {
	// Candidate is only marginally stronger than current — not enough for
	// the "new strong network" delta trigger — but should still get
	// re-evaluated once the ceiling interval elapses.
	wifi := &fakeWiFi{
		scanResult: []platform.Network{
			{SSID: "HomeWifi", RSSI: -68, Security: platform.SecurityPSK}, // only 2 dBm stronger
		},
		current: platform.CurrentStatus{Connected: true, SSID: "Xfinity", RSSI: -70},
		rssiFor: map[string]int{"HomeWifi": -68, "Xfinity": -70},
	}
	passwords := fakePasswords{"HomeWifi": "hunter2"}
	st := &fakeSpeedTest{queue: []speedResult{{mbps: 10}, {mbps: 20}}}
	clock := newTestClock()
	e := newTestEvaluator(wifi, passwords, st, clock)

	// First tick: no trigger yet (ceiling check just initialized its
	// baseline timestamp, per State.ceilingDue's startup handling).
	d, err := e.Tick(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if d.Action != ActionNone {
		t.Fatalf("want ActionNone on first tick, got %+v", d)
	}

	clock.Advance(e.Config.CeilingRecheckInterval + time.Second)
	d, err = e.Tick(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if d.Action != ActionSwitch {
		t.Fatalf("want ActionSwitch on ceiling-triggered tick, got %+v", d)
	}
	if d.Reason != ReasonCeilingCheck {
		t.Fatalf("want reason %q, got %q", ReasonCeilingCheck, d.Reason)
	}
}
