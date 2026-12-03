# ECH: encrypted client hello on the platform's own edge

Status: designed and built 2026-11-28 (owner decision on connect#36 and
connect#33: "Build ECH first"). The client side (connect `ech.go`,
`net_ech.go`; sdk `ech.go`) is on main and inert: no app holds a config list
until the edge has keys and says so. The edge side (server `nginx/ech.go`, the
front's TLS configs, `echctl`), the dashboards (server
`grafana/dashboards/lbalt.json`) and the alerts (warp
`grafana/alerting/ech.yml`) are on branches `feat/ech-1128`. Nothing is
deployed, and no DNS record or vault file exists yet (§8).

The decision, in short:

- ECH on our edge, with DNS HTTPS records.
- Then no SNI-exposing ("normal") dial to an edge name wherever ECH works.
- Where ECH doesn't work (blocked, or no config), today's behaviour: the
  normal and resilient dialers with the name in the clear, plus extenders.
- connect#33's new dialers (small-UDP and HTTP/3 spoofing extenders, the
  shared-edge proxy mode) stay in the backlog.
- The public (outer) name is a ww.dev name (owner, 2026-11-28).

## 1. Where the names are dialed, and where TLS ends

**Names.** A network space dials the edge under its host (`bringyour.com` for
the apps): `api.<host>` (https), `connect.<host>` (wss and H1+ over TCP 443;
raw QUIC on UDP 443; whodis on UDP 53 and 4053), `gossip.<host>` (wss), and
the family names `api-v4`, `api-v6`, `connect-v4`, `connect-v6`. The api's
retired alt names (`alt.<host>`) are DNS aliases of the edge, dialed by the
alt h3 and whodis api dialers with the api name as SNI.

**Who dials them in connect.**

- `ClientStrategy`'s normal dialer and its four resilient dialers (fragment,
  reorder, fragment+reorder, fragment+segment) dial TCP 443 with the name as
  SNI, through `dialControlTlsWithFamilyFallback`. They present the Chrome
  hello through uTLS (`net_tls_hello.go`) unless the configuration is one it
  can't carry, an ECH config list included, which keeps Go's hello. These
  dialers exist when `ExposeServerHostNames && ExposeServerIps`, which every
  app sets.
- The platform transport's h3, h3dns and h3dnspump modes dial QUIC with the
  connect name as SNI (`transport.go`), and the alt dialers dial QUIC with
  the api name (`net_http_alt.go`). Auto mode starts H1 first and the h3
  modes in skewed parallel, so QUIC hellos go out beside the TCP ones.
- The extenders carry the edge's TLS inside their own: the outer hello names
  a spoof domain and goes to the extender's address; the edge name travels in
  the inner hello, which only the extender sees. VLESS likewise.

**Where TLS ends.** Since 2026-11-20 every non-transparent lb interface is
fronted by connect itself (server LBALT.md, `lb_alt`): connect's front
terminates TLS on TCP 443 and QUIC on UDP 443 and 4053/53 in Go's crypto/tls
(server `nginx/tls.go` `newTlsConfigs`), serves connect names in-process, and
forwards every other fronted name as HTTP/1.1. nginx (warp `lb/`, OpenSSL 3.0
from Ubuntu 24.04, no ECH) no longer serves these interfaces, and stays the
rollback (D18). So ECH is a Go server feature here: Go 1.27.4's
`tls.Config.EncryptedClientHelloKeys`.

**Certificates.** The front loads every served name's pair once at start by
warpctl's `findLatestTls` rule over the vault's `tls/<version>/<name>/`
(server `nginx/tls.go`); a new certificate takes effect on the next connect
deploy. Pairs are issued with lego through `warpctl certs issue`, which
reissues every name's certificate at once (Route 53 and Cloudflare DNS-01).
The bringyour.com key is also the JWT signing key: reissuing it rotates
signing, which needs the verifiers restarted first. Nothing in this design
touches those pairs.

**Public DNS, 2026-11-28.** `api`, `connect` and `gossip.bringyour.com` have
A and AAAA records and no HTTPS records (zone on Route 53). `ur.io` is
proxied by Cloudflare and publishes Cloudflare's own ECH config (public name
`cloudflare-ech.com`); nothing the apps dial is on it, and the store never
takes a config for a name that is not an edge name. `ww.dev` (registrar
Squarespace, DNS on Cloudflare, zone signed but no DS at the registry) has no
A, AAAA, HTTPS, CAA, MX or TXT record at the apex or the names tried, and no
TLS endpoint. Certificate Transparency shows Let's Encrypt certificates for
`*.ww.dev` and `ww.dev` (latest issued 2026-10-12, valid to 2027-01-10) and
for `main-<service>.ww.dev` (2026-09-03): ww.dev is already one of the
fronted domains (server LBALT.md D6), served but not published in DNS.

**Go 1.27.4.**

- Client: `Config.EncryptedClientHelloConfigList` makes the handshake succeed
  only with ECH accepted. A rejection returns `*tls.ECHRejectionError` with
  the server's retry configs, after verifying the server's certificate for
  the public name against `RootCAs` (InsecureSkipVerify, VerifyPeerCertificate
  and VerifyConnection are not used on that path). An empty retry list is "a
  secure signal from the server" that it has no ECH. MinVersion must be TLS
  1.3. QUIC clients take the same field; quic-go wraps the error so
  `errors.As` finds the rejection.
- Server: `EncryptedClientHelloKeys` on the listener's base config decrypts,
  trying every key, before `GetConfigForClient` runs, which then sees the
  inner hello and its real name. On a rejection the retry configs come from
  the keys marked `SendAsRetry` of the config `GetConfigForClient` returned,
  whose name is the outer (public) one. Supported kems include
  DHKEM(X25519) and the ML-KEM hybrids.
- connect's Chrome hello (uTLS 1.8.2) can carry ECH too, but connect keeps
  Go's hello for every ECH dial (§5).

## 2. Keys

**Format.** `vault/<env>/ech/ech.yml` (server `nginx/ech.go`):

```yaml
public_names:
  - <every outer name a client may hold a config for>
keys:
  - config: <standard base64 of the marshalled ECHConfig>
    private_key: <standard base64 of the hpke private key>
    created: <RFC 3339>
    retry: <true: advertised; false: accepted only>
```

Every key decrypts. Only `retry: true` keys are advertised: as a rejection's
retry configs, and in the `X-UR-Ech-Config-List` header of the api names'
responses (§4). A key is DHKEM(X25519, HKDF-SHA256) with HKDF-SHA256 and
AES-128-GCM, then ChaCha20-Poly1305, the suites browsers offer, so the DNS
records serve browsers calling the api too. `maximum_name_length` is 32, so
api and connect hellos pad to the same length. The ML-KEM hybrid kem is a
later change: no common client sends it yet, and an odd encapsulation size
would set our hellos apart.

**Public names' certificates.** Each public name needs a certificate the
pinned roots verify (Let's Encrypt), since clients check a rejection against
it: `vault/<env>/ech/<name>.pem` (leaf, then issuer) and `.key`, else the
pair the tls/ tree holds for the name by `findLatestTls`, such as a
`star.ww.dev` wildcard. The ech/ pair is outside tls/ so nothing else can pick
it up. A public name may not be a name the route table serves exactly; the
front refuses to start then.

**Tool.** `echctl` (server `echctl/`), run by the owner on their vault
checkout. It never prints a private key.

- `generate --file --public-name [--maximum-name-length]`: adds a key,
  accepted only, creating the file if needed.
- `publish --file --config-id`: advertises that key alone.
- `retire --file --config-id`: removes an accepted-only key.
- `status`, `records`, `bundle`, `probe` (§8).

**Rotation**, monthly (EchKeyRotationOverdue warns at 45 days):

1. `generate` the new key (accepted only), deliver the vault, deploy connect.
   Every block now accepts both keys; clients still use the old one.
2. `publish` the new key, deliver, deploy. Blocks advertise the new key: api
   responses carry it, and a client whose config a block can't open is
   rejected with it as retry configs. The old key is still accepted, so no
   client pays a retry during the overlap.
3. After the overlap, a week, `retire` the old key, deliver, deploy. A client
   that still holds it pays one rejection and retry, then holds the new list.

A rolling deploy is safe at every step: a block advertises only keys every
block already accepts (step 1 came first), and a stale or mixed list costs at
most one retry. A leaked key exposes the inner names of the hellos recorded
under it; rotating bounds that window.

## 3. The outer name, and what a censor still sees

The outer hello carries the public name, a ww.dev name, in the clear, plus
the ECH extension; the inner hello, with `api.bringyour.com` or
`connect.bringyour.com`, the alpn and the session ticket, is encrypted. A
censor still sees:

- the destination address: the edge's, the same addresses DNS publishes for
  `api.bringyour.com`. ECH does not hide the edge; blocking by address
  defeats it (the extenders and connect#33's shared-edge mode are for that);
- the public name, so blocking `*.ww.dev`, or every hello with an ECH
  extension, stops ECH. Clients then judge ECH blocked and dial as before
  (§5);
- Go's hello fingerprint with an ECH extension (§5), and the hello's size;
- whatever the client leaks elsewhere: plain DNS for the edge names when DoH
  fails (`BootstrapPlainDnsReserve`), and the inner name to an extender.

**Recommendation for the owner, not decided:** a dedicated label under
ww.dev rather than the apex. The apex is already in a served certificate and
may be a fronted name; a dedicated name can be changed, or moved to another
domain, without touching anything else; and its certificate can be issued and
renewed alone. A plain label is better than one that says `ech`. It needs no
A or AAAA record: clients reach the edge by the edge names' addresses, and an
unpublished name keeps ww.dev out of passive DNS beside the edge addresses
(a prober who sends the name to an edge address learns the link anyway).

**Recommendation: keep the inner names.** api and connect stay under
bringyour.com. ECH hides them where it works; where it doesn't, moving them
to ww.dev would only make one block take out both the outer and the inner
names, and it would mean new certificates, a migration host for every space
and app releases. Keeping the outer domain separate from the service names
also lets it be replaced alone if it is blocked.

## 4. Distribution

- **DNS HTTPS records** (`echctl records`): `api`, `connect` and
  `gossip.bringyour.com` (and the family names, if wanted) get
  `HTTPS 1 . ech="<advertised list>"` in Route 53, TTL 300. Browsers and other
  standard clients use them: ur.io's api calls from Chrome or Firefox with
  secure DNS get ECH from these alone. warpctl's Route 53 reconcile manages
  only A, AAAA and CNAME, so it leaves them alone. Our apps do not read DNS
  for configs: where it matters DoH is filtered, and an unauthenticated
  record adds nothing the next two channels don't give.
- **The edge's own header**: every response of an api name carries the
  advertised list in `X-UR-Ech-Config-List` (server
  `nginx/response_headers.go`), so a client learns the edge's current list
  from its first api response, whatever dialer carried it, plain, extender or
  ECH. The store takes it only from an edge name over a connection whose
  chain verified (`EchConfigStore.observeResponse`). The header is free over
  h2 and h3 after the first response (header compression). The front sends
  it only while it advertises a key, so nothing reaches a client before the
  edge is ready.
- **Retry configs**: a rejection's retry configs, authenticated by the public
  name's certificate, replace the stored list at once.
- **The cache**: the space's `.ech_config` (sdk `ech.go`) restores the list at
  the next start. A sign-out removes it with the rest of the local state.
- **Built into the app**: sdk `bundledEchConfigLists`, by space host, from
  `echctl bundle`. Empty today. A bundled list starts only a space that
  stored nothing: the edge's list, and its word that it has none, outrank
  it.

**Before the first connect.** A fresh install starts from the bundled list
when one is built in, and dials ECH at once. Without one, its first dials are
today's, and the first api response, carried by any dialer, gives it the list.
A restart starts from the cache.

## 5. Dial order

The store (connect `net_ech.go` `EchConfigStore`) is the space's, shared by
its strategy and transports. Its edge names are the space's api, platform and
gossip names and their family names (sdk `spaceEchEdgeHosts`).

**With a config list, where ECH is not judged blocked**, every normal and
resilient dial to an edge name offers ECH, with Go's hello carrying the list
(`echClientHandshake`, tls 1.3 required):

1. accepted: the dial succeeds, and the network's failure count resets;
2. rejected with retry configs: they replace the stored list and the dial is
   tried once more with them;
3. rejected again, or the handshake failed: the dial fails, and the race goes
   on to its other dialers, the extenders. No dial of an edge name presents
   it in the clear while ECH works;
4. rejected with no retry configs: the edge says, authenticated by the public
   name's certificate, that it has no ECH. The list is cleared and this dial
   and the later ones go as today.

The QUIC dials (h3 transport, alt) offer the list too, keep a rejection's
retry configs for their next attempt, and take the edge's "no ECH". A failed
QUIC dial counts nothing, since a network may filter udp whatever the hello
carries.

**Without a list, for a name that is not an edge name, or where ECH is judged
blocked:** exactly today's dial, Chrome hello and name in the clear, plus the
extenders. `TestEchWithoutConfigDialsAsBefore` pins this.

**How "ECH works here" is learned.** A failed ECH handshake after its tcp
connect succeeded counts against the current network; a connect failure and a
canceled dial count nothing (neither says anything about ECH). Three such
failures with no acceptance between them (`EchSettings.BlockedFailureCount`)
judge ECH blocked on the network, which one round of the race reaches where a
censor blocks ECH, since all five dialers fail together. A blocked network is
dialed as today for an hour (`EchSettings.BlockedTimeout`) or until the
network changes (`AddNetworkChangeListener`), then ECH is tried again. The
judgment is in memory, for the current network: no host supplies a stable
network id today.

**Go's hello, not Chrome's.** uTLS can put a real ECH extension in its Chrome
hello, which would blend with Chrome's ECH traffic; that is a later change,
once it has interop tests against the Go server for rejections, retries,
tickets and the hello retry. Until then an ECH dial is Go's hello, and a
censor that filters Go's fingerprint makes ECH judged blocked, which falls
back to the Chrome hello in the clear.

## 6. Operations

**Edge metrics** (server `nginx/route_http_metrics.go`), per connect process:

- `urnetwork_front_ech_handshakes_total{transport, result}`: accepted, or
  rejected under a public name (a client whose config no key opens);
- `urnetwork_front_ech_keys{retry}`: keys loaded, advertised or accepted only;
- `urnetwork_front_ech_newest_key_timestamp_seconds`;
- `urnetwork_front_ech_certificate_expiry_timestamp_seconds`;
- `urnetwork_connect_front_tls_handshake_offers_total{name_class="ech"}` and
  `urnetwork_front_quic_client_hellos_total{name_class="ech"}`: hellos under
  a public name.

**Client counts**: `EchConfigStore.Stats()`: accepted, retries, rejections,
the edge's "no ECH", failures, blocked judgments and plain dials while a list
is held. They are logged when a judgment changes; they are not uploaded.

**Dashboard**: the lb_alt dashboard's ECH panels: handshakes by result, the
share of api and connect TCP handshakes using ECH (the rollout's measure),
the rejection share, keys loaded across blocks, key age, certificate days
left.

**Alerts** (warp `grafana/alerting/ech.yml`, all warn): EchRejectionsHigh
(over 20% of 30 minutes' ECH handshakes, at least 20), EchKeyRotationOverdue
(45 days), EchCertificateExpiring (21 days), EchKeysUneven (blocks disagree
for 3 hours).

**Canary order**: keys accepted only on the beta block, then every block;
probe each edge address with `echctl probe`; publish on beta, then every
block; then the DNS records; the client releases are already inert on main.

**Rollback**:

- Keep `ech/ech.yml` and the public names' certificates on the edge for as
  long as any client may hold a config. Empty `keys:` instead: every block
  then rejects ECH with no retry configs, which each client takes as the
  edge's word, clears its list and dials as before. Remove the DNS records.
- Reverting connect to a release without ECH also works, more slowly: such a
  front answers the public name with the default certificate, which clients
  fail to verify, and each judges ECH blocked after three failures. The same
  holds for an interface moved back to nginx (`lb_alt: false`), whose
  OpenSSL has no ECH.
- There is no client switch: the edge's word is the switch (no hidden
  settings).

## 7. Tests

connect (`ech_test.go`, `net_ech_test.go`, against Go tls servers and a
quic-go server holding keys):

- `TestEchDialAcceptedForEveryDialer`, `TestEchQuicHandshakeAccepted`;
- `TestEchStrategyWithConfigNeverPresentsEdgeName`;
- `TestEchRejectionRetriesOnceWithRetryConfigs`,
  `TestEchSecondRejectionMovesOnWithoutPlainSni` (the race completes over a
  stand-in extender);
- `TestEchWithoutConfigDialsAsBefore`;
- `TestEchKeyRotationAcceptsOldAndNewKeysInOverlap`;
- `TestEchEdgeWithoutKeysKeepsTheClientWorking`;
- `TestEchBlockedAfterHandshakeFailuresDialsAsBefore`,
  `TestEchConnectFailureAndCancelCountNothing`;
- `TestEchStoreTakesConfigListFromVerifiedEdgeResponse`,
  `TestEchStoreSourcePrecedence`,
  `TestEchQuicTlsConfigOffersTheListAndKeepsRetryConfigs`, and the codec.

sdk (`ech_test.go`): the edge names, a space without state, persistence,
the bundle's precedence. server (`nginx/ech_test.go`, `echctl/main_test.go`):
the key file's checks, TCP and QUIC acceptance through the front's configs,
rejection under the public name with retry configs, the overlap, a file with
no keys, a front without the file, the header, the counter, the vault
layout, the public name conflict, and every echctl command including a probe.
warp (`grafana/ech_alerts_test.go`): the rules' shape and promtool
evaluations.

## 8. Owner steps

Placeholders: `PUBLIC_NAME` is the ww.dev name chosen (§3); `VAULT` is the
vault checkout; run echctl from a server checkout that has
`feat/ech-1128` merged (`go run ./echctl ...`).

1. **Certificate for PUBLIC_NAME.** If the vault's tls/ tree has a pair
   covering it (a `star.ww.dev` pair; CT shows a `*.ww.dev` certificate
   issued 2026-10-12), nothing to do: the front uses it. Otherwise issue one
   for this name alone, never with `warpctl certs issue` (it reissues every
   certificate, bringyour.com's and so the JWT key included):

   ```
   docker run --rm -e CF_DNS_API_TOKEN=<the ww.dev token> -v "$PWD/lego:/.lego" \
     goacme/lego:v4.35.2 --accept-tos --key-type ec256 --dns cloudflare \
     --email admin@ww.dev --dns.resolvers 1.1.1.1:53 --dns.propagation-wait 20s \
     --domains PUBLIC_NAME run
   cat lego/certificates/PUBLIC_NAME.crt lego/certificates/PUBLIC_NAME.issuer.crt > VAULT/main/ech/PUBLIC_NAME.pem
   cp lego/certificates/PUBLIC_NAME.key VAULT/main/ech/PUBLIC_NAME.key
   ```

   Renew it every 30 days with the other certificates (EchCertificateExpiring
   warns at 21 days left).
2. **ww.dev at the registrar and Cloudflare.** The registration (Squarespace)
   runs to 2027-02-17: confirm it renews automatically, since the public
   name's certificate can't be renewed once it lapses. At Cloudflare: no A,
   AAAA or HTTPS record for PUBLIC_NAME and nothing proxied under it (clients
   reach the edge by the edge names' addresses); optionally
   `CAA 0 issue "letsencrypt.org"` at the apex. The zone is signed at
   Cloudflare but the registry holds no DS record; adding one is optional and
   not needed for ECH.
3. **Keys**: `go run ./echctl generate --file=VAULT/main/ech/ech.yml
   --public-name=PUBLIC_NAME`; commit the vault (git-crypt).
4. **Deliver and deploy, accepted only**: deliver `VAULT/main/ech/` to
   `/srv/warp/vault/ech/` on every edge that runs connect blocks, the
   single-file way (checksum first; no `run-edges.sh` restart of every unit),
   merge server `feat/ech-1128`, and deploy connect: beta, then g1 to g4.
   Check each block logs `[front]ech: 1 keys, 0 advertised` and
   `urnetwork_front_ech_keys{retry="false"}` is 1 everywhere. Probe each edge
   address: `go run ./echctl probe --file=VAULT/main/ech/ech.yml
   --address=<interface address>:443 --server-name=api.bringyour.com`, and
   with `--quic`: both print `accepted: ech true`.
5. **Publish**: `go run ./echctl publish --file=VAULT/main/ech/ech.yml
   --config-id=<id>`; commit, deliver, deploy connect (beta first). Check
   `curl -sD- -o /dev/null https://api.bringyour.com/clock` shows
   `X-UR-Ech-Config-List`, and the ECH share panel starts to rise.
6. **DNS HTTPS records (Route 53, bringyour.com)**: `go run ./echctl records
   --file=VAULT/main/ech/ech.yml --host=api.bringyour.com
   --host=connect.bringyour.com --host=gossip.bringyour.com > ech-records.txt`,
   then apply the printed change batch:
   `aws route53 change-resource-record-sets --hosted-zone-id <bringyour.com
   zone> --change-batch file://<the batch>` (the console's record types
   should list HTTPS; if the zone refuses the type, skip this step: the apps
   don't need it). Check `dig +short api.bringyour.com TYPE65 @1.1.1.1`.
   Re-run after every publish.
7. **Alerts**: merge warp `feat/ech-1128` and deploy grafana, with the
   version guard (never over a newer build).
8. **Clients**: connect and sdk are on main; the nightly ships them. Later,
   optionally, build the list in: `go run ./echctl bundle
   --file=VAULT/main/ech/ech.yml --space-host=bringyour.com` into sdk
   `bundledEchConfigLists`, re-run at each rotation's publish.
9. **Watch** the lb_alt ECH panels and the four alerts: the ECH share should
   rise over days as clients make api calls; rejections should stay near zero
   outside a publish; a network where ECH is blocked shows as today's
   handshakes, not as errors.
10. **Roll back** as in §6: `keys: []` with the file and certificates kept,
    deliver, deploy connect; then remove the DNS records.

## 9. Not done here

- The Chrome hello with real ECH through uTLS (§5).
- Reading DNS HTTPS records in the apps (§4).
- A stable per-network memory of the blocked judgment: hosts supply no
  network id today.
- Keeping `.ech_config` across a sign-out (it is a cache of public data; the
  next sign-in's first dials are today's until an api response).
- Hot reload of keys and certificates: they load at start, as the fronted
  names' certificates do.
- connect#33's dialers, and ECH on the extenders' inner hello (the extender
  sees the name there, a censor does not).
