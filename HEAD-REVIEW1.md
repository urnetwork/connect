# Connect code review, December 23, 2026

**Resolve the held DNS and tunnel NAT ownership issues before release.** The first can send DNS over the device's ordinary connection during a hold. The second can leave a live return mapping after its last owner has gone. The remaining findings cover API retries, flow lifetime, provider pacing, update recovery and resource ownership.

The review compares `2949a03f` to `23f9e470`. All line references point to the latter revision. P1 indicates a release concern, P2 a correctness or reliability defect, and P3 a narrower resource or maintenance issue. The testing notes distinguish observations from code inspection.

## P1 · Routing and ownership

### 1. Held TCP DNS can leave through the local NAT

[split_bypass.go, lines 472–500](split_bypass.go#L472) · [CODESTYLE.md, line 208](CODESTYLE.md#L208) · `ba60624f`

`ClassifyHeld` handles UDP/53 before looking at the destination. TCP/53 falls through to `routesLocally`. When the resolver's address matches a local route, the SDK receives `SplitBypassHeldLocal` and sends the stream through the device's local NAT. The stream can carry questions for names that should stay held. The function's own contract explicitly keeps TCP/53 held.

**Observed.** A synthetic TCP/53 SYN to the existing test fixture's bypassed subnet returned `SplitBypassHeldLocal`. TCP/443 to the same address also returned `SplitBypassHeldLocal`, as intended. [The current held-state test](split_bypass_test.go#L427) fixes the TCP destination port at 443.

**Change and regression test.** Decide both DNS transports before destination matching. Keep TCP/53 held and continue to check UDP questions by name. Exercise IPv4 and IPv6 against both an explicit bypass and a learned address, with a normal HTTPS connection and a bypassed UDP question as controls.

### 2. A send can recreate a tunnel NAT flow after the final unmap

[tunnel_nat.go, lines 400–412](tunnel_nat.go#L400), [584–599](tunnel_nat.go#L584), [629–645](tunnel_nat.go#L629) · [tunnel_nat_ports.go, lines 787–831](tunnel_nat_ports.go#L787) · `870c4c18`

The send reads the held-address snapshot, then separately enters the port table. Between those steps the last unmap can forget all flows and finish. The pending send can then create a flow for the retired address. The return path trusts the table, so the old flow can still deliver replies, including after a new tun receives the same address. There is also a gap between `forget` and publication of the new snapshot. The same ordering applies to a completed fragment group.

**Observed.** A deterministic test split the production steps at the boundary between `heldFamily` and `ports.egress` and ran the final unmap there. `Holds` was false, yet `Return` still delivered a reply to the old local address. This exercised the individual operations in the failing order. [The concurrency test](tunnel_nat_ports_internal_test.go#L660) churns other local addresses.

**Change and regression test.** Bind the admission to a mapping generation and check it under the lock that publishes a flow. Serialize retirement with that check. An address-only recheck misses a rapid unmap and remap. Put a barrier in the public egress path, retire and optionally remap the same address, then resume the send. Assert that no old flow or return survives and that a newly admitted flow still works. Cover whole packets and reassembled datagrams.

## P2 · Correctness and reliability

### 3. A successful request can erase a later 429 delay

[net_http_rate_limit.go, lines 338–385](net_http_rate_limit.go#L338) · `83ccbf3e`

A delayed 429 from an older group of requests can extend `notBefore` without changing `generation`. A request already admitted against that generation can subsequently succeed and delete the limit when no one is queued. The next caller then sends immediately during the new `Retry-After` interval. This affects every worker sharing the credential and route.

**Observed.** With the existing fake clock, two calls started together. One received a one-second refusal. A third call began after that delay. The other initial call then received a 60-second refusal, followed by the third call's success. The next call was admitted immediately.

**Change and regression test.** Track the latest refusal separately from the backoff count. A success can clear a delay only if admitted after that refusal. Preserve the rule that simultaneous refusals count once toward exponential backoff. Add the ordering above with a second route as an isolation control.

### 4. The idempotency loop invokes its transport after a late retry timer

[api_idempotency.go, lines 444–457](api_idempotency.go#L444), [492–511](api_idempotency.go#L492) · [CODESTYLE.md, lines 284–288](CODESTYLE.md#L284) · `ba9c0860`

`begin` checks the deadline once. The loop checks whether the proposed wait fits, then trusts the timer to wake on time. If it wakes late, the next iteration hands an already-expired context to the transport. A custom or local transport can still run and return success under an expired key. A transport that honors the context may reject it before any network write.

**Observed.** With the repository's fake operation clock and recording transport, the first attempt returned an unknown outcome and the timer advanced past the one-minute deadline. The transport ran twice and the operation returned success. The test measured transport invocations only.

**Change and regression test.** Recheck the caller and operation deadlines after waking and before invoking each retry. Retire an expired operation with `ErrIdempotentOperationFailed`. Force the overshoot in the clock seam and assert one invocation, a failed result and no later reuse of that key. Keep the case where an already-running request returns a definitive answer.

### 5. Local POST construction failures are retried as ambiguous writes

[net_http.go, lines 5506–5555](net_http.go#L5506) · [api_idempotency.go, lines 184–200](api_idempotency.go#L184) · [CODESTYLE.md, line 286](CODESTYLE.md#L286) · `e207c4d2`, `1e3ff5f2`

The strategy returns a plain error when parsing the URL or building the request fails. The operation cannot identify that no data was sent. It sets `sent`, retries unchanged input and ultimately warns that the operation may have taken effect. This is especially misleading for account operations.

**Observed.** A malformed synthetic URL passed through the real raw POST entry point caused nine local parsing attempts on the default fake-clock budget and returned `ErrIdempotentOperationFailed`. No request could be constructed.

**Change and regression test.** Mark definitive local failures before transport handoff with `RequestNotSentError`. Audit the admission and hello-construction paths at the same boundary. Test the composed strategy and operation, preserving the original error and one attempt. Also confirm that a known-unsent retry after an earlier ambiguous write leaves the earlier outcome unknown.

### 6. Fragmented UDP replies do not keep NAT flows alive

[tunnel_nat.go, lines 738–764](tunnel_nat.go#L738) · [tunnel_nat_ports.go, lines 1274–1289](tunnel_nat_ports.go#L1274), [1368–1399](tunnel_nat_ports.go#L1368) · `870c4c18`

An ordinary reply goes through `restorePort`, which updates `activeTime` and `replied`. A reassembled reply delivered in fragments only calls `pathLocal`, a read-only lookup. A downstream UDP flow that receives only fragmented datagrams looks unanswered to eviction and expires five minutes after the last outgoing packet even while receiving data.

**Observed.** In Go's virtual clock, the first two-fragment reply at minute three was delivered. The next at minute six was refused after three minutes of actual inactivity. The existing fragment tests check the transformed bytes within one instant.

**Change and regression test.** Record one return observation for a successfully matched complete datagram. Keep informational path lookups side-effect free. Test repeated fragmented replies inside the idle limit, then silence beyond the limit. Include singular and batched delivery, and compare eviction rank with an equivalent whole reply.

### 7. TCP native DNS bypasses lookup admission and shutdown

[ip_mux_upgrade.go, lines 1272–1282](ip_mux_upgrade.go#L1272) · [split_bypass.go, lines 178–196](split_bypass.go#L178), [350–375](split_bypass.go#L350) · `ba60624f`

TCP calls `ResolveNatively` directly with the mux context. Only `AnswerNatively` takes a slot, checks the bypass context and joins `lookupWg`. TCP therefore exceeds the device's configured maximum and can continue through `SplitBypass.CloseAndWait` if the mux is still live. Separately, the UDP admission checks cancellation before `Add(1)`, so the wait can finish between the check and registration.

**Observed.** With all 32 default slots occupied, `resolveDnsTcpQuery` started a 33rd lookup. The teardown ordering follows from inspection.

**Change and regression test.** Give both paths a single admission and completion mechanism. Close admission atomically with respect to registering workers, propagate cancellation from both owners and join admitted lookups. Hold the only slot with a fake UDP resolver, submit a TCP query, then repeat with TCP admitted first. Close each owner at a barrier and check that no lookup or delivery outlives the relevant close.

### 8. Native UDP answers can exceed the promised 512-byte limit

[split_bypass.go, lines 76–81](split_bypass.go#L76), [322–338](split_bypass.go#L322) · [ip_mux_upgrade.go, lines 3777–3799](ip_mux_upgrade.go#L3777) · `ba60624f`

The fixed 16-address limit ignores the encoded question length. A compressed AAAA result still costs 28 bytes per address. In the held state TCP fallback is intentionally unavailable, so a client that discards an oversized non-EDNS response can repeatedly fail to resolve a bypassed name.

**Observed.** The default builder returned a 526-byte DNS payload for a 60-byte name and 16 AAAA records.

**Change and regression test.** Bound the UDP answer by its encoded size as well as the configured record count. Learn only addresses that fit. Test names immediately on either side of the size boundary with both address families and verify the response and reverse index agree.

### 9. Canceling a provider reservation lets later sends overtake queued work

[provider_share_limiter.go, lines 122–155](provider_share_limiter.go#L122) · [ip.go, lines 10180–10204](ip.go#L10180) · `2b193aa7`

Cancellation subtracts the reservation from the shared arrival time. Older queued waiters keep their original timers while new ones receive the refund immediately. Since provider returns have independent flow contexts, closing one flow can leave an unrelated return waiting behind work that was withdrawn.

**Observed.** At 1,000,000 bytes/s with the burst spent, the test queued 50,000 bytes, then 10,000. After canceling the first wait it queued another 10,000. The later wait completed at 20 ms. The earlier one completed at 60 ms. [The existing cancellation test](provider_share_limiter_test.go#L152) admits the next waiter only after the cancellation.

**Change and regression test.** Apply a refund to existing reservations in order and wake affected waiters to recompute their deadlines, or use a FIFO with a single head timer. Use `testing/synctest` to force the sequence above and verify the two surviving waits finish in order at 10 ms and 20 ms. Check that changing the rate still wakes everyone.

### 10. One macOS installer can delete another installer's rollback copy

[Provider_Install_macOS.sh, lines 560–563](scripts/Provider_Install_macOS.sh#L560), [1108–1121](scripts/Provider_Install_macOS.sh#L1108), [1499–1527](scripts/Provider_Install_macOS.sh#L1499) · `2bfaf76a`

The backup always uses `urnetwork.kept`. Installation releases the lock before final cleanup and, in the interactive path, before sign-in and a possible first start. While the first process is still alive a second update can take the lock and replace the backup. The first process's exit trap can delete the second process's only rollback copy. Reacquiring the lock in `roll_back` also gives no assurance that the binary being restored still belongs to that installation.

**Observed.** In a temporary directory, the actual lock, backup and cleanup shell functions were called in this order. The second backup matched the expected file before the first cleanup and was absent afterwards. No service was started.

**Change and regression test.** Keep rollback and cleanup within the ownership of the install transaction. If the lock must be dropped around interaction, use a unique backup per invocation and revalidate the installed generation before rollback. Add a two-installer test with a barrier after the first unlock and a second startup failure.

## P3 · Narrower defects and guide compliance

### 11. A missing macOS publish date aborts an otherwise valid update

[Provider_Install_macOS.sh, lines 1114–1122](scripts/Provider_Install_macOS.sh#L1114), [1446](scripts/Provider_Install_macOS.sh#L1446) · `2bfaf76a`

The last command in `keep_previous_bin` assigns the result of reading `.date`. Its exit status becomes the function's status. With a provider binary and `.version` but no `.date`, the isolated shell test returned 1 even though the backup compared equal. Adding the date file changed the return to 0. The caller reports that it could not copy the binary and exits.

Treat the previous date as optional, return success explicitly after the backup and preserve missing metadata on rollback. Test a previous installation with and without each metadata file, plus a genuine copy failure.

### 12. A smaller route set keeps retired channels reachable

[transfer_route_manager.go, lines 2020–2037](transfer_route_manager.go#L2020), [3675–3677](transfer_route_manager.go#L3675) · `83fe513f`

**By inspection.** The new reusable `readRoutes` slice returns early for zero or one active route. With two or more it overwrites only the active prefix. After a reduction in route count, the backing array retains the old channel references until enough routes return or the selector dies. That retains their channel storage even when the queues were drained. Retention is bounded by the selector's peak route count.

Clear the unused tail when the count shrinks, including the zero- and one-route cases. Test a transition from several buffered routes to two, one and zero. Inspect the unused slots directly and keep the steady-state allocation check.

### 13. New policy timeouts and recovery limits live outside their owners' settings

[tunnel_nat_ports.go, lines 131–146](tunnel_nat_ports.go#L131) · [transfer_route_manager.go, lines 4020–4043](transfer_route_manager.go#L4020) · [CODESTYLE.md, lines 325–332](CODESTYLE.md#L325)

**By inspection.** The NAT's TCP and UDP idle periods, DNS expiry and sweep interval are package constants. The per-route recovery policy hard-codes 32 attempts and a one-second window. These values control eviction, recovery and per-platform resource use. The guide requires these choices to be discoverable and adjustable by owner.

Move the policy values to the respective settings and default constructors. Document nonpositive values and keep wire-format constants unchanged. Verify that two owners with different settings expire or recover independently. Run the cellular suite when changing client timing.

## Scope and verification

- The review starts at midnight on November 25 in America/Chicago and ends at the checked-out tip on December 23, 2026. The first-parent base was `2949a03f102dbe0408ff2caaac6b394846defcff` and the tip was `23f9e47075ac97c87c5f70fddaf55e37eae0c172`. The initial working tree was clean and `main` matched `origin/main`.
- The range contains 1,559 commits, including merge ancestry and 976 non-merge commits. It changes 1,428 files with 276,080 additions and 19,141 deletions. Of those files 941 are Go tests, 416 are other Go files, 33 are Markdown and 38 are other formats. At the initial snapshot another 355 commits dated in the interval were reachable only through other refs and were excluded from this review of integrated changes.
- During the review `origin/main` advanced by two commits to `6c67c216`. I inspected the additional `transfer.go` diff separately. It reports the contract frame type for contract-only packs in both [send](transfer.go#L9082) and [receive](transfer.go#L18969) queue statistics. The change added no regression test for that case. The counts, test results and findings above remain pinned to the checked-out tip.
- The review covered the change inventory and history, then traced selected production paths and tests through split routing, DNS, NAT, provider return handling, API admission, retries and memory, route selection, transport, stream lifecycle, blocker updates, installer recovery and the API specification. This was a risk-based review. Generated data, cryptographic implementations, every test body and each intermediate merge were not exhaustively audited.
- `git diff --check 2949a03f 23f9e470` passed. The initial Go build hit a sibling checkout mismatch at [transport.go, line 4621](transport.go#L4621). Local `../quic-go` at `2f70da8f` lacked `DatagramReceiveDropped`. All root-module packages compiled with Go 1.27.5 on Darwin/arm64 using a temporary module file pointing to an archive of that dependency's tracked `origin/main` at `a8ce1b67`. The repository module file and sibling checkout were unchanged.
- Under that override, 26 selected existing tests passed alongside eight temporary Go overlay tests that reproduced findings 1–8. The standalone limiter check used the unchanged implementation, its seven passing unit tests and the repository's `ByteCount` alias. Its extra virtual-clock test reproduced finding 9. The two installer checks used extracted shell functions and temporary files. The temporary tests were investigative and are not part of this change.
- Additional checks passed for selected Fixed IP, receive-memory and H3 datagram tests, the nested `sctp` and `yamux` suites and 35 API specification tests. The route check found two mismatches with the older local server checkout. It passed against tracked server `00f148019` and SN `2111e375` with 319 registered operations and four planned operations.
- I did not run the full root-module suite with or without the race detector, the complete cellular suite, live network tests or real platform installations. A fix should add the corresponding deterministic regression at the production boundary as required by [CODESTYLE.md, lines 398–403](CODESTYLE.md#L398).
