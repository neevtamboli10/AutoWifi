// Command autowifi is the Phase 1 CLI entrypoint (see the plan's Build
// Phases): no tray icon or autostart persistence yet, just enough to
// validate the engine end-to-end by hand — add known networks, check
// status, and run the continuous background loop in a terminal.
package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/ktamboli/autowifi/internal/engine"
	"github.com/ktamboli/autowifi/internal/vault"
)

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(1)
	}

	var err error
	switch os.Args[1] {
	case "add":
		err = cmdAdd(os.Args[2:])
	case "remove":
		err = cmdRemove(os.Args[2:])
	case "list":
		err = cmdList(os.Args[2:])
	case "status":
		err = cmdStatus(os.Args[2:])
	case "learn-current":
		err = cmdLearnCurrent(os.Args[2:])
	case "run":
		err = cmdRun(os.Args[2:])
	case "tray":
		err = cmdTray(os.Args[2:])
	case "install":
		err = cmdInstall(os.Args[2:])
	case "uninstall":
		err = cmdUninstall(os.Args[2:])
	case "-h", "--help", "help":
		usage()
		return
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n", os.Args[1])
		usage()
		os.Exit(1)
	}

	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprint(os.Stderr, `autowifi — automatically connects to the fastest known/open WiFi network

Usage:
  autowifi add <ssid> <password>     Add a network to the vault (password "" for open networks)
  autowifi remove <ssid>             Remove a network from the vault
  autowifi list                      List known networks
  autowifi status                    One-shot scan + current connection snapshot
  autowifi learn-current <ssid>      Teach AutoWifi that <ssid> is the network you're on right now
                                      (macOS bootstrap step — see docs/PLATFORM_NOTES.md; run this
                                      once for each network you're normally already connected to,
                                      alongside 'add' if it needs a password)
  autowifi run [--once]              Run the monitoring engine in the foreground, logging to stdout
                                      (--once runs a single tick and exits)
  autowifi tray                      Run the monitoring engine with a menu bar icon instead of stdout logs
                                      (this is what 'install' launches automatically)
  autowifi install                   Install + start a LaunchAgent so 'tray' runs automatically at
                                      login and stays running in the background (macOS only for now)
  autowifi uninstall                 Remove the LaunchAgent installed by 'install'
`)
}

func cmdAdd(args []string) error {
	if len(args) != 2 {
		return fmt.Errorf("usage: autowifi add <ssid> <password>")
	}
	v := vault.New()
	if err := v.Add(args[0], args[1]); err != nil {
		return err
	}
	fmt.Printf("added %q to the vault\n", args[0])
	return nil
}

func cmdRemove(args []string) error {
	if len(args) != 1 {
		return fmt.Errorf("usage: autowifi remove <ssid>")
	}
	v := vault.New()
	if err := v.Remove(args[0]); err != nil {
		return err
	}
	fmt.Printf("removed %q from the vault\n", args[0])
	return nil
}

func cmdList(_ []string) error {
	v := vault.New()
	known, err := v.List()
	if err != nil {
		return err
	}
	if len(known) == 0 {
		fmt.Println("no known networks yet — add one with: autowifi add <ssid> <password>")
		return nil
	}
	for _, ssid := range known {
		fmt.Println(ssid)
	}
	return nil
}

func cmdLearnCurrent(args []string) error {
	if len(args) != 1 {
		return fmt.Errorf("usage: autowifi learn-current <ssid>   (run this while already connected to <ssid>)")
	}
	if err := learnCurrent(args[0]); err != nil {
		return err
	}
	fmt.Printf("learned: you're currently on %q\n", args[0])
	return nil
}

func cmdStatus(_ []string) error {
	wifi, err := newWiFi()
	if err != nil {
		return err
	}
	ctx := context.Background()

	current, err := wifi.CurrentStatus(ctx)
	if err != nil {
		return fmt.Errorf("current status: %w", err)
	}
	if current.Connected {
		fmt.Printf("connected: %s (RSSI %d dBm, %.2f Mbps observed throughput)\n",
			current.SSID, current.RSSI, current.BytesPerSecond*8/1_000_000)
	} else {
		fmt.Println("not connected")
	}

	scans, err := wifi.Scan(ctx)
	if err != nil {
		return fmt.Errorf("scan: %w", err)
	}
	fmt.Printf("\n%d network(s) in range:\n", len(scans))
	for _, n := range scans {
		fmt.Printf("  %-32s RSSI %4d dBm  %s\n", n.SSID, n.RSSI, n.Security)
	}
	return nil
}

func cmdRun(args []string) error {
	once := false
	for _, a := range args {
		if a == "--once" {
			once = true
		}
	}

	wifi, err := newWiFi()
	if err != nil {
		return err
	}
	v := vault.New()
	speedTest := engine.NewCloudflareSpeedTest()
	logger := log.New(os.Stdout, "", log.LstdFlags)

	ev := engine.NewEvaluator(recommendedConfig(), wifi, v, speedTest, logger)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-sigCh
		logger.Println("shutting down...")
		cancel()
	}()

	logger.Printf("autowifi engine starting (scan interval %s)", ev.Config.ScanInterval)

	tick := func() bool {
		d, err := ev.Tick(ctx)
		if err != nil {
			logger.Printf("tick error: %v", err)
		}
		if d.Action != engine.ActionNone {
			logger.Printf("decision: action=%s reason=%s candidate=%s currentMbps=%.1f candidateMbps=%.1f",
				d.Action, d.Reason, d.CandidateSSID, d.CurrentMbps, d.CandidateMbps)
		}
		return true
	}

	if once {
		tick()
		return nil
	}

	// The fast sampler keeps the idle gate's "sustained calm" check honest
	// at real wall-clock granularity — see Config.ThroughputSampleInterval
	// and Evaluator.SamplePassive's doc for why this must run independently
	// of (and faster than) the main scan/trigger ticker below.
	sampler := time.NewTicker(ev.Config.ThroughputSampleInterval)
	defer sampler.Stop()

	ticker := time.NewTicker(ev.Config.ScanInterval)
	defer ticker.Stop()
	tick() // run immediately on startup rather than waiting a full interval
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			tick()
		case <-sampler.C:
			if err := ev.SamplePassive(ctx); err != nil {
				logger.Printf("sample error: %v", err)
			}
		}
	}
}
