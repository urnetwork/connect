# Go Style Guide

In the URnetwork code, the following Go style is used. A few conventions — notably the `self` receiver name and the verbose usage+type field naming — intentionally diverge from idiomatic Go; they are deliberate house rules, not oversights.

## Naming

- Treat acronyms and initialisms as ordinary words in Go identifiers: capitalize only the first letter of each acronym, not every letter. Write `EvmTxManager`, `Tcp`, `Rpc`, `Http`, `Api`, `Json`, `Id`, and `Uid`, not `EVMTxManager`, `TCP`, `RPC`, `HTTP`, `API`, `JSON`, `ID`, or `UID`. At the start of an unexported identifier, lowercase the whole acronym: `evmTxManager`, `tcpConnection`, `rpcClient`, `clientId`, and `validatorUid`. Apply this consistently to types, functions, methods, fields, variables, constants, and test names in code we write. This deliberately differs from standard Go initialism conventions.
- Preserve identifiers required by external packages, generated bindings, or interface contracts, and preserve serialized field names and protocol formats unless changing that contract is explicitly part of the task. Rename an owned identifier and all its references together; a naming-only change must not alter behavior or wire compatibility.
- Our receiver name is `self`: `func (self *T) f(...)` (pointer receiver) or `func (self T) f(...)` (value receiver).
- Our canonical name for a `sync.Mutex` guarding state is `stateLock`.
- Field and variable names are slightly more verbose than standard Go, so usage and type can be inferred from the name. The scheme is usage + type:
  - Maps: `map[K]V` is `usageKVs` — e.g. `activeNetworkIdUsers` for a `map[Id]User` of active users. Note the plural `s`.
  - Slices: `[]T` is `usageTs` — e.g. `activeNetworkIds` for a `[]Id` of active networks. Note the plural `s`.
  - Variables: `T` is `usageT` — e.g. `activeNetworkId` for the active network `Id`.
  - Use the shortest type token that stays unambiguous: `Id`, not `Identifier`; but never abbreviate past recognition (`activeNetworkIds`, not `activeNetIds`).
  - When the value already implies its type, drop the type token: concrete objects are named by usage alone (`session`, `client`, `transferBalance`). Keep the type when dropping it would confuse an identifier with the object it names — an `Id` stays `clientId`, never `client`.
  - Short names like `t`, `s`, `ts` are fine in a small scope with few locals, where the type is obvious from nearby context.

## Identifiers

- Our `Id` type is a ULID. ULIDs put a millisecond creation timestamp in their high bits, so ids are **lexicographically ordered by creation time** — and we rely on this in several places: `MAX(id)` / `MAX(id::varchar)` selects the most-recently-created row of a group, and `ORDER BY id` stands in for `ORDER BY create_time`. The ordering survives the `uuid` column type and its `::varchar` canonical form (the timestamp is in the leading bytes, and hex sorts in value order), so it holds in SQL as well as in Go.
- The timestamp is **client-local**: an id carries the clock of whatever minted it, so id order is a dependable time order within a single source but is not a global clock across sources (two ids minted on different machines can be out of true order by the clock skew between them). When strict or cross-source ordering matters, order by an explicit server-set timestamp column instead.

## Randomness

- Secrets, keys, nonces, tokens and unguessable ids: `crypto/rand`.
- All other randomness: the top-level `math/rand/v2` functions (`rand.IntN`, `rand.N`, `rand.Shuffle`, ...). Never import `math/rand`.
- Production code never builds a seeded generator. A type that needs its own uses `connect.NewSecureRand()` (`random.go`: ChaCha8 seeded from `crypto/rand`). No generator seeded from the clock, an id, a counter or a fixed value, and no fallback to one.
- Deterministic generators (`rand.NewPCG`, a fixed-seed `rand.NewChaCha8`) belong only in tests, benchmarks and simulations, with a comment saying why.
- Randomness that shapes traffic is security relevant, however small: padding, timing jitter, path, exit, strategy and server choice, probe and sample selection.
- `random_rule_test.go` enforces this.

## Package layering

**A package must never import its own subpackages.** Dependencies point one way:
a subpackage may import its parent or a peer, never a child. This is the same rule
the Go standard library follows.

The package clause, not just the directory, determines this boundary. An
internal `_test.go` file declaring `package connect` is part of connect and must
obey the same rule. A root `_test.go` file declaring `package connect_test` is a
separately compiled consumer package; it may import connect and its subpackages
without adding those imports to connect. This is not a test-file exemption:
non-test files and mismatched package names cannot claim that boundary. Keep any
bridge to private fixtures in a `_test.go` file; do not export production APIs
solely to make external tests reach private code.

The reason is that a parent importing a child inverts the dependency: the child is
supposed to be a detail of the parent, but the compiler now treats the parent as
depending on it, so the child's API is frozen by its own parent, cycles become easy
to create, and "what depends on what" stops being readable from the directory tree.

If a parent and a child need to share code, that code belongs in the **parent**, not
in a child the parent then imports. Do not reach for `internal/` to get around this
— `internal/` controls *visibility*, not *direction*, and a parent importing
`internal/x` is still a parent importing a child.

Shared code that several files in one package need is just a file in that package.
Name it for what it is, and prefix the files of a cohesive group so the grouping
survives the flattening:

```
proxy/
  relay.go            <- the shared bidirectional copy, used by http and socks
  http.go
  socks.go            <- the public SocksProxy
  socks5_server.go    <- the socks5 protocol implementation, one package,
  socks5_addr.go         grouped by filename prefix rather than by directory
  socks5_associate.go
  socks/main.go       <- a CHILD (package main) importing its parent: allowed
```

An identifier that no longer crosses a package boundary should be unexported. A
name is exported to cross a boundary, not as decoration; collapsing a subpackage
into its parent is a good moment to shrink the public surface back to what callers
actually use.

## SDK

**Each complex screen has one sdk view controller, and the apps only draw it.** The view controller owns the screen's state, rules and actions. It subscribes to the sources the screen needs, makes the screen's API calls, and decides what the screen shows: which indicator, which button state, which error. It exposes one snapshot of that state, one coalesced change listener, and the actions. Android, Apple, Windows and Linux draw the snapshot with their own strings and call the actions. Each app keeps only what is truly its own, such as the secret store, transports and privacy controls (owner decision, 2026-12-08).

The reason is that logic left in the apps gets reimplemented four times. The copies drift apart, and every fix has to be made four times.

- A view controller implements `ViewController` (`Start`, `Stop`, `Close`) and opens from `ViewControllerManager` in `sdk/view_controller.go`, like the existing ones. It is exported to the apps through gomobile and cgo. A controller of a sidecar screen opens from the `Sidecar` instead (`sidecar.OpenMemoryViewController`), or from the `Api` where the screen also shows without one, since the desktop apps and ur.io have a `Sidecar` but no device.
- A new rule goes into the screen's view controller, with its tests in the sdk, and lands before the apps change. An app never derives a rule from the snapshot, such as "running with no latency yet, so show a spinner"; add a field to the snapshot instead.
- Snapshots exposed to the apps carry a `Version` that increases on every change, because gomobile's generated equals ignores list contents: without it, an app that keeps the value it holds when the next one is equal (Android's Compose state, Kotlin's state flows) drops a change in a list alone (`sdk/snapshot_versions.go`; the guard is `sdk/binding_equality_guard_test.go`). Android's build and the nightly also fail on state in the app that holds a value whose equals can't tell it from the one before (`sdk/tools/androidstatescan`; reviewed exceptions, each with its reason, are in android's `binding-state-allowed.txt`).
- Formatting with an app's own strings, and following its platform's UI conventions, stay in the app. That is not duplication.
- Flow logic that is not a screen, such as sign-in, claims and purchases, follows the same rule: its decisions, state and error choices live in the sdk.

## Comments

- Prefer short inline comments (`// ...` inside a function), 1–2 lines per point unless more is truly needed.
- Put a doc comment at the top of each file, type, and function/method declaration, summarizing the architecture and edge cases. These can be as long as needed, but aim to be concise. Push information that applies throughout a type or file up to the type or file header instead of repeating it — in particular, concurrent goroutine safety.
- Do not repeat the field or function name in its comment — the name is already on the declaration, so repeating it is redundant. Keep comments short and terse but effective. (This intentionally diverges from Go's start-with-the-name doc convention.)

## Bug fixes

- Every bug fix in every repository must include a deterministic regression test that exercises its root cause.
- This applies to product bugs. A fix to a test, a fixture or the test harness itself (a flaky test, a fixture race, test isolation, a harness teardown) needs no regression test of its own: do not write meta tests. Validate such a fix by comparing failure rates before and after under the conditions that exposed it (owner decision, 2026-12-09).
- When a bug is found, look for adjacent and similar issues before considering the fix complete. A bug represents a flaw in the reasoning that produced it, and the same flaw may be applied elsewhere — check the surrounding code, sibling call sites, and other copies of the same pattern.

## Commits

- No AI attribution in commit messages, in any repository: no `Co-authored-by:` trailer for anyone, no "Generated with" footer or other trailer that names an AI tool, no AI tool's noreply address, and no AI session or task link. Commits that already have one stay as they are; history is not rewritten (owner decision, 2026-10-14).
- `.githooks/commit-msg` rejects such a message. Install it once per clone, and its worktrees share it: `git config core.hooksPath .githooks`, or, in a clone that keeps git-lfs or gofmt hooks in `.git/hooks`, a copy at `.git/hooks/commit-msg`. Do not use `--no-verify` to get past it. `.githooks/commit-msg --scan <git log arguments>` lists commits that reached a branch without the check.

## Database migrations and deploy order

- **Migrations apply before any code deployment.** `bringyourctl db migrate` runs while the previous release still serves, and a new release's startup readiness requires the schema head. So every migration must work with the release that is running when it applies. It may add tables, columns, indexes, functions and permissive guards. It may not drop or narrow anything the running release reads or writes, and it may not bound the running release's work (a role default such as `transaction_timeout`) before that release honors the bound.
- **Destructive changes are post-deployment cleanup migrations.** Dropping a table, column, index, trigger or guard the previous release uses, tightening a constraint, or bounding long work belongs in a later cleanup migration. Merge it only once every running job that reads or writes the database (api, connect, taskworker, alt, proxy, gossip, mcp, monitor) runs a release that no longer depends on what it removes.
- **Prove compatibility against the running release before migrating.** Plan the running release's real query shapes (from `pg_stat_statements`) against a schema migrated to head with sequential scans disabled, and check dropped objects, new guards and session defaults against its code paths. When a pending migration is not compatible, fix the running release first, or split the migration into an additive part and a cleanup.

## Routing keys

A routing key is a value that decides *which* instance of something a message belongs to: the sequence lane (`Pack.force_stream` / `Pack.companion_contract`), the session role and identity companion (`TransferFrame.session_role` / `session_companion`), the handshake generation (`EncryptedControl.epoch_id`). Adding one is never a single-site change.

- **Peer messages are path-independent for correctness.** `TransferKey` selects the logical send sequence and its lane/session; it does not select a transport path. The sequence's destination-keyed multi-route writer may use any live route to that peer, including exchange, direct P2P, or a multihop stream. Route knowledge may influence that choice for performance, but correctness must not depend on which route wins. In particular, do not add a transport-local stream id to `TransferKey`, the send-sequence identity, or the serialized transfer path.
- **Source identity and transfer identity stay separate.** A receive callback gets the authenticated source as its `TransferPath` argument and the receiver-visible lane/session as `peer.TransferKey`. `TransferKey` must not repeat the source id already carried by the callback path. A reply normally sends to `source.SourceId` and passes `peer.TransferKey` as a send option so the peer's logical lane is reproduced without threading a transport path through the application.
- **A selectable route must be usable end to end.** One connected local adjacency does not make a multihop stream live. Keep its transport alias unavailable while the stream is establishing, publish it only after end-to-end readiness succeeds, and withdraw it when the stream disconnects or loses readiness. An incomplete route is establishment state, not a slower route that ordinary traffic may try.
- **Every delivery path must carry the key.** A message usually reaches its consumer by more than one route — the in-order drain and an optimistic fast path, a per-item call and a batch call, a live path and a replay/resend path. One path that omits the key silently reintroduces the entire class of bug the key was added to fix, and it surfaces only in the narrow race where that path wins. Adding a key is therefore: define it, stamp it at every producer, and grep for **every** consumer entry point before calling the change done.
- **Sender-local state that selects a route must be visible to the receiver**, or the receiver cannot distinguish two live things and will collapse them into one — dropping whichever it decides is "older". If a key must stay off the wire, the sender is responsible for never running two things that differ only by it.
- **Prefer routing a mismatch over judging it.** A message from another instance is evidence about that instance, not about this one. Judging it here produces a wrong verdict on state it does not describe (a proof for another generation fails signature verification and looks like an attack), and the wrong verdict is usually sticky. Route it, ignore it, or converge onto it.
- **Order the key when the instances are ordered.** `Id` is a ULID, so generations compare directly: older is a straggler to drop, newer is a signal to converge. Without an ordering the receiver can only tell "different", which is not enough to decide who should move.
- **Unauthenticated routing keys cannot establish permanent ordering floors.** A peer-supplied generation is a routing hint until authenticated evidence binds that exact value. TLS completion or a signature over an exporter does not authenticate an outer `epoch_id`. Restrict adoption to the message that starts the generation, ignore foreign responses and proofs, and release any temporary ordering preference when the attempt ends so a forged maximum cannot block recovery.
- **A key with a single-slot consumer needs the key checked before the slot is taken.** Pending/first-wins state (one buffered proof per epoch, one head per sequence) is a resource a stale message can consume; validate the key first, or a straggler denies the slot to the message that belongs there.

## Packet flow and durable state

- **Work that holds locks needed by packets must never query PostgreSQL. Inline per-packet work must never query PostgreSQL either.** This includes indirect model/controller calls, SDK hooks, and cold cache loads on that path. Repeated forwarding and allowance checks use bounded Redis projections, with no PostgreSQL fallback or setting that can enable one.
- A missing, expired, malformed, or unavailable packet-path projection refuses or drops the packet with bounded per-owner/per-pair admission. Never busy-wait or retain a per-packet retry queue. Contract allowance admits at most one Redis recheck per pair per second; when admission is unavailable, only an already-valid cached lease can allow delivery. Hold no packet-needed lock during I/O. Cap positive caching at five seconds and never past the returned lease deadline, respecting both absolute contract expiration and Redis freshness.
- **Contract-hole keys use source and destination client IDs in canonical order.** The current count key is `contract-hole:v2:{<lower-client-id>:<higher-client-id>}:count`; both contract directions share its counter and membership set, and a self-pair counts each contract once. A valid positive lease allows and a valid zero denies; missing, expired, malformed, or unavailable evidence is unknown and denies. A count without matching expiring membership is not positive authority.
- Committed contract creation adds one deduplicated member and increments its count; a newly added member renews the pair's count and membership TTL to the maximum contract lifespan, currently 60 minutes. Duplicate creation does not renew it. A meaningful final party close, dispute, terminal outcome, or deletion removes the member and decrements the count; removing the last member deletes both keys. A checkpoint preserves a resumable contract and never extends its immutable deadline. Each member expires at its own signed, persisted deadline even if a later creation extends the pair's TTL.
- There is no periodic contract-hole refresher or packet-triggered source rebuild. Old queued refresh handlers and post retries drain as no-ops without rescheduling. Existing missing projections, including eligible legacy contracts, remain unknown and refuse delivery until a new eligible creation or explicit independent initialization/repair supplies evidence. Legacy NULL deadlines are not retroactively given a 60-minute lifespan; new signed deadlines do not prove legacy coverage or expiry.
- Asynchronous work supporting packet flow may query PostgreSQL, including work triggered by a packet, provided packet delivery does not wait for it and it holds no packet-needed lock during I/O. Key lookup, multihop route setup, contract creation, acknowledged close, and settlement keep that independent owner. Snapshot shared state under its lock, then release the lock before durable I/O.
- One-time proxy-device configuration and identity setup may query PostgreSQL after the proxy id signature and authenticated peer are verified. Coalesce construction by proxy id, bound failed retries, and reuse the live device; ordinary packets must not repeat setup queries.
- A packet-path performance fix needs a deterministic regression at the real receive/forward entry point. Use a PostgreSQL acquisition tripwire for the entire inline path, and hold independent setup or control I/O at a barrier to prove established delivery still progresses. Verify healthy reuse, cold/missing/error behavior, admission boundaries, cancellation, and payload ownership. Include actual constructor wiring and a stale compatibility setting so a mocked authorization helper cannot hide an enabled source path; document the setup, control, and explicit repair boundaries.

## Hosted devices

**A hosted device never sends its own traffic from the host.** A hosted device (sdk `HostedIncompatible`, connect `MultiClientSettings.NeverRouteLocally`) runs on a server for a user elsewhere, so its local route would leave from the server's own address and network. No port, protocol, destination, override or setting routes its traffic locally, and its multi client's local nat has no egress (`LocalUserNatSettings.NoEgress`): every flow is blocked or offered to the provider network.

- `TestMultiClientNeverRouteLocallyHasNoLocalTraffic` (connect) guards this. A change to a route, a security rule or the local nat keeps it passing, and a new way to reach the local route adds its case to the sweep.

## Operator services are excluded from the tunnel

**An app's calls to the operator's services never go through its tunnel.** The operator services are:
- the platform API (`api.bringyour.com`, `api-v4.`, `api-v6.`);
- the platform connect connection (`connect.bringyour.com`, `connect-v4.`, `connect-v6.`);
- the other operator domains, such as the connected proxy's device-rpc endpoint `api.<proxyHost>`.

Those calls, and the DNS lookups that resolve them, leave outside the tunnel in every state: connecting, connected, out of data or balance, failed and retrying, and with the kill switch armed.

The control plane has to work when the data plane can't. An app that has used its data must still read its plan, redeem a code and take an offer. Its connect connection must stay up to carry the tunnel. A control channel or transport routed through the tunnel it controls is a routing loop; in Firefox, that loop deadlocks the whole browser (see the extension's `bypass-rules.ts`).

- **Exempting the entire app is preferable.** Where the platform allows it, exclude the whole app process from the tunnel rather than individual hosts, sockets or domains. That covers DNS and every state, cannot miss a new operator endpoint, and needs no socket-level hooks. Examples are Android excluding its own package from its `VpnService`, and Linux running the GUI in the daemon's exempt cgroup. Exclude by domain or socket only where a whole-app exemption is impossible. One case is the browser extension, which shares the browser with the user's own traffic, so it lists the operator domains in its proxy bypass rules instead.
- The exemption covers the app itself and nothing else. It never covers the user's browser, other apps, or processes the app launches (a browser opened for a ur.io page, `xdg-open` and the like start outside the exempt scope). It never weakens the kill switch for any other traffic. A ur.io page the user opens in a browser still goes through the tunnel.
- A change that adds a way to reach an operator service (a new HTTP client, host, transport, process or tunnel mode) keeps those calls outside the tunnel, and a test shows it.

## Connected apps hold traffic until a provider is available

**Once the user presses Connect, every app captures the user's traffic into the tunnel and holds it there while no provider is available, kill switch on or off.** Nothing the user sends leaves on the ordinary route while they are connected. That holds whether the connect has just started, providers are still being found, every provider was lost, the tunnel has carried nothing for a while, or the user is out of data or balance. Traffic waits, or is refused and retried by the user's apps, until a provider answers or the user presses Disconnect.

A connected VPN that quietly sends traffic in the clear breaks the one promise the product makes. Keeping the user online is never a reason to send their traffic outside the tunnel.

- **Capture starts at Connect, not at the first working provider.** Routes, the tun device, the proxy and firewall policy go in before any provider is proven, and the destination is set before the first packet is captured, so no packet takes the local route while the connect is in flight.
- **A tunnel that carries nothing is not torn down to the ordinary route.** A watchdog that sees no inbound traffic or no exit may restart or reconnect the tunnel, keeping capture in place, and the app tells the user it is waiting for a provider. It never ends the session to the local route on its own. Only the user's Disconnect does that.
- **Restarts the app starts on its own keep traffic held.** Any teardown, restart or recovery the app or service begins by itself while the user is connected keeps capture in place and the user's traffic blocked until it reconnects, kill switch on or off. That covers a watchdog verdict, an SDK that stops answering, a storm guard, an egress or DNS repair escalation, a lost link between the GUI and its service, a settings or key change, and a version mismatch. Only the user's Disconnect, quitting the app, or a crash of the whole service follows the kill switch.
- **The kill switch governs only the times the tunnel is not running:** the service or tunnel process has died, a start has failed, the app was killed, or the user is disconnected. Then, off means traffic uses the ordinary route and on means it is blocked. It never changes what happens while connected.
- Every platform does this: android, apple, windows, linux and the browser extension. The extension keeps its proxy set and holds browser traffic while connected; it does not fail over to direct when the proxy stops answering. The extension has no kill switch: Disconnect simply removes the proxy, and the browser goes back to its own settings.
- This rule doesn't change the separate exemptions: the app's own calls to operator services (see "Operator services are excluded from the tunnel"), the user's local network, and the per-rule exceptions in the safety policy, such as SMTP on port 25 once connected (while a connect is set up, port 25 is held with everything else).
- **Providing is not the user's traffic.** While the kill switch blocks a disconnected device, the app's own provider traffic (with Provide on) still flows. The block covers the user's own traffic only.
- **A hold no app comes back for follows the kill switch.** If the service restarted itself and no app reconnects the held session within 2 minutes, the service treats it as the app having quit: off lifts the block, on keeps it.
- A change that adds a tunnel state, a watchdog, a failover or a new platform keeps connected traffic held, and a test shows that a connected session with no provider sends nothing on the local route.

### Tunnel edge cases

Every app handles each situation below the same way. "Held" means the user's traffic is captured and goes nowhere: packets are dropped or refused and the user's apps retry. "Ordinary route" means the device's own connection, outside URnetwork. "Blocked" means the kill switch's firewall or VPN floor stops the user's traffic while no tunnel carries it. The browser extension has no kill switch; its column is the "off" column with the proxy in place of a tunnel.

**While the user is connected (after Connect, before Disconnect), the kill switch makes no difference:**

| Situation | What happens |
|---|---|
| Connect pressed, the start gate still reading a stale balance | Held from the press. Admitted: the connect goes on inside the same capture. Refused for balance: the device returns to exactly its state before the press (this is not the user's Disconnect, so no new block), and the upgrade prompt shows. A read that fails or times out admits. |
| Connect pressed, no provider proven yet | Held. Capture and the destination are in place before the first packet; nothing waits for a proven exit. |
| Every provider lost, or none available | Held. The app reconnects in place and shows that it is waiting for a provider. |
| The tunnel carries nothing (no inbound, no exit) | Held. A watchdog may reconnect in place, with backoff. It never ends the session to the ordinary route. |
| Out of data or balance, or the client limit is reached | Held, as before, until data, a plan or a slot is available. |
| No usable network (Wi-Fi drops, airplane mode) | The session is kept and traffic is held. The network coming back re-dials. |
| The separate `ur tun` helper cannot restore a required route or rule | Report the failure and keep the remaining routes and socket bindings for retry. Require coverage of every enabled address family before confirming default traffic again. An upstream route can appear before the next refresh. |
| The Windows `ur tun` helper loses its packet reader or pipe writer | End the failed session, release its adapter and notify the caller through the closed pipe. The caller can no longer rely on that session for capture. |
| Captive portal (hotel or airport Wi-Fi login) | The portal can't load while connected. The user presses Disconnect, signs in, and connects again. |
| The app or service restarts itself: watchdog, SDK not answering, storm guard, egress or DNS repair, lost GUI-to-service link, Retry, a settings or key change, a version mismatch, another sign-in | Held across the restart. The floor goes in before routes come down, so there is no gap. The session is restarted in place where the platform allows. |
| Held session that no app comes back for within 2 minutes (for example the app was force-quit while the service restarted itself) | Treated as the app having quit: follows the kill switch, as in the next table. |

**When the tunnel is not running, the kill switch decides:**

| Situation | Kill switch off | Kill switch on |
|---|---|---|
| The user presses Disconnect | Ordinary route | Blocked until Connect, or the switch is turned off |
| The user quits the app | Ordinary route | Blocked, as for Disconnect |
| The user's Connect fails before a tunnel comes up | Ordinary route | Blocked |
| The service or tunnel process crashes or is killed | Ordinary route | Blocked: the block must survive the process (on Windows, persistent filters; on Linux, the nft floor) |
| A clean service stop, restart or upgrade | Ordinary route | Blocked: the floor stays across it |
| Signed out | Ordinary route | The account's block is removed with the session |

**Exemptions, in every state above:**
- The app's own calls to operator services and the DNS lookups that resolve them (see "Operator services are excluded from the tunnel").
- The user's local network.
- Provider traffic, while the device shares its connection (Provide on). A block covers the user's own traffic, never the provider's.
- The user's split tunnel bypasses: the apps and hosts a split rule sends outside the tunnel, and the names of the bypassed hosts, which resolve with the device's own resolver (owner decisions 2026-12-21: "the kill switch protects only traffic meant for the VPN"; bypassed DNS is native). Everything else stays held, its DNS included: a tunnelled name never resolves in the clear while held. Where the tunnel keeps capturing (Apple, Android) the sdk does this (`split_bypass.go`: `SplitBypass.ClassifyHeld`, `UpgradeMux.SetSplitBypass`); where a firewall floor holds traffic (Windows, Linux) the floor lifts the bypassed addresses and apps (sdk `SplitTunnelPlan.BypassHostRoutes`), and a bypass by name stays held there. A hosted device has no bypass.
- The safety policy's own rules: once connected, SMTP on port 25 uses the ordinary route. While a connect is set up (from the press, through the start gate's balance read, until the tunnel has its destination) port 25 is held with the rest, kill switch on or off (owner decision 2026-12-18). With the kill switch off, two more kinds of traffic the safety rules drop use the ordinary route: a program's own protocol on its TCP port below 1024 (SSH, FTP, plain IMAP and POP3), and unrecognized encrypted traffic, on the app's retry. Everything else the port and address rules refuse is blocked and refused at once, as with the kill switch on, unless a split rule of the user routes it (owner decision 2026-12-26; connect `ip_security_local_route.go`). Changing these is a separate decision.

**Ways out of a block.** A user must never be stuck offline. Every one of these lifts a kill-switch block, and each has a test:
- turning the kill switch off;
- pressing Connect;
- signing out;
- uninstalling or repairing the app (upgrades keep the block);
- an explicit revert run with admin rights (for example `urnetworkd --revert`).

**Known platform limits** (each written in the platform's report and its docs, never hidden):
- **Apple:**
  - If the packet-tunnel process itself dies, traffic uses the ordinary route until Connect On Demand restarts it, kill switch on or off. Only `includeAllNetworks` would close that, and it would also push the app's own operator calls and App Store purchases into the tunnel.
  - With the kill switch off, a Connect from a device with no tunnel up still sends traffic on the ordinary route until the packet tunnel's first settings apply: the app saves and loads the VPN profile and the system launches the extension (estimated well under two seconds; on iOS with Provide on, one message and one settings apply). The extension captures first, before the macOS lease wait, from the last start's saved addresses or connect's defaults. Only `includeAllNetworks` would close the rest. Before the VPN profile exists (the first connect after install) there is no hold during the start gate's balance read, so a refused connect never raises the VPN permission prompt.
- **Android:**
  - When the OS reports no network at all, the tunnel steps aside even with the kill switch on. If the app is killed, the OS removes the VPN unless the user has set Always-on VPN with Block connections without VPN.
  - With the kill switch off, traffic uses the ordinary route from the tap until the system's VPN interface is established (estimated a fraction of a second; the start gate's read no longer counts). Always-on VPN with Block connections without VPN closes it.
- **Windows and Linux:**
  - Any connect, and reconnecting from a block, briefly lets the system's own name lookups out, up to a minute on Windows, so the service can find the platform again; on Linux this includes the start gate's balance read. Everything else stays blocked.
  - On Linux, lookups made through the system resolver by other libraries inside the GUI (the embedded web view, for example) fail while traffic is held.
  - On Linux kernels without nftables' socket cgroup match, a connect from a machine with no floor in place is not floored, because the service could not exempt its own traffic. Traffic uses the ordinary route until the tunnel's routes apply.
- **Browser extension:**
  - While the proxy is not set (the user disconnected, the extension is disabled, or another extension or policy controls the browser's proxy), the browser uses its own settings. No extension can block a browser it isn't proxying.
  - A connect that must create a new client on the server keeps the saved client's proxy set until the new client's proxy replaces it; requests through a saved client that is gone simply fail. The first connect after install has no saved proxy, so the browser uses its own settings until the first client's proxy comes back (one API call, or up to three at the plan's client limit) (owner decision 2026-12-18).

A change to any tunnel state, watchdog, restart path, failover, kill-switch behaviour or platform adds its case to this table in the same change, and a test pins it.

## Receive callbacks and reliable-carrier backpressure

Send and receive sit on opposite sides of the backpressure contract. **Senders block**: a packet/frame send is allowed to wait (buffer full, contract wait, write timeout) because blocking the producer is how backpressure propagates toward the source. **Shared receive callbacks buffer and refuse**: a callback serving unrelated flows must never block, because stalling it stalls everyone behind the stall. A dedicated socket reader may retain one already-read message from an exactly identified reliable physical lane until fixed downstream capacity or cancellation. At a complete independently framed message boundary, refusal is also recoverable when the protocol still has a retry owner. It may add retransmission latency; it does not corrupt subsequent framing or create a permanent sequence hole merely because the physical carrier is reliable.

- **Refuse overloaded complete-message handoffs without tearing down shared work.** A shared receive callback must use a 0 timeout. If full, drop/refuse and count the message while preserving the ACK/retry custody described below; keep the resident, shared carrier and unrelated flows live. Return any extra pooled share retained for the refused handoff; a borrowed callback buffer remains its caller's property. Never propagate one destination's downstream wait through a callback that serves unrelated work.
- **Classify the exact physical receive lane, not the connection family.** Hybrid H3 publishes separate reliable-stream and DATAGRAM routes; production P2P publishes separate SCTP and native-datagram routes. H1, QUIC stream, SCTP, and framed internal TCP readers may retain only their one already-read complete message while waiting for fixed queue capacity or cancellation. H3 DATAGRAM over DNS or on the server, outer DNS datagrams, and native P2P datagrams remain zero-wait and counted on refusal; the client's own H3 DATAGRAM reader waits by the argued exception below. Unknown/custom lanes retain the compatibility policy rather than being guessed reliable.
- **The final Client-to-Pack handoff must preserve ACK and retry custody.** Shared callbacks remain zero-wait even for complete Packs received on a reliable lane. Refusal must leave the exact item eligible for retry; do not advance the delivered prefix or publish a selective/cumulative acceptance promise for an undelivered item that has no retained recovery owner. If admission already advanced that state, make the transition reversible or retain bounded custody; simply removing cancellation is not proof of safe refusal. A dedicated reader may retain one message under the fixed count/byte-bounded lane contract, but Transfer ordering alone does not justify blocking a shared pump.
- **A bounded carrier adapter may separate admission from forwarding.** The carrier reader must still offer into that adapter with a zero-wait send and drop immediately on refusal. One adapter-owned forwarding worker may wait on its consumer, because the carrier reader is insulated by the queue; the queue must have independent hard message and byte bounds, cancellation must join the worker, and every queued pooled buffer must be returned before lifecycle completion. Do not share that waiting worker across independent carrier readers.
- **An unreplayed raw byte-stream fragment cannot be dropped and skipped.** If the refused unit is arbitrary stream bytes rather than a complete independently recoverable message, continuing can corrupt the stream's framing. Close the smallest affected stream/connection generation whose protocol requires reconnect; do not wait in a shared callback. This rule does not apply merely because a complete Transfer message arrived over TCP, QUIC or SCTP. Authentication failure, malformed framing, terminal revocation and explicit lifecycle shutdown keep their separate close rules.
- **Do not call a blocking send from inside a receive callback.** A send blocks by design, which makes it exactly the thing a receive callback must not contain. Hand the data to a queue owned by a sender goroutine instead, with a 0-timeout enqueue as above.
- **Identify the recovery owner at the exact refused boundary.** A complete retriable Transfer message can be refused after carrier delivery while its originating sender still owns retry. Physical carrier ACKs do not transfer application delivery responsibility. If an end-to-end ACK or application acceptance has already released that retry owner, retain the accepted item or use the protocol's explicit recovery/failure path; do not silently discard it or ACK an undelivered duplicate. No-ACK messages use their defined loss semantics and refusal counters, not an invented retry guarantee or unrelated-flow teardown. Never infer this contract from H3/P2P or reliable-carrier metadata alone.
- The failure shape when this rule is broken is **head-of-line blocking across unrelated flows**: receive delivery is fanned out from shared pumps (a dispatch shard serves many flows; a client receive loop serves every sequence from a source), so one blocked callback parks every flow sharing the pump. One dead destination whose return send blocks for its full write timeout can starve delivery for all live destinations for that entire window — observed as flows that look dead on arrival while their peer is provably alive.

The device-side tun write is one deliberate callback exception, documented at its call site: its synchronous handoff provides flow control; provider TCP replay is a bounded recovery backstop for loss after Transfer delivery. The provider's local-NAT TCP return callback is another: it runs on one flow's socket-reader or recovery goroutine, with origin bytes retained until the inner TCP acknowledges them. It may retry Transfer admission synchronously on that dedicated flow goroutine to propagate pressure without manufacturing retransmissions. Dedicated exact-lane reader waits above retain fixed ownership and end at capacity or lifecycle cancellation. Do not put these waits behind a shared callback worker, extend them to UDP/ICMP/datagram lanes, or infer them from a transport family. An exception must be argued like these — in a comment, from the specific loss model — not assumed.

The provider TCP sequence's pure-acknowledgement worker is also per flow. It may retain its single regenerable acknowledgement while bounded Transfer admission waits, because refusing it after construction can stall the peer behind a full send window. Provider or flow cancellation joins that wait and returns the pooled packet. This exception does not apply to duplicate resets, unreachables, arbitrary synthesized controls, or public receive callbacks; those still use zero-wait refusal on the shared workers.

The client's H3 DATAGRAM reader is the one exception for a datagram lane. The carrier reader there is quic-go's packet loop: it offers each DATAGRAM to the connection's own receive queue with zero wait, and a full queue drops it at once and counts it as this lane's refusal. That queue is a bounded carrier adapter as above, with hard message and byte bounds inside the connection's memory claim, and the reader is its one forwarding worker, for one lane of one connection. What the reader reads, the connection has already received and acknowledged at the QUIC level, so dropping it there gains nothing: it slows no sender, and the queue in front already bounds the memory. It only loses a user's own datagrams, which are sent with no acknowledgement, so nothing sends them again. The reader may therefore retain its one already-read message until route capacity or the end of its connection, whoever ends it. It holds up no other lane, no connection and nothing in QUIC. The exception does not apply to H3 DATAGRAM over DNS, to native P2P datagrams, or to the server's readers.

## Load and recovery

- **Budget retry amplification.** Count failed attempts' downstream work across callers and replicas, including setup and cleanup. Coalesce equivalent attempts, back off repeated failures, and stop retrying definitive failures for unchanged inputs.
- **Bound work examined, not just results returned.** Startup, cleanup and metrics must bound work per pass as backlogs grow. Use indexed cursors for database scans; checkpoint resumable progress so one failed item does not restart the scan.
- **Recovery must remain runnable under pressure.** A wait must not depend on work needing the same occupied worker, held lock or exhausted capacity. Prove recovery can dispatch while ordinary admission is blocked.
- **Queued work keeps its owner's lifetime.** Until explicit ownership transfer, preserve the operation's deadline and cancellation across capacity waits. Retiring that owner must withdraw waiting work while shared parents remain live. A later write timeout does not bound earlier admission.
- **Capacity changes need total-cost accounting.** Include descriptor arrays, retained roots, child budgets and native resources. Increase queue depth only with a draining consumer and measured performance benefit, keeping latency, fairness and total memory within declared bounds.

## Idempotent API requests

A client can send one API request more than once. The HTTP strategy resends a written request on another route when its socket goes silent, and callers retry after errors and timeouts. So every API operation must be safe to repeat. Make it safe on the server, with a client idempotency key where the request has no natural key, and never rely on a client not resending (owner decision, 2026-12-10).

There are two layers, and they do different jobs:
- **The model keeps integrity.** Transactions and constraints keep every invariant, however many identical requests arrive.
- **The key makes a retry's answer repeatable.** A retry of one operation gets that operation's answer instead of running it again.

The hard question is when an operation has failed. After that point, a user who tries again starts a new operation, with a new key (owner guidance, 2026-12-10).

- **Classify every non-GET route.** A route is one of three kinds:
  - naturally idempotent: a repeat changes nothing;
  - idempotent through a natural key it already carries, such as a request id, report id, registration id or purchase token;
  - keyed.

  A route is keyed if a repeat has any effect: a second email or SMS, a minted client, code, key or secret, a charge or credit, spent quota or budget, or another third-party call. A new route declares its kind in the same change.
- **One key per logical operation, and the app decides where an operation starts.** Don't infer an operation from its URL and body.
  - **Created:** the key is created when the operation starts. A user's choice to try again starts a new operation, with a new key, even when the request is identical.
  - **Reused:** the same key goes on every transport resend, and on the automatic retries inside the operation while the outcome is unknown: no answer, a transport error, or an in-progress answer.
  - **Retired:** the operation's end retires the key. That is a definitive answer, success or refusal (including an answer the client discards), or the failure below.

  Two requests in flight never share a key, and a new operation never reuses one.
- **Decide when an operation has failed.** Every operation has a deadline, and the deadline ends before the server's record of the key expires.
  - **Definitive answers:** a success or a final refusal ends the operation.
  - **Not sent:** a refusal the client makes before sending anything, such as a call without the credential its route needs, is definitive too: the server never saw the request. Mark its error (`connect.RequestNotSentError`), and the operation ends with that refusal as it is: no retry, and no report that it may have taken effect. Once a request of the operation may have reached the server, a later refusal before sending leaves the outcome unknown. Mark only a request nothing of which was written.
  - **Unknown outcome:** retry with the same key until the deadline.
  - **At the deadline:** the operation has failed with an unknown outcome. The client reports the failure and retires the key. Don't retry on a timer after that: only a new operation, such as the user trying again, sends the request again.

  The first copy may still have run, so the model must make that second operation safe.
- **The model keeps its integrity under duplicates.** Two identical requests, sent together or one after the other, with the same key, different keys or no key at all, must never break an invariant.
  - **How:** enforce invariants in the model with transactions, unique constraints, row locks and compare-and-set, not with the key.
  - **Not:** a check-then-insert that two requests can both pass.
  - **Declare the second effect:** each route states what a second operation does, for example "a second code voids the first", or "a second purchase is a second order", and that effect must leave every invariant intact.

  A route whose model a duplicate can break is a bug, keyed or not.
- **The server deduplicates by caller and key.** Scope the record to the authenticated principal, not the token, so a resend under a refreshed token still matches. A route that reads no credential scopes it to the route. Bind the record to a fingerprint of the request: a different request under the same key is never run under that key, and never answered with another request's result.
  - **After the first copy finished:** a repeat gets the first answer.
  - **While the first copy still runs:** a repeat waits briefly, then gets an in-progress answer telling the client to retry later. It never runs a second time.
- **Record final answers, and give back the key when a retry must run.** Record successes and final refusals. Release the key on a server error or a panic, so that a retry runs again. That means a committed effect must never be answered with a server error:
  - finish post-commit work under a bounded context detached from the request (`context.WithoutCancel` with a deadline);
  - when the effect is a single database transaction, record the answer in that transaction.

  Contract creation is the exception: it gives its request id back on a refusal too, and records only the contracts it creates. Its refusals, such as too little balance or no permission, depend on state that changes between the retries of one contract need, so a retry must be decided again (owner decision, 2026-12-11).
- **Choose storage by what a duplicate costs.**
  - **Money:** record durably, in PostgreSQL in or alongside the handler's transaction, and fail closed when the store is unavailable.
  - **Cheaper effects:** use Redis and fail open: the request runs unrecorded, as before keys existed.

  Stored answers can hold credentials. Seal them, keep them only as long as the retry window needs, and never log idempotency keys or the headers that carry them.
- **Pass keys on to third parties.** A handler that calls a provider with idempotency support, such as Stripe or Circle, derives that provider's key from the request's key, one per object it creates. A provider without such support, such as email, SMS or Slack, can repeat a send that timed out after the provider accepted it; make the recorded answer cover a send that failed or timed out.
- **Carry the key on every path to the operation.** When an operation reaches the server by more than one path, put the key in the message itself and deduplicate in the controller or model, where every path passes. For example, contract creation arrives as frames over HTTP control, hosted local control, the resident and the taskworker. This is the routing-key rule "every delivery path must carry the key", applied to requests.
- **Resend keyed requests; don't block resends.** Don't add client logic that refuses to resend a written request to protect a route that isn't idempotent: make the route idempotent instead. Once the server deduplicates a route, clients may resend its keyed requests, or hedge them on another route.
- **Header.**
  - Clients send the key in `X-UR-Idempotency-Key`.
  - A server that runs each key once says so in every answer, with `X-UR-Idempotency: 1`. The client sends a second copy of a keyed request that waits on a silent route only to a server whose last answer said it (`net_http_idempotency.go`), so a server that ignores keys runs a request once, as before.
  - Servers also accept the standard `Idempotency-Key`.
  - Go's net/http replays a request that carries `Idempotency-Key` after an ambiguous write. That is only safe against a server that deduplicates.
- **Test the repeat.**
  - **Root-cause test for a keyed route:** sends the same request with the same key again after the first copy ran, and asserts one effect and the first answer.
  - **Also test** a copy that arrives while the first is still running, and a different request under the same key.
  - **Model test:** two identical requests with different keys, and two with no key sent together, leave every invariant intact.
  - **Client tests:**
    - a retry carries the same key, and a new operation, such as the user trying again, carries a new one;
    - an operation whose outcome is still unknown at its deadline is reported as failed, and isn't retried after it.

## Tunables live in settings

- **Struct methods read settings objects.** Encode settings used by a struct's methods in its settings object, rather than global constants. Each settings type must have a `Default*Settings()` constructor that returns a new instance on every call, with no shared mutable settings or nested state.
- **No global or hard-coded tunables.** Every timing value is a field of the owning component's settings struct: timeouts, intervals, debounces, holdoffs, grace periods, TTLs, backoff bases and caps, jitter bounds. So is every other value that sets a limit or tunes behavior: retry counts, concurrency caps, and size and count limits, protocol and format limits included. The value is set by the settings' `Default...Settings()` constructor and read from the settings instance where it is used. Do not add package-level `const`/`var` tunables, and do not write inline duration or count literals into logic.
- **Why.** A number buried in a constant cannot be tuned per owner or platform (mobile, desktop, provider, server). A test cannot override it without waiting out real time. And it drifts out of sight of whoever tunes the system next. One field, one default, one doc comment keeps every tunable discoverable and overridable.
- **One default, one place.** The defaults constructor is the only source of a default value. Platform policies and owners adjust the settings they pass down (the `applyMobile...` pattern) rather than keeping a second copy of the number. Document each field with its unit, the reason for its default, and what a zero or negative value means (for example "non-positive disables").
- **Only identifiers stay constants.** Enum values, field numbers, error, type and statement codes, version numbers, magic strings, and mathematical and cryptographic constants stay named constants. A protocol or format limit, such as a wire size or a maximum length or count, is a settings field whose default is the protocol's value. Changing it is a protocol change, so a deployment never changes it on one side alone. A limit both ends share lives in one settings object in the package that defines the format, and each side's settings carry it, so its default stays in one place. Tests may use literals to configure settings.
- **Migrate when you touch it.** When a change touches code that reads a legacy constant tunable, move that tunable into settings in the same change, as with process-global budgets below.

## Concurrency and goroutine safety

- By default, package-level functions are assumed safe for concurrent use, and a type's methods are assumed NOT safe unless the type documents otherwise.
- **Budgets are owned by instances, not by the process.** A client, probe, device, transport group, or other lifecycle owner constructs its own memory, carrier-count, queue, and concurrency budgets and passes them through settings to the instances it creates. Descendants may share an explicitly passed parent budget when they belong to the same owner; unrelated instances must not silently contend for a package-level singleton. A default settings function may choose limit *values*, but it must not return a shared mutable budget object. Do not add new `Set...Budget` process-global controls or use a process-global budget as a shortcut for per-instance ownership; migrate legacy globals at the owning construction boundaries when touching them. The Go runtime memory limit and shared allocator free-list bounds are process resources, not substitutes for owner-level admission budgets.
- **DoH state follows the same owner boundary.** Each independent probe, hosted device, or tunnel owns its resolver cache, request admission, and lifecycle. Sharing immutable resolver settings or a parent directory is fine; sharing a mutable DoH cache or semaphore between unrelated owners is not. Test simultaneous owners and verify closing one leaves the other's resolver usable.
- Hold a lock across the smallest scope that needs it. The idiom is an immediately-invoked closure: `func() { self.stateLock.Lock(); defer self.stateLock.Unlock(); ... }()`.
- Every potentially infinite loop must take a context (for cancellation) and rate-limit itself (to avoid busy-spinning).
- Use `connect.Reconnect` for reconnect rate limiting.
- Prefer `connect.MonitorValue[T]` over a bare `Monitor` whenever the thing being watched is a value. It pairs the value with its notification so neither half of the contract below can be broken: `Get` hands back the value and a channel armed at the same instant, and `Set`/`Update` notify inside the same critical section (and only on an actual change, so a loop that elects the value it also watches converges instead of waking itself forever). Reach for a bare `Monitor` only when the state is not a single comparable value.
- A `Monitor` has two halves, and both fail silently. **Every mutation of the monitored state must notify**, and **every consumer must subscribe immediately before its read**. A mutation that forgets to notify parks its waiters forever — a monitor with no `NotifyAll` at all is dead on arrival and nothing will tell you.
- Notify from inside the same locked scope as the mutation, so the state change and its notification cannot be separated: `func() { self.stateLock.Lock(); defer self.stateLock.Unlock(); if self.x == x { return }; self.x = x; self.monitor.NotifyAll() }()`. Gate the notify on an actual change — an unconditional notify lets a loop that also writes the state wake itself in a cycle.
- `NotifyAll` closes the live channel and swaps in a fresh one, so a channel from `NotifyChannel` is a one-shot edge: once it fires it stays fired until you re-subscribe. A loop that waits on a channel it never re-subscribes to will hot spin the moment it takes a wake without exiting.
- Subscribe *immediately* before reading the monitored state — `update := monitor.NotifyChannel()` — then `select` on it while waiting for changes. When the state is lock-guarded, subscribe and read in the same locked scope.
- Nothing may block between the subscribe and the read. Both orderings fail silently, in opposite directions:
  - subscribing *after* the read loses an update: a change in between closes the channel that was already discarded, so the loop stalls until an unrelated change arrives.
  - subscribing well *before* the read duplicates work: a change in that gap is already carried by the read, and it also closed the channel that was subscribed, so the next iteration fires immediately and redoes the same work on identical state.
- The monitor delivers edges, but a read of the current state delivers a level. Any change that lands before the read is already in the result, so re-arming for it does not "avoid missing" it — it double counts it. Keep the gap between subscribe and read empty and the two agree.
- A coalescing emitter — at most one emit per epoch, carrying the complete state — waits for the change, sleeps the epoch, and only *then* subscribes and reads/emits. Subscribing before the epoch sleep is the duplicate case above: the burst's changes are already in the snapshot, and they leave the next round armed, so an identical emit fires one epoch later. See `DeviceLocal.watchNetworkPeers` in the sdk for the reference shape.

## Goroutine lifecycle

- Start a type's internal management goroutines in its constructor, so the returned object is already fully running. The lifecycle loop is conventionally `func (self *T) run()` — lowercase, internal, started by the constructor. When a type has a single internal lifecycle/maintenance loop (e.g. one goroutine that periodically evicts TTL state), name it `run`; give specific names only when a type has several distinct long-lived loops.
- Exception: when an external manager must clean up after the lifecycle, expose `func (self *T) Run()` (uppercase) instead. The manager calls `Run()` after construction and tears the object down when `Run()` returns. Casing carries the meaning: lowercase `run()` is internal and self-started; uppercase `Run()` is externally driven.
- A client-owned callback must never call `Client.CloseAndWait` directly. Receive, forward, ack, contract-status, contract-stats, encryption-event, peer-identity, and P2P callbacks can execute inside the worker tree that `CloseAndWait` joins; calling it there can self-join forever. A callback may request non-joining `Close`/`Cancel`, or hand shutdown to an owner goroutine outside the client tree.
- Out-of-band control is an explicit ownership boundary. The client's launcher is owned until `SendControl`/`SendControlWithCtx` returns; after return, the OOB implementation owns its request, frames, and callback and the client does not join that external work. The `CloseContract` fallback started with `context.Background()` after client shutdown uses the same transfer deliberately. It retries transient failures inside its one admitted request, within `ContractManagerSettings.CloseReportRetry`, because the report's identity makes an exact repeat harmless; server-side contract expiry is its failure backstop.
- Wait with `time.After` inside the run loop by default; we don't reach for `time.Timer` for the convenience of it.
- Exception — hot-path timer reuse: in a per-packet (or otherwise hot) loop, where profiling shows the per-iteration `time.After` allocation is a significant share of allocations, reuse a single `time.Timer` instead. Create it with `time.NewTimer(0)` before the loop, `defer timer.Stop()`, and `timer.Reset(d)` immediately before each blocking `select` that reads `timer.C`. This relies on go1.23+ timer semantics, where `Reset` guarantees no stale fire is delivered afterward, so the drain dance is unnecessary and the initial already-fired state is harmless. Reach for this only with a profile that justifies it, not preemptively.
- **Detection bounds and healthy-operation tolerance are correctness; never trade them for CPU.** Preserve both how long a stalled operation may run and the full budget a healthy operation may use. Reusing an earlier deadline can reject a healthy successor early. A callback watchdog must not expire a successor from a stale observation or close a connection after physical I/O succeeded but before its owner resumed. Native socket deadlines preserve this completion boundary; replacing them needs deterministic tests for both orderings, as well as exact stalled-I/O controls.
- **Prove heartbeat redundancy on the actual path.** TCP's idle + interval × count is a conditional idle-probe schedule, not a universal dead-peer bound: outstanding data suppresses keepalive probes, so retransmission or application deadlines may govern instead. QUIC has its own acknowledgement and idle rules. A successful buffered heartbeat write alone does not prove the peer received it. Test loss with real transport behavior and preserve an independent liveness owner for every route sharing a listener, including ordinary HTTP and streaming services. A heartbeat timer advances only after a successful frame write; filtered input must not postpone it. See server/CPUOPT-KEEPALIVE.md.
- **Shared detection work must not wait on logging or other external callbacks.** Publish every owner's recovery state independently of the sink, bound pending diagnostics, and release queued references on unsubscribe/cancellation. A noncancellable logger call may outlive shutdown; do not join it from the detection owner's close path. Test a blocked sink with healthy siblings and another detection pass.

## Logging

- Components log through a `Logger` (see `log.go`), not the global glog functions.
- Guard every verbose log statement that takes format arguments — `if self.log.V(2).Enabled() { self.log.Infof("[tag]...", a, b) }`, never a bare `self.log.V(2).Infof("[tag]...", a, b)`. The variadic arguments (and any `fmt` / `.String()` work among them) are boxed into an `[]any` at the call site *before* the level is checked: Go's variadic + interface-dispatch semantics defeat escape analysis, so a disabled level still heap-allocates on every call. The `Enabled()` guard skips all of it. This matters most on per-packet paths but is the rule everywhere, for consistency.
- Unconditional `Infof` / `Warningf` / `Errorf` (no `V(n)`) always emit, so they need no guard; a verbose call with no arguments boxes nothing and needs none either.

## Formatting and structure

- Format with `gofmt`.
- Write binary size constants as products of well-known decimal values, such as `1024 * 1024` or `16 * 1024 * 1024`, rather than shifts such as `1 << 20` or `16 << 20`.
- Inline single-use helper logic as a local closure at its call site (`f := func(...){ ... }; f()`) rather than pulling it out into a separate named function.

## Tests

Temporary investigation helpers and diagnostic programs must be written in Go
by default. Use another language only when a clear task-specific requirement
or concrete benefit justifies it; if Go is unavailable, prefer Python as the
fallback. The helper should exercise the same Go dependencies and data model as
the system when that matters to the finding. Do not infer a Go-path root cause
from a different-language reproduction without cross-validating it in Go.

- **Test data must never contain production identity or secrets.** Do not copy
  tokens, credentials, private route prefixes, customer/account identifiers,
  real hostnames or domains, public or private IP addresses, or other live
  configuration values into test code, fixtures, golden files, comments, or
  snapshots. Use visibly synthetic names, `.example` hostnames, RFC-reserved
  documentation addresses (`192.0.2.0/24`, `198.51.100.0/24`,
  `203.0.113.0/24`, and `2001:db8::/32`), and generated test-only identifiers.
  When reproducing a length, collision, parser, or topology boundary, construct
  an equal-or-more-demanding synthetic value and test the invariant rather than
  retaining the production literal. Sanitize any production capture before it
  becomes a fixture; keep necessary raw incident evidence outside the source
  repository under its restricted evidence policy.
- **Deterministic reproduction is a completion gate.** A product bug fix is not complete until a regression test deterministically reproduces the pre-fix failure and verifies the corrected behavior. Use explicit barriers, hooks, or state transitions to force the relevant ordering; do not make sleeps, short negative timeouts, queue-length polling, or scheduler luck the primary proof. Race, ownership, stale-generation, and topology bugs each need a test at the layer where the broken behavior is observable so the same issue cannot silently return through another path.
- **Crypto implementations have a full parity test against a vetted one.** Code of ours, in any repository and language, that computes or checks something cryptographic (a primitive or its arithmetic, a signature, recovery, MAC, hash or key derivation, a handshake or record format, an encoding that is signed or hashed) ships with a test that compares it with a vetted implementation, such as Go's `crypto/*`, `golang.org/x/crypto` or decred's secp256k1: the same results over accepted and refused inputs, the edge values, randomized inputs with a logged seed, and published vectors where they exist. Comparing with our own earlier version is not enough. The test runs in the normal unit test run; a fuzz target or a longer run is an addition, not a replacement (owner, 2026-12-18).
- **Client timeouts, fallbacks and stall rules pass the cellular suite.** A change to any of them (an exit's ack or gap lifetime, a ping, evaluation or dial deadline, a mode fallback or its wait, a delay-signal censor) must pass the cellular suite, `go test -run TestCellular` (`cellular_test.go`, `cellular_transport_test.go`, `cellular_delay_test.go`, `cellular_upload_test.go`), which runs the client path over a deterministic slow cell link (`cellular_link_model_test.go`): calibration on Wi-Fi alone does not show what a slow cell link does to a timeout. A fix for a failure on cellular adds its case there (owner, 2026-12-11).
- **Exercise the composed path.** For cross-layer bugs, use public entry points with the relevant admission, duplicate suppression, acknowledgement and downstream-refusal policies enabled. Test a canceled child with shared parents and healthy siblings still running.
- **Qualify one aggregate test candidate.** When several candidate fixes are ready to evaluate, combine all changes expected to improve the result into one candidate. Run full correctness and performance qualification on that combined candidate. Use focused tests to reproduce each failure and verify its fix. Test a fix in isolation or try a different combination only when needed to diagnose a specific failure or interaction.
- **Overload tests must prove isolation and recovery.** Saturate the actual receive boundary while a healthy sibling remains active. Verify immediate refusal, unchanged shared lifetime, exact retry/deduplication, counted no-ACK loss, no false delivery ACK and balanced buffer ownership. Retain fatal-error and explicit-shutdown controls.
- **Benchmark enabled production behavior.** Use effective constructor settings and enabled features. Match workloads, timing boundaries and calibration; report failed attempts beside latency percentiles, and measure allocation and full-footprint costs.
- Each test is a top-level `func TestXxx(t *testing.T)`. Normal (positive) tests do not use `t.Run` subtests: if cases are logically separate, write separate top-level tests; if they are homogeneous variations of one thing, use a plain table loop (`for _, c := range cases { ... }`) reporting with `t.Errorf`/`t.Fatalf`.
- `t.Run` is appropriate only when the subtest boundary itself is the point — notably when a test deliberately runs a subtest that is expected to FAIL and asserts that failure. The subtest isolates and captures the failure so the parent can check it.

## Struct creation

- When initializing structs, always use explicit field names — `T{field: value}`, not `T{value}`.

## Capitalization

- In comments we do not use all upper case. If there is an important concept, use a concise name in lowercase for readability. Use plain words for names where possible e.g. "identity companion"

## Locking

- Never acquire another connection of a resource type while the caller still holds that type. A model function must call the callee's `...InConn`, `...InTx`, or corresponding `...InX` variant and pass the caller's connection or transaction; add that variant when it is missing. Keep acquisition at the outer ownership boundary. PostgreSQL `Db`, `Tx`, `OwnedTx`, `MaintenanceDb`, `MaintenanceTx`, and `ReplicaDb` all count as the same connection type, even when they use different pools. Redis connections likewise share one type. The rule applies directly and through helpers: PostgreSQL may call Redis while retaining its PostgreSQL connection, but a callee reached through Redis must not acquire PostgreSQL again until that original connection is released. Different connection types may be held together only without reacquiring any type already held.
- Never nest database transactions, including savepoints. A model function running inside a caller's transaction must use that same transaction through the callee's `...InTx` variant. Beginning the first transaction on an existing caller-owned connection is allowed; beginning another transaction or savepoint while a transaction is active is not.
- Minimize contention wherever possible; allow eventual consistency and asynchronous exception cleanup when they reduce contention, and document the consistency tradeoff and recovery behavior.
- Functions that are expected to be called with one or more state locks should be named "*WithLock". Inversely, functions that do not have "*WithLock" should expect to be called with no state locks.
- Operations on locked state should be as tightly scoped as possible.
- Calls to external objects must not hold a state lock. This is generally an implication of the "WithLock" rule.
- Locks must always be acquired in consistent order.
- Do not use re-entrant locks because they will mask locking issues.

## Message Pool

Pool buffers (`MessagePoolGet`) have a single owner that is responsible for returning them (`MessagePoolReturn`). Ownership moves by these rules:

1. **A successful send takes ownership.** When a buffer is handed to a sender and the send returns success, the sender now owns the buffer and is responsible for returning it.
2. **An unsuccessful send leaves ownership with the caller.** If the send returns not-success, the caller still owns the buffer and must return it (or reuse/retry it).
3. **A callback buffer is borrowed, valid only for the call.** A buffer passed to a callback is owned by the caller and is only valid for the duration of that call. To use it beyond the callback (e.g. to forward it on a channel or hand it to another goroutine), the callback must take a shared copy with `MessagePoolShareReadOnly` and pass that copy on; ownership of the copy then follows the send rules above.

### Which entry points borrow, take, or take on success

Adjacent entry points a layer apart differ, and nothing in their names says
which. Three test cells and one adopted helper leaked or over-returned before
this was written down, each by calling one of these as if it were another.
Every new entry point goes under one of these headings, and its doc comment
says which in those words. `TestEveryPoolBufferEntryPointDeclaresItsOwnership`
(`pool_ownership_heading_test.go`) reads this list against the package source,
so an entry point added here without the word in its own doc comment, or
renamed out from under the list, fails rather than waiting to be noticed.

**Borrows** — valid for the call, a share kept where the callee needs one, and
the caller still owns the original afterwards. A caller that built the buffer
must return it after the call.

- `RemoteUserNatProvider.Receive`, `receiveTransfer`, `receiveTransferWithRecovery`
- `RemoteUserNatProvider.ReceiveBatch`, `receiveTransferBatch`
- `TcpSequence.retainReturnChunk`
- every `ReceiveFunction` / `ReceivePacketFunction` callback
- `LocalUserNat.DeliverReply`, taken or not, and every `EgressDeliverer`'s `WritePacket`

**Takes** — ownership moves at the call and the buffer is returned by the
callee. The caller must not return it and must not use it afterwards.

- `TcpSequence.receivePacket`, `TcpSequence.receiveBatch`
- `ipPacketGroupBatch.offer`
- `ipFragmentGate.processMapped`
- `RemoteUserNatMultiClient.SendNativePacketBatch`, `SendNativePacketBatchWithResults`
- `UpgradeMux.SendNativePacketBatch`
- `egressDeliverFlow.forward`

**Takes on success** — a true return transfers ownership; a false return
leaves it with the caller, who must return it.

- `LocalUserNat.SendPacket`, `SendPacketWithTimeout`, `SendPackets`
- `Client.SendWithTimeout`, `SendWithTimeoutDetailed`
- `Client.sendWithTimeoutAdmissionDetailed` (internal admission diagnostics)
- `RemoteUserNatMultiClient.sendPreparedPacketGroup`, `sendParsedPacketGroupAttempt`
- `RemoteUserNatMultiClient.sendNativePacketGroup`
- `egressDelivererBox.offer`, `localUserNatDeliver.offer`

A batch entry's true return reads as a transfer and means delivered; the
per-buffer ownership is the heading it sits under, not what the boolean
suggests.

Fixtures should call a borrowing entry through one helper that returns the
buffer after the call, so the correct pattern is the easy one, and should run
the pool boundary reconciliation in cleanup, which catches the leak direction
as well as the over-return direction.
