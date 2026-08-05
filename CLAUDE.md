# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## What this project is

AutoWifi is a background agent that automatically connects the user's laptop to whichever known WiFi network is actually fastest, so they stop getting stuck on weak WiFi (e.g. outdoor Xfinity) after walking back into range of something better (home WiFi). No UI is required — it's meant to just run invisibly. Originally scoped as cross-platform (Mac/Windows/Linux desktop, iPhone later), currently **macOS-only, fully implemented and live-deployed** on the user's own machine.

## Commands

```bash
# Build / verify (always run gofmt — CI-equivalent doesn't exist yet, this is the whole check)
gofmt -w .
go build ./...
go vet ./...
go test ./...

# Run a single test
go test ./internal/engine/ -run TestTick_Hysteresis_StaysWhenCandidateNotEnoughFaster -v

# Build the real deployable binary (must go to a STABLE path — the LaunchAgent
# plist hardcodes this exact path; rebuilding to a temp/go-run path breaks it)
go build -o ~/bin/autowifi ./cmd/autowifi

# Redeploy after any change to cmd/autowifi or anything it depends on:
~/bin/autowifi uninstall
go build -o ~/bin/autowifi ./cmd/autowifi
~/bin/autowifi install
```

There is no CI, linter config, or test framework beyond stdlib `testing` — `gofmt`, `go vet`, and `go test ./...` are the entire quality bar currently in place.

## CLI surface (cmd/autowifi)

`add <ssid> <password>` (password `""` for open networks) / `remove <ssid>` / `list` — manage the vault, work regardless of current connection or whether the network is in range. `status` — one-shot snapshot. `learn-current <ssid>` — macOS-only bootstrap, see "Why there's a fingerprint-identity system" below. `run [--once]` — foreground CLI loop, stdout logs. `tray` — same engine, menu bar icon instead (this is what the LaunchAgent actually launches). `install`/`uninstall` — self-installing LaunchAgent for persistent background operation.

## Architecture

**The core abstraction boundary is `internal/platform.WiFi`** (`Scan`, `CurrentStatus`, `Connect`, `Disconnect`). `internal/engine` depends only on this interface plus a small `PasswordLookup`/`SpeedTester` interface — it has zero OS-specific code and is fully unit-tested against fakes (`internal/engine/evaluator_test.go`). Each OS gets its own adapter implementing `platform.WiFi`; only `internal/platform/darwin` exists today. `cmd/autowifi/wifi_darwin.go` / `wifi_unsupported.go` (build-tag split) select the adapter and a recommended `config.Config` at the CLI layer.

**The engine (`internal/engine/`) is a three-tier decision loop**, run once per `Evaluator.Tick`:
1. **Passive scan** (`state.go`) — always-safe bookkeeping: update the observed-networks map, weak-RSSI streak, and idle-gate throughput tracker. Never touches the connection.
2. **Trigger check** (`evaluator.go: evaluateTrigger`) — decides IF a disruptive test is warranted: a much-stronger network appearing, the current one being persistently weak, a periodic "ceiling check" backstop, or simply not being connected to anything. Gated by a cooldown and an idle check (don't disrupt an active call/download) before anything disruptive happens.
3. **Disruptive test** (`runCandidateTest`) — actually connects to the candidate, runs a speed probe (`speedtest.go`, hits Cloudflare's public speed-test endpoint), and only keeps the switch if the candidate beats the current baseline by `SwitchImprovementFactor` (25% by default) — otherwise rolls back. Failed candidates get temporarily blacklisted (`FailedCandidateBlacklist`, default 1h) rather than retried every cycle.

All thresholds live in `internal/config/config.go` (`Default()` / `DefaultSignalBlind()`), not hardcoded — see the doc comments there for what each one means and why the defaults are conservative (a missed optimization is cheaper than a dropped call).

**`internal/vault`** is an app-owned SSID→password store (macOS Keychain via `go-keyring`), independent of whatever the OS itself remembers. **`internal/netid`** is a separate, non-secret SSID↔gateway-fingerprint mapping — see below for why this exists; it's the thing that lets the engine know "what network am I actually on" on macOS.

## Why macOS doesn't use real WiFi scanning (read this before touching internal/platform/darwin)

The original design used CoreWLAN for real scanning/RSSI. **This was scrapped and the code deleted.** Confirmed by hand on this machine: modern macOS will not reveal current/nearby SSID to a process that isn't Developer ID–signed, notarized, and Location-Services-authorized — and this isn't just CoreWLAN, it's system-wide (`networksetup -getairportnetwork`, `ipconfig getsummary`, `scutil show State:/Network/Interface/en0/AirPort` all redacted the SSID for an unauthorized caller, even though `system_profiler` still showed other metadata). Ad-hoc code-signing and enabling Location Services for the host terminal app both had zero effect — TCC apparently won't even offer the permission prompt to a non-Developer-ID-signed binary. Enrolling in the Apple Developer Program ($99/yr) was explicitly considered and **explicitly declined by the user** in favor of a signing-free design. Full investigation notes: `docs/PLATFORM_NOTES.md`.

**The replacement design**, all in `internal/platform/darwin/wifi_darwin.go`:
- **Candidates come from the vault, not a scan.** `Scan()` just returns the user's registered SSIDs (round-robin rotated, since there's no RSSI to rank by). Consequence: **macOS cannot auto-discover unknown open hotspots** — every network, including open ones, must be registered by name via `autowifi add` first. This is a real, permanent scope reduction from the original vision, not a temporary limitation.
- **Network identity comes from the default gateway's MAC address** (`route -n get default` + `arp -n`), which is *not* gated — it's plain IP-layer tooling. `internal/netid.Store` persists a **fingerprint → SSID** mapping (keyed by fingerprint, not SSID — a fingerprint uniquely identifies one physical network, so this avoids ambiguity if a network ever gets taught under two different names).
- **RSSI is always 0** (unavailable). This is *why* `config.DefaultSignalBlind()` exists — it naturally disables the RSSI-based triggers (0 never satisfies "much stronger" or "weak") and shortens the ceiling-check interval to 5 min since that periodic check is now the *only* active re-evaluation trigger, not a slow backstop behind fast RSSI triggers.
- **Safety guard in `evaluateTrigger`**: if `CurrentStatus` reports `Connected=true, SSID=""` (connected but unrecognized fingerprint), the engine refuses to trigger anything at all — it has no name/password to reconnect with if a test went wrong. This is why `autowifi learn-current <ssid>` exists: it's the only way to teach a fingerprint *without* ever risking the connection (it just reads, never connects/disconnects), solving what would otherwise be a bootstrap deadlock (first run always looks unidentified, and an unidentified network can never be tested to learn itself).

## Two real bugs found and fixed this way — don't reintroduce them

1. **Idle-gate sampling granularity bug.** `IdleGateSustainWindow` (15s) was checked against throughput samples taken only once per `ScanInterval` (45s). Since 45s > 15s, a single coarse 45s-*averaged* low sample would trivially satisfy "sustained calm for 15s" the instant it happened — not a real sustained-idle check at all. Fixed by adding `Config.ThroughputSampleInterval` (5s) and `Evaluator.SamplePassive`, a lightweight method safe to call on its own fast ticker, decoupled from the main `Tick` cadence — both `cmd/autowifi/main.go` (`cmdRun`) and `tray.go` run this on a separate `time.Ticker`. Regression test: `TestSamplePassive_TracksIdleGateIndependentlyOfTick`.

2. **`Connect()` false-success bug (the serious one).** `networksetup -setairportnetwork` returns exit code 0 even when the join fails authentication (e.g. wrong password) — confirmed live: a wrong-password attempt against a real candidate left the Mac silently still associated with the *previous* network, and the old code, which only checked "do I have *some* working IP/gateway now," falsely declared success and recorded the *previous* network's fingerprint under the *candidate's* name — corrupting the identity mapping and making `status` lie about what network it was actually on. **Fixed** by capturing the gateway fingerprint before and after the connect attempt: if they're identical and the target SSID wasn't already the name recorded for that fingerprint, the device never actually moved, so it's treated as a failure regardless of the exit code. See the large comment on `Adapter.Connect` for the full reasoning — this is the single most load-bearing piece of logic in the darwin adapter and any future change to connect-success detection must preserve this before/after comparison.

## Current live state (as of this session, on the user's Mac)

- Binary deployed at `~/bin/autowifi` (added to `PATH` via `~/.zshrc`), LaunchAgent installed at `~/Library/LaunchAgents/com.autowifi.agent.plist`, actively running (auto-starts at every login via `RunAtLoad`, restarts on crash via `KeepAlive`, does *not* auto-relaunch after a manual Quit from the tray until next login — this is intentional).
- Vault currently has two entries: `"Nishkas 5G"` (the user's real, currently-connected home network — taught via `learn-current`, fingerprint mapping verified correct) and `"sup"` (the user's phone hotspot — **wrong password currently on file**, not yet fixed by the user, will safely fail + 1h-blacklist + roll back rather than corrupt anything, thanks to bug #2's fix).
- Logs: `~/Library/Logs/autowifi/autowifi.log` (stdout) and `autowifi.err.log` (stderr).

## Roadmap (in order, per explicit user instruction — do not skip ahead)

1. **User will add more real networks** (second home WiFi, portable WiFi, parents' hotspot, etc.) and let it run for real over time to verify multi-network switching actually works end-to-end in practice — this has not yet been observed with more than one *genuinely available* candidate.
2. Iterate on features/fixes based on that real-world testing.
3. Only then: Windows adapter (`netsh wlan` — expected to allow real scanning without a signing gate, confirm by hand rather than assuming), then Linux (`nmcli`).
4. iPhone/iOS last, and only as a reduced-scope Shortcuts-automation-based companion — iOS fundamentally does not allow third-party apps to scan WiFi or run a persistent background switcher, confirmed during initial planning; do not attempt to replicate the full engine there.
