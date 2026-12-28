# CLI reference

This is the canonical public CLI contract. Privileged ownership, recovery,
Privacy Envelope, restart, and package invariants are defined in
[ARCHITECTURE.md](../ARCHITECTURE.md).

## General rules

- `podlaz` is canonical. Packaged installs also provide the identical `plz` alias.
- The CLI runs as the invoking user and never directly mutates privileged Linux networking.
- Default output is human-readable and redacts credentials, endpoints where not needed for the user task, generated runtime configuration, transaction IDs, and ownership internals.
- Normal lifecycle commands do not prompt.
- `--yes` exists only for destructive profile/subscription deletion in non-interactive automation.
- `--json`, verbose evidence, and low-level recovery controls are exposed only under the advanced surface where they have a concrete diagnostic contract.

Exit codes:

| Code | Meaning |
| ---: | --- |
| `0` | Success. |
| `1` | Runtime/operation failure or an explicitly cancelled destructive action. |
| `2` | Invalid command, argument, or flag. |
| `3` | A diagnostic/status command found a confirmed unhealthy or cleanup-required condition. |
| `4` | Permission/authorization failure. |
| `5` | Required daemon access was unavailable. |

## Primary surface

```text
podlaz connect [profile]
podlaz disconnect
podlaz status

podlaz import <uri|url|file>
podlaz profile <list|show|use|delete>
podlaz subscription <list|show|update|delete>
podlaz autostart <enable|disable|status>
podlaz help
podlaz version
```

Top-level help and command suggestions expose this product surface plus the single
`debug` namespace. Shell completion setup remains available through explicit
`podlaz completion bash|zsh|fish`, `podlaz help completion`, or
`podlaz completion --help`, but is not advertised in everyday help or top-level
command suggestions. They do not advertise the internal validation/planning/check
or handoff policy machinery.

## Import

```bash
podlaz import <uri|url|file>
```

The one import entry point detects supported share URIs, local files, and
subscription sources and routes them through the existing validated/atomic
profile/subscription persistence paths.

Import never connects, starts Xray, contacts the daemon for lifecycle mutation,
or changes privileged host networking.

After import:

- if exactly one profile was produced and no valid profile is selected, its stable ID is selected persistently;
- if multiple profiles were produced, Podlaz never guesses which profile to select;
- an existing valid selection is preserved;
- output shows a concise count/name summary and the next ordinary action;
- subscription URLs, credentials, raw provider JSON, endpoints, UUIDs, and stable profile IDs are not printed merely to support onboarding.

Supported imported material includes VLESS/VMess/Trojan/Shadowsocks share URIs,
Base64 URI-list subscriptions, and native Xray JSON. Native Xray JSON is kept as
sensitive schema-opaque source material so Xray-owned fields survive persistence
and runtime composition; Podlaz does not expose the raw JSON in normal output.
Typed share-URI imports remain normalized profiles. Local and HTTP(S) imports also accept Clash/Mihomo YAML `proxies` lists with VLESS TCP, WebSocket, or gRPC transport and supported TLS/REALITY settings, or a strict Hysteria2 subset (server, port, password, TLS SNI, and ALPN) represented as private native Xray JSON. Unsupported Hysteria2 bandwidth, obfuscation, port hopping, certificate-verification overrides, and other options are rejected. Only the proxy definitions are imported: full Clash client configuration (rules, groups, DNS, mixed-port, unsupported proxy options and other protocols) is not translated. Unsupported semantics are reported, never silently applied or dropped. A recognized malformed JSON or YAML document does not fall back to URI/Base64 decoding. Connection support is subset-specific: imported VLESS, VMess (alterId 0), Trojan (TLS), and Shadowsocks (supported AEAD methods) connect in canonical full-TUN and explicit Proxy-only when accepted by the bundled Xray build. Hysteria2 connects from the defined Mihomo subset through private Xray-native material; no Hysteria2 share-URI format is claimed. Unsupported transports, legacy VMess headers/alterId, and security combinations fail explicitly before privileged network changes. Native Xray JSON uses
schema-opaque runtime composition for canonical full-TUN: Podlaz replaces its
owned TUN inbound, preserves provider-owned egress/routing material, and applies
a collision-free Podlaz egress mark validated by the bundled Xray build before
unsafe host-network mutation. Explicit proxy-only remains a reduced-protection
alternative rather than an automatic fallback.

## Profile selection

```bash
podlaz profile list [--ids]
podlaz profile show <profile>
podlaz profile use <profile>
podlaz profile delete <profile> [--yes]
```

A `<profile>` selector resolves in this order:

1. a positive ASCII decimal (`1`, `2`, …) selects the corresponding **one-based row** in the current sorted `profile list`;
2. `id:<stable-id>` explicitly selects the exact stable ID (required to address an ID made entirely of digits);
3. otherwise an exact stable profile ID;
4. otherwise an exact trimmed, case-insensitive display name that matches exactly one profile.

A numeric selector always identifies its numbered row, even if another profile
has that numeric display name or stable ID. Missing, zero, overflowing or
unsupported numeric forms fail rather than selecting a name. Ambiguous names
fail without guessing; duplicates remain independently selectable by number.
`profile list --ids` reveals stable IDs for disambiguation and scripts. A
number is only a temporary UI selector: rows can change after import,
subscription refresh or deletion, so automation must always use stable IDs.
Every operation resolves the row to its stable ID before changing any state or
sending a request to the daemon. Display names and positions are never
ownership or cleanup authority.

Selected-profile rules:

- `profile use` is the only explicit command that changes persistent selection;
- selection stores the stable profile ID, not the display name;
- `connect <profile>` is a one-shot choice and does not change selection;
- a stale selected ID is cleared rather than retargeted by name;
- if there is no valid selection and exactly one profile exists, Podlaz selects it persistently;
- zero or multiple profiles with no selection produce an actionable error;
- deleting the selected profile clears selection in the same atomic profile-store update;
- subscription refresh/removal that removes the selected stable ID clears selection and never retargets by display-name resemblance.

`profile list` is human-oriented. It prints a `#` column starting at
`1` in the exact stable `profile.Store.List()` order, marks the selected
profile, and omits server endpoints, credentials, raw provider configuration,
and stable IDs by default. `profile list --ids` retains the same row numbers
and selected marker and adds exact stable IDs. Those IDs can be opaque and
may encode provider address material, so they are not shown by the normal list.
`profile show` may show the stable ID and redacted technical metadata, but
not credentials or raw provider JSON.

Profile deletion is destructive persisted user-data removal. Interactive
confirmation names the **resolved** profile and defaults to **No**; empty input
and EOF never authorize deletion. Before removal, the confirmed identity and
the original selector are checked again against current persisted state. If
the profile changed, disappeared, or its numbered row now points elsewhere,
deletion aborts without removing another profile. Non-interactive deletion
requires `--yes`, which rejects **all** positional selectors (even from a
terminal). Use a stable ID for automation.

## Connect

```bash
podlaz connect [profile]
```

Canonical `connect` means full VPN/TUN protection.

For the explicit or selected profile, the normal connection path performs the
existing safe lifecycle internally: profile validation, TUN capability
validation, authoritative recovery/reconciliation, planning, protected connect,
and publishable health verification. Users do not run separate validate, plan,
check, doctor, or recover prerequisites.

Behavior:

- the same already-satisfied healthy full-VPN intent returns success without rebuilding the session;
- another exact Podlaz-owned protected TUN session may be replaced automatically through the existing protected replacement authority;
- TUN-to-TUN replacement preserves the Privacy Envelope and must not create an unprotected handoff gap;
- ambiguous or incomplete ownership blocks replacement;
- foreign VPN/network state is not stopped, adopted, or cleaned up to make connect succeed;
- canonical connect never silently falls back to Proxy-only;
- a profile that is renderable only as Proxy-only fails before privileged mutation and points to the explicit `podlaz debug proxy <profile>` action.

A repeated connect is confirmed by the daemon after serializing lifecycle
mutations, using the current verified generation and exact persisted profile
material. A CLI status obtained before that operation is not a success
acknowledgment. Requests for a different profile use protected replacement only
when the current authority is verified.

A lost response, cancellation, or client deadline after the daemon socket
connects has an **unknown outcome**: the operation may already have committed.
The normal client lifecycle budget is four minutes to accommodate bounded
verification, rollback, and previous-generation restoration. An unknown result
is not a confirmed disconnect or failed connect; inspect `podlaz status` and,
if cleanup/recovery is incomplete, run `podlaz debug recover` before retrying.
HTTP 409 denotes an authoritative conflict, while HTTP 503 denotes unavailable
verification/recovery or unfinished protected cleanup. Neither permits a
Proxy-only fallback or removal of foreign resources.

The old public `--mode` and `--handoff` policy matrices do not exist.

Successful default output is product-oriented:

```text
Connected
Profile: Work
Protection: Active
```

It does not expose provider endpoint identity, generated runtime configuration,
transaction IDs, route/DNS/firewall evidence, or reconciliation internals.

## Disconnect

```bash
podlaz disconnect
```

Disconnect expresses desired inactive state. Repeating it while Podlaz is
conclusively inactive succeeds. Cleanup remains exact-ownership-driven and never
uses observation or historical resemblance as authority. Once owned cleanup is
confirmed, a failed direct route, TCP, or DNS check can produce a warning with a
successful disconnect. Check the ordinary uplink before reconnecting if it is
unavailable. An incomplete owned cleanup still requires recovery.

Successful output:

```text
Disconnected
```

## Status

```bash
podlaz status
```

Default status is deliberately small and uses the product states:

```text
Status: Connected
Status: Connecting
Status: Reconnecting
Status: Disconnected
Status: Unknown
```

Where applicable it also shows:

```text
Profile: Work
Protection: Active
Autostart: Enabled for next boot
```

`Protection: Proxy only` is shown when an explicitly requested advanced
Proxy-only session is active. TUN is not printed as an implementation term in the
normal product view.

`Disconnected` requires conclusive inactivity. Unavailable or incomplete
inspection is `Unknown`, not an optimistic disconnect claim. Confirmed unhealthy
or cleanup-required status returns exit code `3`.

Detailed lifecycle, ownership, routing, DNS, firewall, transaction, and recovery
evidence belongs under `debug`.

## Subscription management

```bash
podlaz subscription list
podlaz subscription show <subscription-id>
podlaz subscription update <subscription-id>
podlaz subscription delete <subscription-id> [--yes] [--keep-profiles]
```

Normal onboarding uses `podlaz import`; there is no separate public
subscription-add flow.

Remote HTTP(S) subscriptions use `User-Agent: podlaz` and the existing stable
private `x-hwid` client identity. Fetch/parse/persistence failures preserve the
last committed subscription/profile state.

`subscription show` does not print the subscription URL. Deletion defaults to
removing profiles owned by that subscription; `--keep-profiles` keeps them.
Destructive confirmation defaults to **No**, and non-interactive deletion
requires `--yes`.

If an update/delete removes the selected stable profile ID, selection is cleared
rather than retargeted.

## Autostart

```bash
podlaz autostart enable [profile]
podlaz autostart disable
podlaz autostart status
```

`autostart enable` snapshots the explicit profile, or otherwise the selected
profile, with canonical full-VPN intent. It validates the same connection
material as canonical connect but does not connect immediately.

The daemon-owned Boot Autostart Manifest remains durable boot policy. A later
`profile use` does not silently rewrite an already-enabled manifest; users must
explicitly re-enable policy to bind a different profile.

`autostart status` shows the bound profile in human terms and shows
`Protection: Proxy only` only for pre-existing durable Proxy-only policy that
must remain interpretable for runtime safety. The redesigned CLI does not create
new Proxy-only autostart policy.

## Debug surface

```bash
podlaz debug --help
podlaz debug doctor ...
podlaz debug logs ...
podlaz debug recover ...
podlaz debug proxy <profile>
```

The top-level help does not enumerate diagnostic flags. Explicitly entering
`debug` reveals them.

### Diagnostics

```bash
podlaz debug doctor
podlaz debug doctor --tun [--verbose|-v|--json]
podlaz debug doctor --core --xray <path> [--json]
```

Diagnostics are read-only. TUN diagnostics inspect authoritative daemon/session,
route, resolver, connectivity, IPv6, and bounded PMTU evidence without repairing
networking or expanding cleanup authority.

When TUN is inactive, the daemon can identify the latest failed TUN attempt
until a new attempt starts, another report replaces it, or the daemon restarts.
An earlier saved result is marked `historical: true` in JSON. A current failure
has a `failure_phase` and no historical marker. If saving fails, the daemon
returns the initiating failure and a failed `report-persistence` check without
a `report_path`. The `lifecycle-failure-*` check records the original failure
and, when available, the scoped DNS result and duration. The primary
classification also considers supplementary probes and can differ.

### Logs

```bash
podlaz debug logs [--follow|-f] [--daemon] [--core] [--since <duration>]
```

`--since` accepts one positive decimal integer plus `s`, `m`, or `h`
(maximum `720h`). Output uses the normal redaction boundary.

### Recovery

```bash
podlaz debug recover [--json]
podlaz debug recover --execute [--json]
```

Recovery inspection/execution is retained because it is a distinct support and
fault-qualification capability. Execution uses only existing exact durable
Podlaz ownership authority. It does not prompt and has no `--yes` flag:
ambiguous/unowned state remains fail-closed and untouched, so confirmation cannot
broaden authority.

JSON retains the existing redacted diagnostic recovery model for support and
automated qualification. A reachability warning after confirmed teardown leaves
recovery successful. Inspect the ordinary uplink if connectivity is still
unavailable.

### Explicit Proxy-only operation

```bash
podlaz debug proxy <profile>
```

This is the single advanced reduced-protection connection path. It is not a mode
matrix and is never an automatic fallback from canonical connect.

Proxy-only does not mutate TUN, routes, DNS, nftables, or firewall state.
Native Xray JSON (including grouped provider profiles) can use canonical
full-TUN when the bundled Xray build accepts the composed runtime config.
Proxy-only remains available as an explicit reduced-protection path, including
for provider material that conflicts with Podlaz-owned full-TUN requirements or
otherwise cannot participate in safe TUN planning.

Default success output makes the protection reduction explicit:

```text
Connected with reduced protection
Profile: Work
Protection: Proxy only
```

## Completion

```bash
podlaz completion bash
podlaz completion zsh
podlaz completion fish
```

Generated completion supports both `podlaz` and `plz`. Dynamic profile
completion prefers human-readable names and descriptions when they resolve to
the intended stable ID. Ambiguous names, numeric names, and names shadowed by
an exact stable ID complete to that profile's stable ID instead; numeric IDs
use the explicit `id:<stable-id>` form. Completion never suggests a profile
selector that would resolve to a different row or profile.

Completion is read-only and does not contact the daemon or mutate networking.

## Removed public/operator surface

The redesign is an intentional clean break. The following are not public
commands/flags and have no compatibility aliases:

- top-level `plan`, `check`, `doctor`, `logs`, or `recover`;
- `profile add`, `profile import`, or `profile validate`;
- `subscription add`;
- public `--mode`, `--handoff`, `--plain`, or lifecycle `--yes`;
- primary list/show JSON schemas that had no durable post-redesign consumer.

The underlying safety-critical daemon/state machinery is not removed by this CLI
cleanup.

## User and daemon files

- User state: `$XDG_CONFIG_HOME/podlaz`, `$XDG_STATE_HOME/podlaz`, `$XDG_CACHE_HOME/podlaz`.
- Profiles and selected stable profile ID live in the atomic user-owned profile store.
- Daemon runtime: `/run/podlaz`.
- Persistent boot policy: `/var/lib/podlaz/boot-autostart-manifest.json`.
- Current-boot Network Session and recovery authority remain daemon-owned state described in [ARCHITECTURE.md](../ARCHITECTURE.md).
