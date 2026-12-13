# Post-quantum authentication of the platform's servers (G2), key history (G6) and extender directory (G8)

Date: 2026-12-09. Status: wave 1, log mode. The certificate format, the proof,
the front's signer and the client's check are built; the client counts what it
finds and refuses nothing.

2026-12-10: the same roots now also certify the key-history signer (G6, §11)
and the extender directory signer (G8, §12), in log mode the same way.

2026-12-10: the owner's key ceremony made the root and its spare, and the apps
pin both (`platform_auth_roots.go`): the root's key id is
`313c24b959a8c20ba9fd2f5dcaaa2958d747c79e034fb02cc1e8decc86f61ea7`, the
spare's `6f9206e7c5fdd9b5d79f7cf418288c163e3173f507680c22e54665022f831ef3`.

## 1. The gap

A client with "post quantum" on (a PQ-on client) uses a hybrid ML-KEM key
exchange on every connection to the platform (H5), so recorded traffic stays
closed. But it authenticates the platform's servers only through WebPKI, and
every certificate there is classical (ECDSA or RSA). No post-quantum WebPKI
exists. Whoever can forge one of those certificates can stand between a PQ-on
client and the platform, and the hybrid key exchange does not stop that: it
protects a connection, not who is at its other end.

G2 adds a second, post-quantum check beside WebPKI. The apps pin our own
ML-DSA-87 root keys. The root certifies short-lived ML-DSA-87 server keys, and
on each connection the server signs that connection's TLS exporter with its
server key. A client that checks the chain and the signature knows the
connection ends at a holder of a server key our root certified, whatever
happened to WebPKI.

WebPKI is still checked as today. The ML-DSA-87 check is added, not
substituted, so the result is a hybrid: an attacker must break both.

Clients with "post quantum" off are left alone: they never ask for a proof,
and the servers never send one unasked.

## 2. Keys

| Key | Kind | Where | Lifetime |
|---|---|---|---|
| Root | ML-DSA-87 | vault, online, read only by the issuer (section 7) | until rotated |
| Spare root | ML-DSA-87 | vault, locked with a passphrase only the owner holds (like the release spares) | until used |
| Server key | ML-DSA-87 | one per front host, made by the issuer every day | 72 hours |
| Key-history signer | ML-DSA-87 | one, made by the issuer every day beside the server keys (§11) | 72 hours |
| Extender directory signer | ML-DSA-87 | one, made by the issuer every day beside the server keys (§12) | 72 hours |

The apps pin the root and the spare (`DefaultPlatformAuthRoots`). Moving to the
spare needs no app release: the issuer signs with it, and every app already
trusts it. A new spare is then pinned in a later release.

The same root also certifies the other online signing keys that PQ-on clients
will check (owner decision D5): the key-history signer (G6) and the extender
directory signer (G8). Each gets a certificate of its own purpose, so a server
key can never stand for one of them, or the reverse.

## 3. The certificate

A certificate is a fixed-width byte string that starts with a version tag, so
it has exactly one spelling, followed by the root's signature:

| Field | Bytes | Meaning |
|---|---|---|
| tag | 33 + 1 | `urnetwork-platform-certificate-v1`, then a zero byte |
| issuer key id | 32 | the root that signs it (key id below) |
| serial | 16 | random |
| purpose | 1 | 1 server, 2 key-history signer, 3 extender directory signer |
| not before | 8 | Unix seconds, big-endian |
| not after | 8 | Unix seconds, big-endian |
| names | 1 + each (1 + n) | the services the key serves: a count, then each name with its length; sorted, unique, 1-32 bytes of `a-z`, `0-9` and `-` |
| key kind | 1 | 1 ML-DSA-87 |
| public key | 2592 | the certified key |
| signature | 4627 | ML-DSA-87 by the root over everything above, with the tag as its context |

A key id is SHA-256 over `urnetwork-platform-key-id-v1`, a zero byte, the key
kind and the public key. A certificate hash is SHA-256 over
`urnetwork-platform-certificate-hash-v1`, a zero byte and the whole
certificate. A certificate is 7,332 bytes with the names `api` and `connect`.

A server certificate names the services `api` and `connect`. A signer's
certificate names its purpose (`key-history`, `extender-directory`). Every
certificate, whatever its purpose, lives at most 7 days by rule: a client
refuses one that claims longer, so a certificate issued by mistake cannot
outlive the week.

## 4. The proof

The TLS exporter of the connection, label `urnetwork-platform-auth-v1`, no
context, 32 bytes, is fresh for every TLS handshake. A relayed or intercepted
connection has another one.

The server key signs this statement, with the tag as the ML-DSA context:

| Field | Bytes |
|---|---|
| tag | `urnetwork-platform-auth-proof-v1`, then a zero byte |
| certificate hash | 32 |
| service | 1 + n: the service the connection is for, `api` or `connect` |
| exporter | 32 |

The proof on the wire is a version byte (1), a flags byte (bit 0: the
certificate follows), the certificate hash, the certificate when it is sent
(2-byte length, then the bytes), and the signature (2-byte length, then 4,627
bytes).

A client that holds a server's current certificate says so in its request
(the first 16 bytes of each certificate hash it holds, at most four). The
server then sends only the hash and the signature.

## 5. Where the proof travels

The proof is asked for only by PQ-on clients, only on connections to the
platform's own names, and only where TLS ends in the front (connect's lb_alt
front: TCP 443, QUIC and DNS-carried QUIC). The api service sits behind the
front and never sees TLS; extenders relay the inner TLS to the front without
ending it. So only the front's processes hold server keys.

**Log mode (now).** The proof rides on an answer the client already waits for,
so a PQ-on client makes no extra request and waits no extra round trip:

| Connection | The client asks with | The proof comes in |
|---|---|---|
| api over h1 and h2 | the request header `X-UR-Platform-Auth` on its api requests | the response header `X-UR-Platform-Auth-Proof`, on the first response of each connection that asked |
| connect over WebSocket and H1+ | the same header on the upgrade request | the same header on the 101 |
| connect over h3 and DNS-carried QUIC | a unidirectional stream it opens beside its auth stream | a unidirectional stream the server opens |
| either, inside an extender | as above: the extender's inner TLS ends at the front | as above |

The client checks the proof against the exporter of the connection the answer
came on.

Our DNS-carried QUIC (the connect transport over UDP 53 and 4053) is the
QUIC case above. The DoH resolvers the apps ask for names are other
operators' (Cloudflare, Quad9, DNS.SB): no key of ours can prove them, and
what post quantum asks of them is G4's (a hybrid key exchange, D3).

**Refusal (later).** A PQ-on client then sends no credential before the check
passes. Over TCP it first asks `GET /platform-auth` on the new connection,
before the request or upgrade that carries the credential; an api connection
checked this way is held to HTTP/1.1, since an h2 connection cannot carry a
request before net/http's own. Over QUIC it waits for the server's stream
before it writes its auth frame. The front answers `GET /platform-auth` itself,
on every name it serves the api and connect for.

## 6. The client's check

For each proof:
1. Parse the proof, and the certificate it carries, or take the certificate
   from the client's cache by its hash.
2. The certificate's issuer must be a pinned root, its signature must verify,
   its purpose must be server, it must name the service the client dialed, it
   must be in date (with 10 minutes' allowance for the client's clock) and
   live at most 7 days. A verified certificate is cached by its hash.
3. The proof's signature over this connection's exporter must verify under the
   certified key.

Each connection ends in one outcome: `verified`, `unavailable` (no proof came:
an older front, a front behind nginx, a front without a current key, or one
too busy to sign), `malformed`, `unknown_certificate`, `unpinned_root`,
`certificate_signature`, `expired`, `not_yet_valid`, `purpose`,
`proof_signature` or `exporter_unavailable`.

**Log mode.** The outcome is counted (`PlatformAuthStats`, logged with the
feedback log upload like the key exchange's), and the counts since the last
report ride on the next proof request (`X-UR-Platform-Auth-Report`, or in the
QUIC request). The front counts them as
`urnetwork_connect_platform_auth_client_outcomes_total` by outcome,
release and platform. Nothing is refused.

**Refusal.** Built into the same code and on by default, but held by a
release: `PlatformAuthRefuseFromRelease`, compiled in. While it is empty, no
release refuses. Once the counts show 0 failures and 0 unavailable for two
weeks, and the owner says go, a release sets it to its own version. From that
release on, a PQ-on client treats every outcome but `verified` as a failed
dial: the connection is closed before the credential is sent, and the
transport goes on to its other routes. PQ-off clients never refuse. There is
no remote switch and no setting that turns it off.

## 7. The issuer

One issuing job holds the root (owner decision D4). Every day, in a 30-minute
window from 00:20 UTC, it makes a fresh ML-DSA-87 key for each front host,
certifies it for 72 hours (backdated an hour, for clocks a little behind),
and stores it for the fronts. The same run makes the day's key-history signer
and extender directory signer the same way (§11, §12), each recorded under its
purpose's name in place of a host. A front loads its host's newest key in date, so
the daily keys overlap by two days and a missed day is not an outage.

**Where it runs: its own unit, not the taskworker.** The job is one run of
`taskworker platform-auth-issue` (server platformauth), started by a daily
timer on one host, in the taskworker's image, with the root bind-mounted into
that run alone from a root-only path outside the vault tree the services
mount. A daily run issues only in its window and only once a day, so a timer
that fires twice issues once.
- Not a taskworker task: every taskworker block mounts the whole vault on
  every taskworker host, so the root would sit on all of them, readable by
  every service there.
- Not a warp service with the root as a scoped secret (warpctl
  `secret_files`): warpctl resolves those from the vault tree, which every
  other service on the host mounts too.
- The one-shot run reuses an image already on the host, so it needs no new
  image or build step.

The owner can also issue by hand (`platformauthctl issue --manual`), to
bootstrap or to replace a key; that issue is labeled manual.

**How the keys reach the fronts.** The issuer stores each key's certificate and
its private seed, the seed sealed with AES-256-GCM under a key derived from a
wrapping secret in the vault (`platform_auth.yml`) and the host's name, with
the certificate hash as associated data (`platform_auth_server_key`, one row a
key, never changed: the issue log). Each front process reads its host's newest
key in date every 10 minutes and at start, never on a connection's path, and
checks that the seed opens for its host and makes the certificate's key. So a
database copy alone yields no server key, and no front ever holds the root.

Only the connect processes hold server keys: they end the platform's TLS (the
front's TCP 443, its QUIC and DNS-carried QUIC, and connect's own QUIC
listeners). The api sits behind the front and never sees TLS, and extenders
relay the inner TLS without ending it. A connection whose TLS a front behind
nginx ended gets no proof; the client counts it unavailable.

The hosts are the edge inventory's (the hosts whose interfaces clients reach).

**The alert.** Every issue is a row of the issue log, with its host, its issuer
and its schedule. A taskworker task reads the log every 10 minutes and exports
what the rules read (grafana/alerting/platform-auth.yml in the warp repo):
- `PlatformAuthUnscheduledIssue` pages on any issue in the last 6 hours the
  daily schedule did not make: a manual issue, or one outside its window;
- `PlatformAuthKeyEnding` warns when a front host's newest key ends within a
  day: a missed issue;
- `PlatformAuthWatchStopped` warns when the watch has not run for an hour.

A front also exports when its key ends, and its proofs by transport and
result.

## 8. Cost per connection

Only connections of PQ-on clients pay, and each pays once.
- Server: one ML-DSA-87 signature per connection, made when the client first
  asks and kept with the connection. At most a quarter of a process's cores
  sign at once; past a 100 ms wait for one, the proof is skipped and the client
  counts `unavailable`. On an M1 Max under heavy load (a load average of about
  150) one signature took 2.6 ms and one verification 0.5 ms; both are a few
  times less on an idle core (`urnetwork_connect_platform_auth_sign_seconds`
  measures the fronts).
- Client: one ML-DSA-87 verification per connection, and one more per new
  certificate (verified certificates are cached by hash).
- Bytes: a proof with its certificate is 11,997 bytes, 16.0 KB in base64 in a
  header; after the first contact with a front's certificate of the day it is
  4,663 bytes, 6.2 KB in a header. On QUIC it travels unencoded.

## 9. Rollout and undo

1. The root and spare are made in vault, the wrapping secret is added, the
   apps pin the root and spare, and the issuer's timer runs (owner steps).
2. The fronts serve proofs (server release).
3. PQ-on apps check and count, log only (app release).
4. After two weeks with 0 failures and 0 unavailable, and the owner's go, a
   release sets `PlatformAuthRefuseFromRelease`.

Undo: a release that empties `PlatformAuthRefuseFromRelease` again. The fronts
keep serving proofs; a front with no key answers without one.

## 10. Tests

connect, deterministic, each failing before the change:
- a valid chain and proof pass;
- an expired server certificate fails;
- a proof over another connection's exporter fails;
- a certificate signed by an unpinned root fails;
- in log mode a failure is counted, not refused; with the release gate set, a
  PQ-on client refuses it and a PQ-off client never asks;
- a golden vector for the certificate and the proof bytes.

server: the front's proof verifies against the client's exporter on h1, h2
and h3; the issuer issues only for inventory hosts, and a wrapped key opens
only for its own host and certificate; the watch counts an unscheduled issue.

## 11. The key history (G6)

**The gap.** A PQ-on client checks each peer's identity key against the
peer's signed key registration history (`/key/<client_id>/history`,
transfer_key_history.go): generations hash-chained by SHA-256, each signed by
the operator's on-chain root signer with secp256k1. A broken secp256k1 would
let someone else sign a history.

**The signature.** The platform's key-history signer, certified by the pinned
roots for purpose 2, attests the history's head. Since every generation names
the SHA-256 of the one before it, one attestation of the head covers the whole
chain. The attestation is made for each answer that asks for it, so nothing is
stored and no generation changes: a PQ-off client, a validator and the
evidence store see the same bytes as before.

| Field | Bytes |
|---|---|
| tag | `urnetwork-key-history-attestation-v1`, then a zero byte |
| certificate hash | 32: the signer's certificate |
| domain digest | 32: the history's deployment domain |
| client id | 16 |
| generation | 8, big-endian: the head's |
| head hash | 32: SHA-256 over the head's canonical bytes, the content hash the chain links on |

The signature is ML-DSA-87 by the signer, with the tag as its context.

**On the wire.** A PQ-on client adds `post_quantum=v1` to the history read,
and `have=` with the hash prefixes of the signer certificates it holds. The
answer gains `post_quantum`: the certificate (left out when the client holds
it), its hash and the signature. A client that does not ask gets the answer
as before.

**The check.** A Required session (PQ on) checks the attestation once per
resolution, after the classical chain verified and named the contract's key,
against the pinned roots: the certificate's issuer, signature, purpose and
dates, then the signature over its own reading of the head. Outcomes are
`history_` and then `verified`, `unavailable` (no attestation: an older
platform, no signer key in date, a busy signer), `malformed`,
`unknown_certificate`, `unpinned_root`, `certificate_signature`, `expired`,
`not_yet_valid`, `purpose` or `signature`. A history with no generations (the
unsigned tier) has nothing to attest and counts nothing.

**Log mode.** The outcome is counted with the connections' (§6) and reported
on a later proof request; the front counts it in
`urnetwork_connect_platform_auth_client_outcomes_total`. The session goes on
as before whatever the outcome.

**Refusal.** Built in and on by default, held by a release:
`PlatformKeyHistoryRefuseFromRelease`, compiled in, empty now. From the
release the owner sets it to, a PQ-on session treats any outcome but
`verified` as a failed history and rejects the peer, as it does a history
that does not verify. PQ-off clients never check. No remote switch.

**Cost.** The api signs once per answer that asks: about 100 history reads a
second fleet-wide today, one ML-DSA-87 signature each (about a millisecond of
a core), under the same bound as the fronts (a quarter of the cores, 100 ms
wait, else no attestation). An answer grows by 4,627 bytes of signature (6.2
KB in base64), and by the 7.3 KB certificate (9.8 KB in base64) the first time
a client meets a signer certificate (each day's).

## 12. The extender directory (G8)

**The gap.** Directory records and revocations are signed by an Ed25519 root
the apps carry (extender_record.go). Who can sign records decides which
extenders a client dials. Content is not at stake (the inner TLS to the
platform is checked by §6), but availability and camouflage are.

**The signature.** Each record and revocation the operator signs also carries
a proof by the extender directory signer, certified by the pinned roots for
purpose 3, over the same body bytes the root signs:

| Field | Bytes |
|---|---|
| tag | `urnetwork-extender-directory-proof-v1`, then a zero byte |
| certificate hash | 32: the signer's certificate |
| kind | 1: 1 record, 2 revocation |
| body | the serialized body, as the root signs it |

The signature is ML-DSA-87 by the signer, with the tag as its context. The
proof travels in `ExtenderRecord.PostQuantumProof` and
`ExtenderRevocation.PostQuantumProof` (version byte, certificate hash, then
the signature with a 2-byte length: 4,662 bytes). A reader that predates the
field skips it, and the root signature still covers the body alone.

**Which channels carry it.** The records the operator hands out over the api
(activation, release) and gossips carry it, so the mesh holds it. An extender's
feed sends it only to a client that asks (`ExtenderFeedRequest.PostQuantum`,
set by a PQ-on client), so a PQ-off client's feed is as before. The dns TXT
sets and the seed bundles carry none: their size is bounded and shared by every
client, and a proof would crowd out most of their records.

**The certificates.** A PQ-on client's hello adds `post_quantum=v1` and
`have=`; the answer gains `extender_directory_certificates`, the signer's
certificates in date (a record lives a day and each day's key is certified for
72 hours) less those the client holds. The client verifies each under its
pinned roots once and holds it by hash.

**The check.** A PQ-on client's directory checks the proof of each record or
revocation it is about to apply, newer than what it holds: the certificate the
proof names must be held and verified, in date, and the signature must verify
over the body. Outcomes are `directory_` and then the same list as §11.
Records that arrive by dns or a seed bundle count `unavailable`; a record that
arrives before the first hello brought the certificates counts
`unknown_certificate`.

**Log mode, refusal.** As §11, with its own gate,
`PlatformExtenderDirectoryRefuseFromRelease`. From that release a PQ-on
client refuses a record or revocation whose proof does not verify. Before the
owner sets it, the dns sets and the seed bundles either carry proofs or PQ-on
clients go without them; the `directory_unavailable` count shows how much that
is.

**Cost.** The operator signs once per record or revocation it issues (about
30,000 records a day gossiped, about a minute of a core a day). Each record
grows by 4.7 KB wherever it carries the proof: up to about 140 MB a day for a
mesh member that hears every record, and about 4.7 KB per record a PQ-on
client takes from a feed. PQ-off feed clients, the dns sets and the seeds pay
nothing.

## 13. Keys of §11 and §12: where they live and how they are issued

Owner decision D5: the pinned roots certify one key-history signer and one
directory signer, online, and the apps pin only the roots. Each is issued like
a front's server key: the daily issuer run makes a fresh one, certifies it for
72 hours, and records it in `platform_auth_server_key` under the purpose's name
(`key-history`, `extender-directory`), its seed sealed under the vault's
wrapping secret (`platform_auth.yml`) for that name. So the vault holds what
makes them (the root) and what opens them (the wrapping secret), and a copy of
the database alone yields no key. A leaked signer key is good for at most 72
hours, with no step for anyone.

The api (key history, directory) and the taskworker (directory) read the
newest key of each purpose every 10 minutes, as a front reads its own. A
missed issue alerts as a front's does (the same run issues all), and an issue
outside the schedule pages as any does.

Owner steps: none beyond G2's. The root ceremony, the wrapping secret, the
issuer's timer and pinning the root and spare (platform_auth_roots.go) make
§11 and §12 work too; until the roots are pinned, PQ-on clients count every
signer `unpinned_root`.

Tests (connect, server), each failing before the change: a valid attestation
and a valid proof pass; a missing, bad, expired or unknown one is counted in
log mode and the answer used as before; a signer no pinned root certified is
counted `unpinned_root`; with a gate set a PQ-on client refuses; a PQ-off
client checks, asks and counts nothing; a feed sends proofs only to a client
that asks; the server's attestation and proofs verify at the client; golden
vectors pin both statements.
