// Tray is the Phase 2 persistent-background mode: a menu bar icon plus the
// same engine loop `run` uses, wired to systray instead of stdout logging.
// This is what the LaunchAgent (see install_darwin.go) actually launches.
package main

import (
	"context"
	"log"
	"os"
	"time"

	"github.com/getlantern/systray"
	"github.com/ktamboli/autowifi/internal/engine"
	"github.com/ktamboli/autowifi/internal/vault"
)

func cmdTray(_ []string) error {
	wifi, err := newWiFi()
	if err != nil {
		return err
	}
	v := vault.New()
	speedTest := engine.NewCloudflareSpeedTest()
	logger := log.New(os.Stdout, "", log.LstdFlags) // captured by the LaunchAgent's redirected log file

	ev := engine.NewEvaluator(recommendedConfig(), wifi, v, speedTest, logger)

	systray.Run(
		func() { onTrayReady(ev, logger) },
		func() {}, // nothing to clean up beyond the ctx cancellation already wired into onTrayReady
	)
	return nil
}

func onTrayReady(ev *engine.Evaluator, logger *log.Logger) {
	systray.SetTitle("AutoWifi")
	systray.SetTooltip("AutoWifi — automatically connects to the fastest known network")

	mStatus := systray.AddMenuItem("Status: starting…", "")
	mStatus.Disable()
	systray.AddSeparator()
	mCheckNow := systray.AddMenuItem("Check Now", "Run an evaluation immediately (still respects the idle/cooldown safety gates)")
	mPause := systray.AddMenuItem("Pause Monitoring", "Stop automatic switching until resumed")
	systray.AddSeparator()
	mQuit := systray.AddMenuItem("Quit AutoWifi", "")

	ctx, cancel := context.WithCancel(context.Background())
	paused := false

	setStatus := func(text string) { mStatus.SetTitle("Status: " + text) }

	describeCurrent := func() string {
		cur, err := ev.WiFi.CurrentStatus(ctx)
		if err != nil {
			return "error reading connection"
		}
		switch {
		case cur.Connected && cur.SSID != "":
			return cur.SSID
		case cur.Connected:
			return "connected (unidentified network — run learn-current)"
		default:
			return "not connected"
		}
	}

	tick := func() {
		if paused {
			setStatus("paused — " + describeCurrent())
			return
		}
		d, err := ev.Tick(ctx)
		if err != nil {
			logger.Printf("tick error: %v", err)
		}
		switch d.Action {
		case engine.ActionSwitch:
			logger.Printf("switched to %s (%.1f Mbps, was %.1f Mbps)", d.CandidateSSID, d.CandidateMbps, d.CurrentMbps)
		case engine.ActionStay, engine.ActionCandidateFailed, engine.ActionBaselineFailed, engine.ActionTriggerDropped:
			logger.Printf("decision: action=%s reason=%s candidate=%s", d.Action, d.Reason, d.CandidateSSID)
		}
		setStatus(describeCurrent())
	}

	go func() {
		tick()
		ticker := time.NewTicker(ev.Config.ScanInterval)
		defer ticker.Stop()
		// See Config.ThroughputSampleInterval / Evaluator.SamplePassive: the
		// idle gate needs a faster, independent sampling cadence than the
		// main scan/trigger ticker to actually enforce a sustained calm
		// period rather than trusting a single coarse average.
		sampler := time.NewTicker(ev.Config.ThroughputSampleInterval)
		defer sampler.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				tick()
			case <-sampler.C:
				if err := ev.SamplePassive(ctx); err != nil {
					logger.Printf("sample error: %v", err)
				}
			case <-mCheckNow.ClickedCh:
				tick()
			case <-mPause.ClickedCh:
				paused = !paused
				if paused {
					mPause.SetTitle("Resume Monitoring")
				} else {
					mPause.SetTitle("Pause Monitoring")
				}
				tick()
			}
		}
	}()

	go func() {
		<-mQuit.ClickedCh
		cancel()
		systray.Quit()
	}()

	logger.Printf("AutoWifi tray started (scan interval %s)", ev.Config.ScanInterval)
}
