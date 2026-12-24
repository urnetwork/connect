# Post-quantum peer identity in the seal (H6, step 2)

Date: 2026-12-09. Status: built on a branch, not merged.

## 1. The gap

The seal is TLS 1.3 inside our protocol. Under `EncryptionModeRequired` (the
apps' post-quantum setting) its key exchange is hybrid (X25519MLKEM768 only),
so recorded traffic stays closed to a quantum attacker.

The peer's identity is another matter. After the handshake each side signs the
TLS exporter with its Ed25519 client key (`EncryptedControlIdentityProof`), and
the other side checks it against the key the contract or `/key/<client_id>`
names. The ephemeral P-256 certificate and the Ed25519 signature over it only
fill the TLS slot. An attacker who can forge Ed25519 can therefore answer for a
peer: it completes TLS with each side and signs each side's exporter itself.
The hybrid key exchange does not stop that; it only stops reading recorded
traffic.

## 2. What step 1 left in place

- Each client has an ML-DSA-87 identity key derived from its Ed25519 seed
  (`protocol/client_post_quantum_key.go`).
- Both keys sign a binding statement naming the client id and both public keys.
- The platform checks both signatures. It keeps only the key's hash, beside the
  Ed25519 key it came with. `GET /key/<client_id>` serves it as
  `post_quantum_key {kind, hash}`, and only while that Ed25519 key is current.
- A publication without the key removes the listing. So a client that goes back
  to an older release is never listed with a key it cannot prove.

No client published the key yet, so nothing was checked.

## 3. Design

### 3.1 Publication

`ClientKeyManager` adds the binding (`ClientKey.post_quantum_key`) to both of
its publication paths, the in-band control and the processed registration.
That is about 7.3 KB once per start or key rotation. The binding is made on
first use and kept per key generation. The expanded ML-DSA private key (96 KiB)
is not kept: each identity proof derives it from the Ed25519 seed (about as
long as the signature), proofs that overlap share one derivation, and the last
of them drops it.

A client publishes only when its session layer is on (`Mode` is not Off). It
also publishes only when its settings do not skip it
(`ClientSettings.SkipPostQuantumKeyPublication`). Window clients skip it. They
are consumers: their providers seal as Opportunistic and check them with
Ed25519 only, so no peer would read the key. Skipping keeps the 7.3 KB and the
ML-DSA signing off the registration that every post-quantum window client waits
for.

Every provider runs its client through connect, so the publish step reaches
all of them with this release:
- the apps' and the provider program's provider client (sdk), which runs
  Opportunistic;
- the validator's and the capability probe's clients.

No client published a key before this release, so the listed pool grows only
as providers update.

### 3.2 The request

A Required session sets `EncryptedControl.post_quantum_identity_requested` on
every control it sends: handshake bytes, identity proofs and wrap nacks.

The flag rides the handshake controls for an ordering reason. The peer sees the
request before it completes TLS, so its first identity proof already carries
the post-quantum part:
- When the requester is the TLS client, its ClientHello carries the flag.
- When the requester is the TLS server, its server flight carries it, and the
  TLS client completes only after reading that flight.

The flag sits outside TLS and is not authenticated:
- Stripping it costs a failed epoch, which an on-path attacker can cause anyway.
- Adding it costs only bandwidth.

A session records the request for its lifetime.

### 3.3 The proof

When the peer asked, the identity-proof control carries
`post_quantum_identity_proof {kind, public_key, signature}`. It sits beside the
Ed25519 payload, which is unchanged. Older peers ignore the new fields.

The ML-DSA-87 signature covers this statement. Every part has a fixed width, so
the statement has exactly one spelling:

```
"urnetwork-sequence-post-quantum-identity-proof-v1" 0x00
kind (1) | signer role (1) | signer client id (16) | verifier client id (16)
| epoch id (16, zero for an unnamed epoch) | TLS exporter (32)
```

The ML-DSA context string is the same tag.
- The exporter is the one the Ed25519 proof signs. It is fresh for each TLS
  handshake, so a proof cannot move to another session or epoch. With a hybrid
  key exchange, an attacker in the middle cannot give both legs the same
  exporter.
- The epoch id and both client ids bind the proof further, at no cost.
- Signing is hedged. The proof is made once per epoch and reused by that
  epoch's resends.

### 3.4 Verification and the downgrade rule

Only `EncryptionModeRequired` sessions check post-quantum identity. Off and
Opportunistic sessions behave as before (§3.11).

A Required session seals an epoch only when all of these are true:
- the Ed25519 proof verifies, as today;
- it has the platform's listing for the very Ed25519 key it committed;
- the table below allows it.

| Listing for the peer's Ed25519 key | Post-quantum proof | Not strict | Strict |
|---|---|---|---|
| a hash | valid: kind matches, hash matches, signature verifies | seal, hybrid | seal, hybrid |
| a hash | missing or invalid | fail closed | fail closed |
| none | any | seal, classical | fail closed |
| not known yet, or for another Ed25519 key | any | wait | wait |

- Failing closed works like a bad Ed25519 proof. The epoch fails terminally,
  `EncryptionEventIdentityFailed` fires, and the cipher stays withheld, so
  Required traffic stays blocked. The next epoch may try again.
- A failure for a missing proof also drops the cached listing. The next epoch
  then reads a fresh one; this covers a peer that went back to an older release.
- Waiting means the proof stays buffered while the listing is fetched, with
  backoff. The establishment timeout (`TlsTimeout`) bounds the wait. A fetch
  error is never read as "none", so it can never make an epoch seal
  classically.

The signed key history makes a different choice: there, a fetch error falls
back to the contract key. Here no answer means no seal, because sealing on
Ed25519 alone is exactly the downgrade this closes.

A Required session with no listing fetcher configured reads every peer as
"none". This covers tests and embedders that do not use the operator settings.

### 3.5 Getting the listing, and caching

`EncryptionSettings.NewPeerClientKeyListingFetcher` reads `/key/<peer_id>`,
which returns both the Ed25519 key and the post-quantum hash.
`NewOperatorClientSettings` and the sdk install it beside the existing
fetchers. A Required session starts the fetch when an epoch starts, so it runs
in parallel with TLS and is usually back before the identity proof arrives.

Two caches keep this cheap:
- The manager keeps answers in a bounded cache: by default 256 peers for 10
  minutes. A window client's two to four sessions with its provider then share
  one fetch.
- The session keeps the verified key across epochs. A rekey then skips the
  hash comparison and the parse, and checks only the new signature.

Signatures are never cached. Each epoch signs its own exporter.

### 3.6 Strict mode: starts by itself at 80%

The end state for post-quantum clients is strict: every peer must prove a
post-quantum identity.

Before strict, the no-downgrade rule of §3.4 is always on. A post-quantum
client checks every listed peer and refuses a listed peer whose proof fails.
It seals classically only with a peer the platform lists without a key.

**When strict starts.** The owner decided (D8, 2026-12-09) that strict starts by
itself once 80% of the seal-proven providers list a post-quantum key. It is
default-on code with no configuration knob. The platform measures and decides:
- **Seal-proven providers.** These are the connected public providers whose
  newest post-quantum probe outcome is positive.
- **The count.** The provider dashboard counts them, and the listed ones among
  them, every refresh, once for the fleet every 5 minutes.
- **The metrics.** It publishes the counts
  (`urnetwork_stats_post_quantum_identity_providers{state}`) and the share
  (`urnetwork_stats_post_quantum_identity_share`), so it can be
  watched as it climbs.
- **The latch.** The first refresh at or above 80% sets a latch, which also
  shows as `urnetwork_stats_post_quantum_identity_strict`. It has no
  expiry. From then on strict holds, even if a provider release later stops
  publishing its key.

**How it reaches clients.** After the latch, the platform answers every
post-quantum discovery request (`require_modern_provider`) with listed
providers only, and says so: `FindProviders2Result.post_quantum_identity_strict`.
- The window generator keeps the latest such word.
- Every Required window client it makes afterwards runs
  `EncryptionSettings.RequirePostQuantumIdentity`, and refuses every peer
  without a post-quantum identity, named and restored destinations included.
- A later answer without the word turns it off again for new window clients.

**Forcing it.** `ApiMultiClientGeneratorSettings.RequirePostQuantumIdentity`
forces strict from the client. Its code default is off. When it is on, every
Required window client runs strict, and post-quantum discovery sends
`FindProviders2Args.RequirePostQuantumIdentity`, which the platform filters
whatever the latch says. Tests use it; a release could too. On one client's
own settings, `EncryptionSettings.RequirePostQuantumIdentity` makes that client
strict and changes no discovery.

The generator reads this switch from its own settings, never from the window
clients' settings factory. Its post-quantum switch can be called under a lock
that factory takes: the sdk's device does so, and it deadlocked every
post-quantum connect before the fix.

**The edges.** Tests pin the decision at both edges of the threshold: 79 of 100
and 7,999 of 10,000 start nothing; 80 of 100 and 8,000 of 10,000 start strict.

**Undo.** Deleting the platform's latch, `post_quantum_identity_strict_since`,
ends strict for new window clients within a minute. Window clients that are
already strict stay strict until they are replaced.

### 3.7 Rekey epochs

Every epoch is a new TLS handshake, so it gets a new exporter and a new proof
in both directions. Each epoch is verified exactly like the first.

While a rekey runs, the established epoch keeps serving. A rekey that fails
leaves it serving. This is the existing rekey continuity; its cipher was
authenticated when it sealed.

### 3.8 Version tags and compatibility

- The statement tag carries `-v1`. A new statement gets a new tag.
- A new key kind gets a new `ClientPostQuantumKeyKind`.
- A listing whose kind this build cannot verify fails closed, like any listed
  key without a valid proof. A new kind must therefore be listed next to
  ML-DSA-87 until the old clients are gone.
- Old peers never request a proof and never send one. They also never publish
  a key, so no listing marks them.

### 3.9 Size, fragmentation and latency

The TLS handshake is unchanged. The X25519MLKEM768 shares already in it add
about 1.2 KB each way.

The identity-proof control grows from about 100 B to about 7.3 KB: a
2,592-byte key, a 4,627-byte signature and framing. This happens only toward
peers that asked. Each epoch sends it at most 5 times: once, then resends at 2,
6, 14 and 30 s in the 60 s window.

How the 7.3 KB fits each transport:

| Transport | Limit | 7.3 KB proof |
|---|---|---|
| H1 / WebSocket | 16 KB per message (`MinimumMessageLenLimit`) | one message |
| H3 | DATAGRAM up to about 1.3 KB | takes the reliable stream lane, as the TLS server flight already does |
| P2P | 64 KB | fits |
| DNS carrier | | about 6 QUIC packets |

ML-DSA-87 on an M1 Max, under load:

| Operation | Time |
|---|---|
| deriving the key from a seed | 0.55 ms |
| signing | 0.49 ms |
| verifying, including the parse | 0.19 ms |
| Ed25519 verify, for comparison | 0.045 ms |

Expect phones to be two to four times slower.

The added latency per seal is one signature, one verification and the 7.3 KB
on the wire, so a few milliseconds. The listing fetch overlaps TLS. It adds
time only when `/key` is slower than the handshake, or misses the cache.

### 3.10 Metrics

The session layer reports identity modes in three places:
- `PeerEncryptionState.IdentityMode`: `hybrid`, `classical`, or empty when not
  sealed.
- `EncryptionSessionManager.PeerIdentityModeStats()`: counts of sealed epochs
  by mode, and of epochs failed for post-quantum identity.
- The always-on seal log line names the mode.

The platform counts publications and lookups by post-quantum kind
(`urnetwork_client_key_post_quantum_*`, since step 1). It also publishes the
listed share of seal-proven providers that starts strict (§3.6).

Later, the capability probe could request and record the post-quantum proof.
It would then measure "proofs that check out", not only "keys listed".

### 3.11 Clients with post-quantum off

Off and Opportunistic sessions never request a proof and never check one. Their
sealing is unchanged. Two things are new for them:
- They answer a Required peer's request with their own proof.
- If they serve sessions (providers), they publish their key.

### 3.12 What the server and contracts change

- **Server.**
  - Discovery: a strict answer keeps only providers with a `ckeypq_` record,
    and says so (§3.6). The filter runs on the final answer, so a strict
    answer can hold fewer providers than asked for. A failed read of the
    records fails the request rather than answer unlisted providers.
  - The dashboard: the listed share, its metrics and the latch.
  - Publication, listing and `/key` exist since step 1.
- **Contracts:** nothing.
  - The hash comes from `/key`, which the session reads in parallel with TLS.
  - The hardening plan sketches the contract carrying the destination's hash
    instead. That would save the round trip, but it needs a field in
    `StoredContract` and a read of `ckeypq_` on every contract the platform
    makes.
  - The session takes its listing from one place, so a contract-carried hash
    can be added later as a second source without changing the rule.
- **Signed key history:** it does not cover the post-quantum hash yet. Adding
  it means a new registration schema and a post-quantum signature for the
  operator. That belongs with the operator-signed history row of the hardening
  plan.

### 3.13 Rollout and undo

1. **Providers.** Publication ships with the next app and provider releases,
   with no change in behaviour for anyone. The share climbs as providers
   update.
2. **Post-quantum clients.** They check every listed provider from their own
   update on. A listed provider whose proof fails is refused at once.
3. **Strict.** It starts by itself at 80% (§3.6).

There are two ways back, and neither needs a release:
- **The listing.** The platform stops serving `post_quantum_key` at `/key`, by
  a server change or by removing the `ckeypq_` records. Clients then read
  every peer as listing no key: they seal classically, and they stop refusing.
- **The latch.** Deleting it ends strict, as in §3.6.

### 3.14 What this does not do

- **The trust root is the platform's listing**, the same root that hands out
  Ed25519 keys today. A platform that is itself the attacker can list a key of
  its own. So can anyone who forges the API's web certificate.
- **Providers check consumers with Ed25519 only**, because they run
  Opportunistic. A consumer's traffic stays protected by its own check of the
  provider: replies ride the session the consumer opened. A provider still
  falls back to plaintext toward a peer whose session never seals. That is
  older Opportunistic behaviour, and it is not covered here.
- **A post-quantum proof on a classical key exchange adds nothing.** Required
  already allows only hybrid groups.
