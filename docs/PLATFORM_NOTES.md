# Platform Notes

## macOS: no CoreWLAN, vault-driven instead

**Finding (confirmed by hand, macOS 26.5.2 / "Sequoia-era" WiFi stack):**
modern macOS will not reveal the current or nearby SSID to a process that
isn't Developer ID-signed, notarized, and granted Location Services
authorization. This isn't specific to our code — on the test machine, even
Apple's own CLIs redact it for an unauthorized caller:

- `networksetup -getairportnetwork en0` → `"You are not associated with an AirPort network"` (false — it was connected)
- `ipconfig getsummary en0` → `SSID : <redacted>`, `BSSID : <redacted>`
- `scutil show State:/Network/Interface/en0/AirPort` → `SSID_STR : ` (empty)
- `system_profiler SPAirPortDataType` → `<redacted>:` (though this one, being a privileged system app, still shows RSSI/channel/security for the redacted network)

We tried the two free workarounds before concluding this: enabling Location
Services for the host app in System Settings (no effect — the grant doesn't
transfer to a plain executable with no bundle identity), and ad-hoc
code-signing the binary (`codesign -s -`) (no effect — no system permission
dialog is ever offered to an ad-hoc-signed Mach-O; TCC appears to require an
actual Developer ID for CoreWLAN to even consider prompting). Real signing
requires enrolling in the Apple Developer Program ($99/yr) — a cost decision
we explicitly deferred rather than assumed. See git history around the
`internal/platform/darwin` rewrite for the CoreWLAN version of this adapter
if that decision changes later; it worked structurally (compiled, linked,
scanned via `CWWiFiClient`), it just returned empty/redacted results without
signing.

**What we do instead:** the current `internal/platform/darwin` adapter
never asks the OS "what networks are nearby." Instead:

- **Candidates** come from `internal/vault` — the SSIDs the user has
  explicitly registered via `autowifi add`. This means **macOS cannot
  auto-discover unknown open hotspots** the way the original vision
  described — every network, including open ones, must be registered by
  name up front. This is the real cost of skipping paid signing.
- **Current network identity** is derived from the default gateway's MAC
  address (`route -n get default` + `arp -n <gateway>`), which is *not*
  gated the same way — it's plain IP-layer tooling, not the WiFi framework.
  `internal/netid` persists a learned SSID ↔ fingerprint mapping so the
  adapter can recognize "I'm on HomeWifi" again later without ever reading
  an SSID from the OS.
- **RSSI is unavailable** — always reported as 0. This naturally disables
  the RSSI-based triggers in `internal/engine/evaluator.go` (the delta and
  weak-current conditions can never fire against a constant 0), leaving the
  periodic ceiling check and the not-connected trigger as the only active
  triggers. `config.DefaultSignalBlind()` shortens that ceiling interval
  (5 min instead of 20) since it's now the primary re-evaluation mechanism,
  not a slow backstop behind fast RSSI triggers.

**Safety-critical consequence:** if the engine can't identify the current
network (`CurrentStatus.Connected=true, SSID=""`), it has no name/password
to reconnect with if it ever left. `Evaluator.evaluateTrigger` refuses to
trigger any test/switch at all while on an unidentified connection — see
the guard at the top of that function. This means **every network you're
normally already connected to needs to be taught once**, via:

```
autowifi learn-current "HomeWifi"
```

run while actually connected to it. This only reads the current gateway
fingerprint and records it — it never touches the WiFi connection, so
there's no risk of the chicken-and-egg problem of needing to already be
identified to safely test anything. Pair it with `autowifi add "HomeWifi"
"password"` if the network needs a password remembered for later
reconnects.

## Windows / Linux (Build Phases 3-4, not yet implemented)

`netsh wlan show networks` and `nmcli dev wifi list` are expected to return
real SSID/RSSI without any equivalent signing/authorization gate (see the
architecture research this project started from). If that holds, those
adapters can implement real scanning directly against `platform.WiFi` and
should use `config.Default()` (RSSI-based fast triggers), not
`config.DefaultSignalBlind()` — confirm this by hand once those adapters
exist, per the plan's verification section.

## Non-goal, reconfirmed

Captive portal networks, WPA2/3-Enterprise (802.1x), and iOS remain out of
scope for v1 — unchanged from the original plan.
