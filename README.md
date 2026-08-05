# AutoWifi

A background agent that automatically connects your laptop to whichever known WiFi network is actually fastest — so you stop getting stuck on weak WiFi after walking back into range of something better.

The original itch: you're outside on Xfinity, you walk back home, and you forget to manually switch to your home network — so you're stuck on the weaker connection until you remember. AutoWifi watches your known networks in the background and switches for you.

**Status: macOS only, working, running in production on the author's own laptop. Windows/Linux/iOS are planned, not yet built — see [Roadmap](#roadmap).**

## How it works

1. You tell AutoWifi about the networks you care about (`autowifi add`) — it stores the password in your OS Keychain, not in a config file.
2. It watches your current connection in the background and periodically checks whether one of your other known networks might be better.
3. When it's worth checking, it actually connects to the candidate, runs a real speed test against it, and compares the result to your current connection.
4. If the candidate is meaningfully faster (25%+ by default), it switches and stays. Otherwise it reconnects you to where you were, no harm done.

It's deliberately conservative about when it does this — see [The switching algorithm](#the-switching-algorithm) below for the actual thresholds. A missed optimization is a lot cheaper than dropping your video call.

## Installation

Requires Go 1.26+.

```bash
git clone https://github.com/neevtamboli10/AutoWifi.git
cd AutoWifi
go build -o ~/bin/autowifi ./cmd/autowifi   # build to a stable path — see note below
```

> **Why a stable path matters:** `autowifi install` (below) writes a LaunchAgent that hardcodes the binary's path at install time. If you rebuild to a different location later, you'll need to run `autowifi uninstall` and `autowifi install` again so the LaunchAgent points at the new binary.

Add `~/bin` to your `PATH` if it isn't already, so you can just type `autowifi` instead of the full path:

```bash
echo 'export PATH="$HOME/bin:$PATH"' >> ~/.zshrc && source ~/.zshrc
```

## Setup

```bash
# Add networks you want it to manage — works even if you're not near them right now
autowifi add "HomeWifi" "your-password"
autowifi add "MyPhoneHotspot" "hotspot-password"
autowifi add "SomeOpenCafeWifi" ""     # empty string for open/no-password networks

# If you're CURRENTLY connected to one of the networks you just added, teach
# AutoWifi to recognize it (macOS-specific bootstrap step, see below):
autowifi learn-current "HomeWifi"

# Install it to run permanently in the background, starting at every login
autowifi install
```

That's it — it's now running invisibly and will auto-start on every future login. Look for "AutoWifi" in your menu bar to confirm.

## Command reference

| Command | What it does |
|---|---|
| `autowifi add "SSID" "password"` | Store a network's password in the vault. `""` for open networks. Doesn't require being near the network. |
| `autowifi remove "SSID"` | Delete a network from the vault. |
| `autowifi list` | Print all known SSIDs. |
| `autowifi learn-current "SSID"` | Teach AutoWifi "the network I'm on right now is called this" — read-only, never touches your connection. Only needed for networks you're normally already connected to when it starts. |
| `autowifi status` | One-off snapshot of current connection + known candidates. |
| `autowifi run [--once]` | Foreground mode, logs to stdout. Useful for watching it work live. |
| `autowifi tray` | Foreground mode with a menu bar icon instead of stdout logs. This is what `install` runs persistently. |
| `autowifi install` | Set up a LaunchAgent so `tray` auto-starts at login and keeps running in the background. |
| `autowifi uninstall` | Remove the LaunchAgent. |

The tray menu also has **Check Now** (force an immediate evaluation, still respects all safety gates) and **Pause Monitoring** (hard stop — no evaluation runs at all until resumed; use this before anything you really can't afford to have interrupted).

## The switching algorithm

Three tiers, cheapest and least disruptive first:

1. **Passive monitoring** (every 45s) — cheap bookkeeping, never touches your connection.
2. **Trigger check** — decides *whether* a disruptive test is even worth doing: a much-stronger network showing up, the current one being persistently weak, or a periodic backstop check every few minutes. Gated by:
   - **Cooldown** (10 min default) — won't hammer a test repeatedly.
   - **Idle gate** — won't run a disruptive test while you're actively using the connection (checks real throughput over the last 15 seconds, not just a single coarse sample).
3. **The actual test** — connects to the candidate, runs a real speed probe, and only switches if it's ≥25% faster than your current network. Otherwise it reconnects you right back.

Every threshold above is configurable in `internal/config/config.go` if you want to tune it.

## macOS-specific limitations (read this if something seems weird)

Modern macOS will not reveal the current or nearby WiFi network's name to a process unless it's Developer ID–signed, notarized, and granted Location Services access — confirmed the hard way, and true even for some of Apple's own command-line tools when called by an unauthorized process. Rather than pay for a signing certificate, AutoWifi works around this:

- **It can't scan for nearby networks.** Every network — including open ones — has to be registered by name via `autowifi add`. It cannot auto-discover an unknown open hotspot the way a phone's WiFi settings can.
- **It identifies networks by their router's MAC address**, not by SSID name, since that information isn't gated the same way. This is why `learn-current` exists, and why status output occasionally refers to "an unidentified network" if it's on something it's never seen before.
- **Testing a candidate briefly disconnects you for real** — there's no sandboxed/virtual way to test a network without actually joining it, so a candidate test does mean a real (usually sub-8-second) interruption. The idle gate exists specifically to avoid doing this while you're actively using the connection, but it's a bandwidth heuristic, not a mind reader — use **Pause Monitoring** before anything critical.

Full investigation notes are in [`docs/PLATFORM_NOTES.md`](docs/PLATFORM_NOTES.md).

## Architecture

Briefly: `internal/platform.WiFi` is the OS-agnostic interface (`Scan`, `CurrentStatus`, `Connect`, `Disconnect`); `internal/engine` implements the whole decision algorithm against that interface with zero OS-specific code and is fully unit-tested against fakes; `internal/platform/darwin` is the only real adapter today; `internal/vault` and `internal/netid` handle credentials and network identity respectively. See [`CLAUDE.md`](CLAUDE.md) for the full deep-dive, including the design decisions and two real bugs that got fixed along the way.

## Development

```bash
gofmt -w .
go build ./...
go vet ./...
go test ./...
```

No CI yet — the above is the entire quality bar.

## Roadmap

1. Real-world multi-network testing (in progress) — verifying switching behavior with more than one genuinely available candidate network.
2. Feature iteration based on that testing.
3. Windows (`netsh wlan`) and Linux (`nmcli`) adapters — expected to allow real scanning without a signing gate, to be confirmed.
4. A reduced-scope iOS companion, last — iOS doesn't allow third-party apps to scan WiFi or run a persistent background switcher at all, so this would realistically be a Shortcuts-automation-based helper rather than the full engine.
