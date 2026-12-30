# IP Security — connect data plane

Status: implemented · Scope: `connect` data plane · Source: `ip_security.go`, `ip_security_public.go`, `ip_security_local.go`, `ip_security_cfaa.go`, `ip_security_cfaa_block.go`, `ip_security_dmca.go`, `ip_security_webstandard.go`, `security/main.go`

This is the authoritative specification of the `connect` IP security pipeline. It
consolidates the formerly separate CFAA and DMCA security docs into a single
reference. It describes the **intended** behavior; the code is the implementation of
this spec. Where the two disagree, that is a bug in one of them.

The pipeline has two layers, evaluated cheapest-first, behind the destination
rules (§2.2.1, §2.2.2), which decide where a packet may go at all:

1. **CFAA — static endpoint reputation** (`ip_security_cfaa.go`): a stateless,
   per-packet check of the destination/source against a blocked-IP table plus a
   fixed port/protocol policy.
2. **DMCA — stateful deep-packet inspection** (`ip_security_dmca.go`): a per-flow
   state machine that catches BitTorrent (and unsanctioned encrypted egress) from
   the packet *payload*, independent of port.

---

## 1. Goals and motivation

Exit / provider nodes forward user traffic to the public internet under the
provider's own IP address. Three distinct harms follow. The destination rules
target the first, and each layer one of the others:

- **Reaching the provider's own network.** A consumer's traffic leaves from the
  provider's host, so a destination that is that host or on one of its links
  reaches the provider's own services and LAN: its global IPv6 address and the
  rest of its delegated prefix, its router at `<prefix>::1`, a public IPv4
  address bound to an interface, its router's public address by hairpin NAT,
  carrier-grade NAT and tailscale peers in `100.64.0.0/10`. Ports do not help:
  the port policy passes 80, 443, DNS and every user port. Under every
  relationship but a same-network one, a destination must therefore be
  globally reachable (§2.2.1), and in the provider role it must not be the
  provider host or on its links (§2.2.2). A user's own devices
  (`ProvideMode_Network`) may still reach their own LAN.
- **Computer-fraud / abuse (CFAA-class).** A provider's address must never
  originate (or receive) traffic to known-malicious or hijacked address space
  (botnet C2, malware hosts, hijacked netblocks), nor speak known-abused or
  insecure-privileged ports. The static reputation layer handles this with a
  binary-search IP lookup plus a constant-time port check per packet.
- **Copyright / DMCA.** BitTorrent swarm participation from the provider IP
  generates copyright-infringement complaints. Port rules alone are insufficient
  (BitTorrent uses random high ports and 443), so a stateful payload detector
  suppresses BitTorrent on **any** port.

Design rationale for the two-layer split: the static layer is cheap and
unambiguous, so it runs first and filters the clear cases; the stateful detector is
more expensive (per-flow state, payload inspection) and only sees what the static
layer has no opinion on.

---

## 2. Architecture

### 2.1 Interface and results

```go
type SecurityPolicy interface {
    Stats() *SecurityPolicyStatsCollector
    Inspect(provideMode protocol.ProvideMode, ipPath *IpPath, payload []byte) (SecurityPolicyResult, error)
}
```

| Result                         | Value | Meaning |
|--------------------------------|-------|---------|
| `SecurityPolicyResultDrop`     | 0     | Silently drop the packet. |
| `SecurityPolicyResultAllow`    | 1     | Forward the packet. |
| `SecurityPolicyResultIncident` | 2     | Drop, and count it as abuse by its source.   |

`payload` is the L4 payload (may be nil for header-only inspection) and is valid
only for the duration of the call — detectors copy out anything they retain and
never alias the shared (recycled) packet buffer.

Three implementations exist: `egressSecurityPolicy`, `ingressSecurityPolicy`, and
`disableSecurityPolicy` (always Allow; for testing / opt-out).

### 2.2 Egress pipeline (destination)

For each egress packet, in order:

1. **Network bypass** — `provideMode == ProvideMode_Network` (same-network
   relationship) → **Allow**.
2. **Service refusal** — `ProvideMode_Service` has no ip path → **Incident**, the
   verdict the local bypass and block overrides cannot route. It is the third
   layer: the client drops such a source's frames before any callback, and a
   provider refuses them whatever policy it runs. No other relationship reaches
   this rule, so it needs no rules generation (§2.4.2): the generation orders
   rules a client's flows can meet.
3. **Shared address space** — destination in `100.64.0.0/10` (RFC 6598) →
   **Drop** with `shared-address-space` when
   `CfaaSecurityPolicySettings.DropSharedAddressSpace` is on, in place of the
   not-public **Incident** the next step gives it (§2.2.1). Off, the default,
   nothing changes: the packet goes on to the next step, which refuses it as an
   Incident, and the reason is counted beside the one that decides it (§2.5),
   which is the shadow release that comes before the drop. The drop exists so
   that reaching carrier and overlay addresses refuses without counting as abuse.
4. **Public-unicast** — destination not globally reachable (§2.2.1) →
   **Incident** (`not-public`), except TCP to the synthetic speed server and a
   destination inside one of `CfaaSecurityPolicySettings.PublicUnicastPrefixes`,
   which this rule judges public unicast whatever the tables say. The setting is
   empty by default, which changes nothing; the sidecar names its network's
   overlay block there on the bridge's clients and hosts, so a flow to an overlay
   address reaches the host's egress hook while the rest of `100.64.0.0/10` keeps
   the Incident. Step 3 still runs first, and every step after this one still
   applies.
5. **Provider-local** — provider role only (§2.2.2): destination is the provider
   host, on one of its links or a service anycast address → **Drop**
   (`provider-local`); no read of the host's addresses has succeeded yet →
   **Drop** (`provider-local-unknown`).
6. **CFAA layer** — `cfaa.inspect(destIp, destPort, proto, version)`:
   - `cfaaDrop` → **Drop**
   - `cfaaAllow` → **Allow** (definitive; skip DPI)
   - `cfaaPass` → hand to the **DMCA layer**.
7. **DMCA layer** — `dmca.inspect(ipPath, payload)` → Allow / Drop / Incident.

A homogeneous packet group (the multi-client's batch path) takes the same steps
once, on its first path.

#### 2.2.1 The public-destination rule

`isPublicUnicast` (`ip_security_public.go`) follows the "Globally Reachable"
column of the IANA IPv4 and IPv6 Special-Purpose Address Registries (checked
2026-11-09). Each table row cites its RFC, and the rules pin covers the tables
(§2.4.2). An IPv4-mapped IPv6 address (`::ffff:a.b.c.d`) is judged as its IPv4
address. A malformed address (neither 4 nor 16 bytes) is never public.

Not public, IPv4:

| Block | Name |
|-------|------|
| `0.0.0.0/8` | "this network", with the unspecified address |
| `10.0.0.0/8`, `172.16.0.0/12`, `192.168.0.0/16` | private-use (RFC 1918) |
| `100.64.0.0/10` | shared address space (RFC 6598): carrier-grade NAT, tailscale peers and MagicDNS `100.100.100.100` |
| `127.0.0.0/8` | loopback |
| `169.254.0.0/16` | link local, with the cloud metadata endpoint |
| `192.0.0.0/24` except `192.0.0.9/32` (PCP anycast) and `192.0.0.10/32` (TURN anycast), both provider-local in the provider role (§2.2.2) | IETF protocol assignments: the 464XLAT prefix, the dummy address, NAT64 discovery |
| `192.88.99.2/32` | 6a44 relay anycast (RFC 6751) |
| `198.18.0.0/15` | benchmarking (RFC 2544), also the fake-ip range of local proxies (Clash, sing-box, Surge) |
| `224.0.0.0/4` | multicast |
| `240.0.0.0/4` | reserved, with the limited broadcast `255.255.255.255` |

Not public, IPv6:

| Block | Name |
|-------|------|
| `::/96` | unspecified, loopback, the deprecated IPv4-compatible form |
| `64:ff9b::/96`, `64:ff9b:1::/48` | NAT64 (the well-known prefix embeds an IPv4 address; refused although the registry marks it reachable) |
| `100::/64`, `100:0:0:1::/64` | discard-only (RFC 6666), dummy prefix (RFC 9780) |
| `2001::/23` except `2001:1::1/128` (PCP anycast), `2001:1::2/128` (TURN anycast), `2001:1::3/128` (DNS-SD service registration anycast), all three provider-local in the provider role (§2.2.2), `2001:3::/32`, `2001:4:112::/48`, `2001:20::/28`, `2001:30::/28` | IETF protocol assignments: Teredo `2001::/32`, benchmarking `2001:2::/48`, the deprecated ORCHID `2001:10::/28` |
| `2001:db8::/32`, `3fff::/20` | documentation |
| `2002::/16` | 6to4 (embeds an IPv4 address) |
| `3ffe::/16` | the historical 6bone |
| `5f00::/16` | SRv6 SIDs (RFC 9602) |
| `fc00::/7`, `fe80::/10`, `fec0::/10`, `ff00::/8` | unique-local, link-local, the deprecated site-local, multicast |

Two decisions depart from the column:

- **The IPv4 documentation blocks stay public** (`192.0.2.0/24`,
  `198.51.100.0/24`, `203.0.113.0/24`). No network routes them, so a public
  relationship reaches nothing through them except a network numbered from them.
  On a provider the guard refuses its own addresses there and its link when the
  link is `/28` or narrower, as for any public address (§2.2.2); a wider link
  numbered from them is reachable like a wider public IPv4 LAN, a documented
  limit. Android's escape-mode tun numbers itself `192.0.2.1/32` from
  `192.0.2.0/24`, and the tests use these blocks as their public destinations,
  as CODESTYLE.md requires; blocking them would move hundreds of tests to real
  addresses. The IPv6 documentation blocks are not public (`2001:db8::/32`
  never was), so the tests' public IPv6 addresses come from ORCHIDv2
  (`2001:20::/28`) and DRIP (`2001:30::/28`), reserved blocks the registry
  marks globally reachable.
- **TCP to the benchmarking blocks passes this step** (`isSyntheticSpeedDestination`):
  every NAT serves it in memory at the synthetic speed server
  (`ip_synthetic_speed.go`) and never dials it; with the server disabled the flow
  is reset (`EnableSyntheticSpeed`). The rest of the pipeline still judges it.
  Any other protocol to those blocks is an incident.

#### 2.2.2 The provider-local guard

Provider rule generation 5 applies the current destination policy again when opening a
TCP, UDP or ICMP egress flow. Direct native TCP and UDP sockets also check the resolved
address in the dialer's control callback. A custom dialer receives a checked numeric
destination. An approved Network flow retains its private-network access. The synthetic
speed TCP service terminates inside the NAT.

Provider rule generation 6 narrows the guard to what is the provider's own, not
what is next to it: an IPv4 interface subnet only when it is `/28` or narrower,
an IPv6 interface prefix wider than the `/56` only down to `/48`, and every
refusal a drop rather than an incident. Every checkpoint reads the same
process snapshot, so the packet path, the socket-time rechecks above, the
extender's dials (§2.2.4) and the ICE candidates (§2.2.3) apply the same rule.

In the provider role (`DefaultProviderSecurityPolicy` and the memory-bounded
provider policy, `ip_security_local.go`), a destination that passes the public
rule is still refused when it is this host or on one of its links:

| Source of the address | Local |
|---|---|
| Public IPv4 address on any interface, up or down | the address (`/32`) |
| Its interface prefix, when `/28` or narrower | the whole prefix |
| Its interface prefix, when wider than `/28` | nothing more |
| Public IPv6 address on any interface, up or down | the `/56` around it, never narrower than its `/64` |
| Its interface prefix, when `/48` to `/55` | the whole prefix, as reported |
| Its interface prefix, when wider than `/48` | nothing more than the `/56` |
| Observed IPv4 address | the address (`/32`) |
| Observed IPv6 address | the `/56` around it |
| Service anycast (PCP, TURN, SRP) | the address, before the first read too |
| IPv4-mapped form of any local IPv4 address | local |

- **Interface addresses.** Every public address on every interface, up or down
  (physical, tun/utun, tailscale, docker, wireguard and the rest). A non-public
  interface address adds nothing: its link is inside a block §2.2.1 already
  refuses, and leaving it out keeps a bogus wide mask on such an interface from
  making public space local. A non-canonical mask counts as its leading ones (the
  widest prefix it could mean); an absent mask as the address alone.
- **The IPv4 subnet.** The interface prefix of a public IPv4 address is local
  whole only when it is at least `Ipv4InterfacePrefixMinBits` long
  (`providerLocalNetworksSettings`, default `/28`, at most 16 addresses): a
  static block one operator holds, or a point-to-point uplink whose far end is
  the ISP's router. A host has a public IPv4 address on its own interface with a
  wider subnet only on a shared segment, a hosting provider's or an ISP's
  customer segment behind a modem in bridge mode, whose other addresses are other
  customers' hosts and their gateway, or under an overlay or bogus mask that
  would make a large part of the internet local. Refusing such a subnet refused
  unrelated public destinations, so a wider subnet adds only the address. Homes
  and cloud networks put a private address on the interface, which §2.2.1
  already covers, and their public address arrives as an observed address.
- **The IPv6 local prefix.** Around every IPv6 address, the prefix of
  `ProviderLocalSecurityPolicySettings.Ipv6PrefixBits`, even when the interface
  reports a `/128` (DHCPv6). The default is `/56`, the prefix a household or a
  cloud network is commonly delegated, so the router's other subnets and the
  network's other subnets, which reach and often trust each other, are local
  too; values outside 1 to 64 mean 64. An interface prefix wider than that is
  kept as reported down to `Ipv6InterfacePrefixMinBits` (default `/48`, a site's
  allocation); a wider one, an ISP's prefix on a tunnel or a bogus mask, adds
  only the `/56`. Where a provider is delegated a single `/64` the `/56` also
  covers neighbors; a dual-stack destination there still works over IPv4.
- **Down and tunnel interfaces.** No rule of their own: their addresses are this
  host's, and the two widths bound what their prefixes add, as for any
  interface.
- **Observed addresses.** The addresses the platform sees this host connecting
  from: an IPv4 one is local as itself (`/32`), an IPv6 one as the IPv6 local
  prefix around it. Behind a NAT that is the router's public address, which a
  consumer would otherwise reach by hairpin NAT; in a container it is the host's.
  Neither is on any interface the guard can read. The platform's resident holds
  every transport of a client, each with the address its edge resolved behind
  the ingress, and sends the client the set as `ObservedAddresses`
  (`TransferObservedAddresses`) from the control id whenever it changes (server
  `connect/resident_observed_addresses.go`). Every client applies it, provider
  or not, so a provider started later on the host starts with it; a frame from
  any source but the control id is ignored (`transfer_observed_addresses.go`).
  The message replaces the set, like `SetProviderObservedAddresses`.
  Non-public addresses are ignored, and at most 16 are kept, in order. A client
  older than the message type ignores it, as it ignores `CloseSequences`.
- **Service anycast.** Every anycast address the registries list for a service
  the network in front of the sender provides (`providerLocalAnycastAddrs`):
  port control (PCP, RFC 7723) `192.0.0.9` and `2001:1::1`, TURN (RFC 8155)
  `192.0.0.10` and `2001:1::2`, and DNS-SD service registration (SRP,
  RFC 9665) `2001:1::3`. The registries mark them globally reachable, so §2.2.1
  admits them, but a request to one is answered by the provider's own network:
  through a provider, a consumer could have the provider's gateway, a home
  router or an ISP's carrier-grade NAT, map a port of its public address to the
  provider host, allocate relays on that network's TURN server from inside it,
  or publish services on the provider's links through its registrar. They and
  their IPv4-mapped forms are local wherever the provider is, before the first
  read too (with the reason `provider-local` then, not `provider-local-unknown`).
  The registries' other anycast, AS112 and AMT relays, are global services and
  stay public. Since rules generation 4.
- **Mapped addresses.** An IPv4-mapped IPv6 destination of a local IPv4 address
  is local.

A refused destination is a **Drop** with the reason `provider-local`, not an
incident (since rules generation 6): a consumer cannot know a provider's
addresses, links or the network in front of it, and an incident counts as abuse
by its source. The reason is still counted in the policy's statistics. The client role
has no guard, and `ProvideMode_Network` bypasses it with the rest of the public
rules.

**Limits.** The guard covers the provider's own addresses and links, not every
host that trusts the provider's address. A public IPv4 LAN wider than `/28` (some
campus and enterprise networks number their LAN from public space) is reachable
through a provider on it beyond the provider's own address, as is an overlay
network numbered from a public block wider than the caps. A service anywhere that
allowlists the provider host's public address is reachable through it; a provider
host's address should not be trusted by other services. An off-prefix gateway and
a NAT or container-host address the platform has yet to observe stay outside the
snapshot.

**The snapshot.** The addresses are one snapshot per process behind an atomic
pointer, shared by every provider policy: the host and its links are the same
for all of them. A provider policy that is the only live one reads them before
it is returned. The snapshot's refresh loop starts with the package and runs for
the life of the process: while any provider policy is live it re-reads every
`RefreshInterval` (30 s; nothing reports an address change on a desktop or
server host) and `NetworkChangeDelay` (1 s) after every `NetworkChanged` from the
platform, and while none is it idles without reading. Starting with the package
keeps the loop out of whatever goroutine builds the first provider, such as a
test's synctest bubble. A read is one address dump through `anet` (Android 11 refuses the
netlink request `net` uses), falling back to the per-interface read
`control_family.go` uses when the dump fails. The per-packet check loads the
pointer and binary-searches merged IPv4 ranges and the sorted upper halves of
the IPv6 addresses; it never blocks, reads interfaces or allocates.

**Before the first read.** With no snapshot the guard fails closed: every
otherwise public destination is a **Drop** with the reason
`provider-local-unknown`, which reports no one: the consumer did nothing wrong.
Because a provider policy reads synchronously, a provider is in that state only
while the platform refuses the read, which the loop retries every interval and
after every network change. Failing open there would let a consumer reach the
host's own public addresses and LAN for as long as the read fails. A failed
later read keeps the last snapshot.

#### 2.2.3 Peer-to-peer candidates

The policy judges tunneled packets. A peer-to-peer association is another way a
peer can make this host send packets: its ICE candidates name the addresses this
host sends connectivity checks to (STUN over UDP, and a TCP connect for a passive
TCP candidate). Accepted as offered, any peer, a consumer of this provider among
them, could point those checks at this host or its LAN. So a peer's candidates
are checked before Pion sees them (`transport_p2p_webrtc_candidate.go`), the
trickled ones and the candidate lines of its offer or answer alike: the address
must be public unicast (§2.2.1) and not provider-local (§2.2.2): not in this
host's snapshot and not a service anycast address; a hostname candidate is
dropped. A same-network peer
(`ProvideMode_Network`, the user's own device) may offer any address, its LAN
included, so a user's devices still connect directly on their own network. The
extender's WebRTC carrier (`net_extender_webrtc.go`) applies the same check to
both sides: any client may dial an extender. Tests that build their own ICE
topology (loopback-only or an injected network) are exempt.

#### 2.2.4 Dials a remote client names

The device-hosted extender (`EXTENDER.md` G2) forwards a client's stream or
datagrams to a host name it allows (A5), the operator's own or one under its
wildcard, and the name resolves on the provider host, through that host's
resolver. No packet of the forward passes the policy, and the name can resolve
to a private or loopback address, to the host's own public address, or to
whatever a rebinding resolver returns. So the extender's dialers carry
`ProviderDialControl` (`ip_security_dial.go`) as their control: it judges the
address each socket is about to connect to, after resolution, and refuses one
that is not public unicast (§2.2.1) or is provider-local (§2.2.2) with a
`ProviderDialRefusedError` naming the reason (`not-public`, `provider-local`,
`provider-local-unknown`). It holds a provider-local guard for the check, so
with no provider policy live it reads the host's addresses first, and with no
successful read it refuses every otherwise public address. The synthetic speed
exception does not apply: a dial is never served in memory. The sdk installs it
on the stream forward, which the reverse proxy and the camouflage splice share,
and on the datagram relay. A dial the host supplies itself
(`DeviceLocalSettings.ProviderDialContextSettings`, a seam of headless test
harnesses) is the host's and is not checked.

### 2.3 Ingress pipeline (source)

Ingress mirrors only the static **drops**, evaluated on the *source* endpoint, and
does **not** run payload inspection:

1. **Network bypass** — `ProvideMode_Network` → **Allow**.
2. **Service refusal** — `ProvideMode_Service` → **Incident**, as on egress.
3. **CFAA layer** — `cfaa.inspect(srcIp, srcPort, proto, version) == cfaaDrop` →
   **Drop**; otherwise **Allow**. (Ingress does not distinguish `cfaaAllow` from
   `cfaaPass` — only the drops are enforced.)

### 2.4 Where it runs

The egress policy runs wherever the data plane hands user traffic to the public
internet:

- `RemoteUserNatProvider.ClientReceive` (`ip.go`) — the exit/provider forwarding a
  remote client's packets to the internet. **This is the DMCA-critical path**, and
  the only one with the provider-local guard (§2.2.2).
- `RemoteUserNatClient.SendPacket`, `RemoteUserNatMultiClient.SendPacket`
  (`ip.go`, `ip_remote_multi_client.go`) — a client emitting toward a provider.

#### 2.4.1 Client handling of a Drop

The policy allows a flow while it is inspecting (§4.1), so on the client the
first packets of a flow have already gone to a provider when the encrypted
heuristic drops it. `RemoteUserNatMultiClient.securityRoute` therefore:

- **Fails fast.** When the packet that decides `dropEncrypted` would move a
  provider-routed flow elsewhere, it is blocked and the app is told: a TCP reset
  (`deliverTcpPolicyReset`, as for SMTP rejects) or an ICMP port unreachable for
  UDP (`icmpUnreachableForPolicyReject`: v4 type 3 code 3, v6 type 1 code 4).
  This applies with the kill switch on or off: with it off, continuing the flow
  from the device's own address cannot work for TCP and misleads UDP. A flow the
  user already routes locally never reached a provider and is left alone.
- **Hints the destination.** The (address, port, transport) is kept in a bounded
  local cache (`PolicyHintTtl` 10 min, `PolicyHintMaxCount` 1024). Every later
  packet to it is handled as that drop from its first packet: routed locally when
  the local security bypass is on (kill switch off), so the app's retry works
  outside the tunnel as the bypass promises; blocked and rejected at once when it
  is off. An incident (BitTorrent, non-public destination) never creates a hint
  and is never routed locally.
- **Names the reason.** `BlockAction.Reason` is `security-encrypted`,
  `security-bittorrent`, `security-port`, `security-ip`, `security-smtp`,
  `security` (a custom policy), `blocker` or `override`, so the apps can label
  blocks by the safety rules and offer the existing route-local override.

- **Keeps refused ports and addresses inside the tunnel's rules.** With the
  local security bypass on, a flow the CFAA layer (§3) refuses takes the
  device's own route only when it is a program's own protocol on its TCP port
  below 1024 (`localRouteTcpPorts` in `ip_security_local_route.go`: SSH, FTP,
  plain IMAP and POP3, and the other system services, on refused and allowed
  addresses alike). Everything else the layer refuses is blocked and rejected to
  the app at once: every UDP and ICMP flow, TCP on any other port, DNS over TCP.
  A user's own rule decides after this, so an allow or a local route for the
  destination still routes it from the device. An allow that only extends from
  an associated destination (`ip_assoc.go`) does not: like a local route, it
  stays with the destination it matches. With the bypass off every refused flow
  is blocked, as before. TCP/25 has its own rule and never reaches this one
  (§3.1), and the encrypted heuristic's drops keep the hint's route above.

None of this changes what a provider accepts or sends anything off the device.

#### 2.4.2 Providers with older rules

A provider runs whatever connect it was built with, so it can drop a flow the
client's newer rules admit, and the client's fail fast never fires for it.
Providers identify their rules in `IpProviderDiagnostics`, sent to each source
on its first packet and after every block:

- **`security_policy_generation`** (`SecurityPolicyRulesGeneration`): a number
  connect raises with every reviewed change to the built-in rules (a detector,
  an exception, a hand-maintained exception table such as the Steam and
  Telegram snapshots, a default setting) and never lowers. It orders providers
  where `security_policy_hash` cannot: a digest has no order, and it differs
  between devices of one build because `MaxFlows` scales with memory. Absent or
  0 is unknown (a provider from before the field, or a custom policy). Adding a
  detector or an exception, or changing a default or a hand-maintained table,
  must raise it: raise `SecurityPolicyRulesGeneration`
  (`ip_provider_diagnostics.go`) and add the digest that the failing
  `TestSecurityPolicyRulesGenerationPin` prints under the new generation in
  `securityPolicyRulesPins` (`ip_provider_diagnostics_test.go`). The test pins
  the default settings (the provider-local guard's included) and the
  hand-maintained tables (the special-purpose registry tables of §2.2.1
  included); a change made only in detector code must be raised by hand.
  Generation 3 added the registry tables and the provider-local guard,
  generation 4 the guard's service anycast addresses, generation 5 the
  socket-time recheck, and generation 6 the guard's interface-prefix caps and
  its refusals as drops.
- **Feed-generated tables**, the CFAA blocklists (§3.3) and the Meta prefixes
  of the WhatsApp exception (§4.4.1a), are regenerated by every release build
  and identified only by `security_policy_hash`, which digests them. They are
  outside the generation and its pin, so a release's refresh needs no new
  generation and does not trip the pin in the release's own tests.
- **Block counters** for this source. The provider counts the client's
  outbound packets as its ingress (it runs `Reverse` of the client policy), so
  `block_ingress_*` are the client's packets its policy dropped.

When `block_ingress_packet_count` rises on a provider whose generation is older
than the client's own or unknown, the multi-client prefers current providers
for `ProviderPolicyPreferenceTtl` (5 min; each further block re-arms it):
`effectiveTier` demotes every provider that is not current by 2, so the app's
retry is placed on a provider with at least the client's rules when the window
has one. The counters do not name the dropped flow, so the preference covers
every new flow while it is armed; `MaxFlowsPerExit` still spills the overflow
to the other providers. A provider whose generation is at least the client's
own is never demoted, so the preference never ranks an older or unknown
generation above a newer one; a block by a current provider does not arm it.
With only older or unknown providers it changes nothing. It is local selection
state only.

**Why the Meta prefixes are a feed table, not a generation.** A provider's
Meta snapshot is as fresh as its release. On a provider built before Meta
registered a prefix, a WhatsApp flow to that prefix that the Noise detector
does not recognize (§4.4.2: a flow first seen mid-stream, or an opening that
differs from the public clients') is dropped after `EncryptedDecisionPackets`
payloads. A client on a newer release admits the flow, so its fail fast does
not fire, and because both report the same generation the preference does not
steer the app's retry away from that provider: the flow works through
providers whose release carries the prefix, and everywhere once providers
update. A client on an older release than the registration drops the flow
itself, fails it fast, and routes later flows to that destination locally
(bypass on) or blocks them (kill switch), as §2.4.1 describes for any rule it
lacks. The exposure is narrow:

- the Noise detector admits WhatsApp's opening on any address, so the snapshot
  only backs flows the detector does not recognize;
- WhatsApp's chat edge resolves into long-registered prefixes or outside
  AS32934 altogether. On 2026-10-05, from one vantage point, `g.whatsapp.net`
  and `web.whatsapp.com` resolved into 157.240.0.0/16 and 2a03:2880::/32
  (registered 2011 to 2015, and the generator refuses a snapshot without
  them), while `c.whatsapp.net` and `e1.whatsapp.net` resolved to Amazon
  Global Accelerator addresses (AS16509), where no Meta snapshot applies and
  only the detector helps;
- the registrations show the collapsed set changing on five days in the past
  twelve months, each a pair of /24s inside 57.141.0.0/16.

Raising the generation for each change would instead make every provider not
yet on that release older to the clients that are, until the fleet updates.
The preference arms on any rise of a client's dropped packets at such a
provider (the counters do not name the flow, and the CFAA tables differ
between releases), so every refresh would demote most of the fleet for every
new flow while the release rolls out, concentrating load on the few updated
providers to protect a backstop path. The refresh is also unattended (the
build commits only generated files), while the generation is a reviewed
statement that the rules changed.

### 2.5 Statistics

`SecurityPolicyStatsCollector` accumulates outcome counts. Egress uses
`AddDestination`, ingress `AddSource`. By default counts are keyed by `(version,
protocol, port)` only; `includeIp` additionally keys by IP. `Stats(reset)` returns
`map[SecurityPolicyResult]map[SecurityDestination]uint64` and optionally clears.

Egress decisions also record a **verdict reason** (`SecurityPolicyReason`,
`ip_security_reason.go`): the rule that decided the packet (`network`,
`not-public`, `provider-local`, `provider-local-unknown`, `cfaa-drop-ip`,
`cfaa-drop-port`, `cfaa-allow`, `bittorrent`, `drop-encrypted`, `inspecting`,
`allow-privileged`, `allow-gaming`, `allow-web-standard:<kind>`, `allow-rtp`,
`allow-http`, `allow-plaintext`, `allow-budget`, …). A provider's own
statistics tell a refusal of its host or links (`provider-local`) apart from a
non-public destination (`not-public`). `Reasons(reset)` returns
`map[SecurityPolicyReason]map[SecurityDestination]uint64`, reset independently of
`Stats`. Reason counts are **always keyed by `(version, protocol, port)` only**,
even when `includeIp` is set, share the result table's per-key cardinality bound,
and are local diagnostics: nothing about them is sent off the device.

`shared-address-space` is the one reason that can be counted without deciding
anything (§2.2 step 3): with the drop off, such a packet counts once under its
deciding reason, `not-public`, and once under this one, so the reasons of those
packets sum to twice their result count. Its count is the number of packets the
drop would refuse as a Drop in place of an Incident.

### 2.6 Files

| File | Hand-written? | Role |
|------|---------------|------|
| `ip_security.go`             | yes | Interface, results, egress/ingress/disable policies, the destination rules' place in the pipeline, stats. |
| `ip_security_public.go`      | yes | `isPublicUnicast`: the special-purpose registry tables (§2.2.1) and the synthetic speed exception. |
| `ip_security_local.go`       | yes | The provider-local guard (§2.2.2): its settings, the process-wide snapshot, its refresh loop, `SetProviderObservedAddresses`. |
| `ip_security_dial.go`        | yes | `ProviderDialControl`: the provider's destination rules on the sockets of a dial a remote client names (§2.2.4). |
| `ip_security_reason.go`      | yes | Verdict reasons recorded with the egress statistics. |
| `ip_security_cfaa.go`        | yes | CFAA detector: settings, verdicts, port policy, `cfaaBlockedIp4`/`cfaaBlockedIp6` range lookups. |
| `ip_security_local_route.go` | yes | Client only: which refused ports and addresses keep the local security bypass's local route (§2.4.1). |
| `ip_security_telegram.go`    | yes | Exact Telegram call-reflector endpoint/port exception. |
| `ip_security_gaming.go`      | yes | Provider-prefix + transport + documented-remote-port gaming exceptions. |
| `ip_security_messaging.go`   | yes | Meta-prefix + TCP + port 5222 WhatsApp exception, the backstop behind the WhatsApp Noise detector. |
| `ip_security_messaging_meta.go` | **generated** | Meta's AS32934 prefixes for the WhatsApp exception, from RADb, with input provenance. |
| `ip_security_cfaa_block.go`  | **generated** | Packed IPv4 + IPv6 blocked-range tables + source attribution. |
| `ip_security_dmca.go`        | yes | Per-flow DPI state machine, including BitTorrent signatures, RTP probation, and the encrypted heuristic. |
| `ip_security_webstandard.go` | yes | TLS/DTLS/QUIC/STUN/TURN/RTP/RTCP framing and header classifier. |
| `ip_security_appstandard.go` | yes | WireGuard/OpenVPN/RTMP/Levin/RakNet and WhatsApp Noise application-standard detectors. |
| `ip_security_appstandard_ethereum.go` | yes | Ethereum devp2p discovery v4 (keccak256 packet hash) and RLPx auth (length-exact, on-curve secp256k1 key) detectors. |
| `security/main.go`, `security/meta.go` | yes | Generator for the block tables and the Meta prefixes (`go generate ./...`). |
| `*_test.go`                  | yes | Behavior, invariant, cross-check, and zero-alloc tests. |

---

## 3. Layer 1 — CFAA static endpoint reputation

`cfaaDetector.inspect(ip, port, protocol, version)` returns a three-way verdict so
the caller can tell a definitive decision from "no opinion":

| Verdict     | Meaning                                                            | Egress effect    | Ingress effect |
|-------------|-------------------------------------------------------------------|------------------|----------------|
| `cfaaDrop`  | Blocked IP, or abused / privileged-non-whitelisted port           | Drop             | Drop           |
| `cfaaAllow` | Structured system protocol that must **not** be entropy-inspected | Allow (skip DPI) | Allow          |
| `cfaaPass`  | No static verdict                                                 | Hand to DPI      | Allow          |

`cfaaAllow` exists so plaintext/structured protocols (NTP, IKE, plain DNS), plus
explicit endpoint exceptions such as Telegram call reflectors, are never handed to
the DMCA encrypted-payload heuristic. When `CfaaSecurityPolicySettings.Enabled` is
false, `inspect` always returns `cfaaPass`.

### 3.1 Decision procedure

1. Detector disabled → `cfaaPass`.
2. **IP reputation takes precedence over the port policy.** If the address is in the
   blocked-range table (§3.3) → `cfaaDrop` — IPv4 via `cfaaBlockedIp4`, IPv6 via
   `cfaaBlockedIp6`, each a binary search over its packed range table.
3. ICMP → `cfaaAllow`. It has no ports, so the port policy does not apply (only
   echo is parsed, `ICMP.md`); the blocklist check in step 2 has already run.
4. If `AllowTelegramCalls` is enabled and the endpoint is one of Telegram's
   published call-reflector IPv4 addresses on TCP or UDP 596–599, or the exact
   official protocol-v12 fallback at `91.108.9.38:595/TCP` → `cfaaAllow`.
5. Otherwise apply the port policy:

| Port(s)                                | Protocol | Verdict     | Rationale |
|----------------------------------------|----------|-------------|-----------|
| 6881–6889, 6969, 1337, 9337, 2710      | any      | `cfaaDrop`  | BitTorrent and unofficial BitTorrent-related ports |
| 123, 500, 4500                         | any      | `cfaaAllow` | NTP, IKE / NAT-T (wifi calling) — see Apple HT103229; high-entropy IKE must not be entropy-dropped |
| 53                                     | UDP      | `cfaaAllow` | plain DNS — structured, low-entropy (FIXME: upgrade to DoH inline) |
| 53                                     | TCP      | `cfaaDrop`  | DNS-over-TCP not whitelisted |
| 595                                    | TCP      | `cfaaAllow` | only for Telegram's exact `91.108.9.38` protocol-v12 fallback |
| 596–599                                | TCP/UDP  | `cfaaAllow` | only for exact published Telegram call-reflector IPv4s; all other hosts retain the privileged-port drop |
| 443, 853, 465, 993, 995                | any      | `cfaaPass`  | HTTPS/QUIC, DoT, secure email → DPI's privileged-port rule (§4.0): stateless BitTorrent signatures → Incident, anything else Allow |
| 587                                    | TCP      | `cfaaPass`  | SMTP submission → DPI's privileged-port rule (§4.0), as for 465; the SMTP guard (below) runs first and holds the flow to STARTTLS and TLS |
| 587                                    | UDP      | `cfaaDrop`  | not SMTP |
| 2465, 2525, 2587, 3535                 | TCP      | `cfaaPass`  | alternate SMTP submission, as any port ≥ 1024 → DPI; the SMTP guard (below) runs first and holds each to the rules of 465 (2465) or 587 (2525, 2587, 3535) |
| 80                                     | TCP      | `cfaaPass`  | HTTP → DPI (catches HTTP-tracker announces; plaintext web passes; FIXME upgrade to HTTPS inline) |
| 80                                     | UDP      | `cfaaDrop`  | not HTTP |
| < 1024 (any other privileged port)     | any      | `cfaaDrop`  | e.g. 22 (SSH), 179 (BGP) — insecure low ports stay blocked |
| ≥ 1024 (any other user/ephemeral port) | any      | `cfaaPass`  | handed to DPI on egress |

> **Behavior note.** The `cfaaPass` set for `≥ 1024` replaces an older blanket drop
> of ports `≥ 11000`. Legitimate plaintext / web-standard high-port traffic (games,
> WebRTC, QUIC/HTTP-3) now passes (and is then judged by DPI on its payload), while
> BitTorrent and sketchy-encrypted non-web traffic on those ports is still dropped.

**The SMTP guard.** `ip_smtp_policy.go` runs before this policy on the client
egress paths (`RemoteUserNatClient.SendPacket`, `RemoteUserNatMultiClient.SendPacket`)
and, for 465 and 587 and their alternates, again on the provider
(`RemoteUserNatProvider.ClientReceive`).
TCP/25 goes out over the device's own connection with the kill switch on or off
(a block rule or the blocker can still stop it), so it never reaches a provider;
a provider that is sent TCP/25 drops it here as a privileged port. TCP/465 must
open with a TLS ClientHello. TCP/587 may carry only `EHLO`, `HELO`, `QUIT` and
`STARTTLS` (2 KiB at most) until `STARTTLS`, and then a TLS ClientHello. A
segment that breaks these rules is dropped and the connection is reset.

Mail services also offer submission on alternate ports for networks that
block 465 and 587, and each alternate takes the rules of the standard port it
stands in for (owner decisions, 2026-12-18; `smtpStandardPort`): TCP/2525,
which most mail services offer, TCP/2587, and TCP/3535, which some hosting
mail relays offer, follow 587's rules, and TCP/2465 follows 465's (Amazon SES
documents 2587 and 2465). They count toward the
same mail connection limit below. Tests:
`TestSmtpAlternateSubmissionPortsTakeTheirStandardPortsEncryptionRule`,
`TestMultiClientRejectsPlaintextOnAlternateSubmissionPortsBeforeCFAA`,
`TestProviderRefusesPlaintextMailOnAlternateSubmissionPorts`.

**Mail connection limit.** Mail through providers is for people's own mail
apps, not bulk sending (owner decision, 2026-12-17, after a provider's hosting
company warned it for bulk mail: 349 and then 2,491 mail connections an hour,
to 114 and 569 mail servers). The SMTP guard counts each connection to TCP/465
or 587 or one of their alternates (2465, 2525, 2587, 3535), toward one count, a SYN
that opens a flow (a retransmitted SYN is the same connection),
and allows at most 60 in any rolling hour (`SmtpGuardSettings`
`MaxOwnerConnectionCount` and `OwnerConnectionWindow`, the same for everyone):
on the device for all its providers together, and on each provider again for
each remote client (the authenticated source), which is all a provider can see
and holds against a modified client. The device's guard runs before routing,
as its encryption rule does, so a mail connection a block rule routes
locally counts toward the device's limit too. Past the limit the connection is reset at
once (block action `security-smtp`, log `smtp connection limit`) and the app
retries later. A refused connection is not counted, so retrying does not
lengthen the wait; the client may connect again once its oldest connection in
the window is an hour old. A client's count outlives its disconnects and
reconnects. A provider keeps the times of at most 1,024 clients
(`MaxConnectionOwnerCount`, charged to its memory budget): with the table full
a new client's mail connection is refused, never another client's times
dropped. TCP/25 stays outside the limit because it never reaches a provider.

Why 60: a mail app opens one submission connection per message it sends, two
when IPv4 and IPv6 race on a slow path, and a few more to set up an account or
to retry. A busy office worker sends a few dozen messages a day, and the
mailboxes people send from cap a day's sending well below bulk volumes (Gmail
about 500 recipients, iCloud Mail 1,000 messages), so even a whole day's mail
sent within one hour stays under 60. The bulk mail above was 6 and 40 times
the limit. Tests: `TestSmtpGuardLimitsEachOwnersMailConnectionsPerHour`,
`TestProviderLimitsEachClientsMailConnectionsPerHour`,
`TestMultiClientLimitsTheDevicesMailConnectionsPerHour`, and for the
alternates' share of the one count
`TestSmtpAlternateSubmissionPortsShareTheMailConnectionLimit`,
`TestProviderCountsAlternateSubmissionPortsTowardEachClientsMailLimit`,
`TestMultiClientCountsAlternateSubmissionPortsTowardTheDevicesMailLimit`.

**Providers may refuse mail ports.** A provider may block outbound TCP 465 and
587, their alternates 2465, 2525, 2587 and 3535 (and 25, which never leaves a
provider anyway) on its own host with no
effect on its SN25 score, eligibility, quality pools or payout: no probe,
check or score input dials a mail port (checked 2026-12-17). The quality and
egress URL probes, the validator's trails and the extender probe use HTTPS on
443 (and HTTP/3 on UDP 443), and the probe tunnel's DNS is DoH on 443. The
server refuses a probe destination, or a redirect, on any port but 443
(server `TestProbeDestinationsNeverUseMailPorts`,
`TestProviderUrlProbeNeverDialsMailPorts`). Nothing a client notices about a
provider's refused dials reaches the server. Inside a client, a mail
connection the provider's host rejects with a TCP reset fails at once (the
provider's dial-failure signal; a silent drop is inferred only after a wait),
the multi client tries another exit for that connection, and the refusal is
remembered for that destination only; one connection that succeeds through the
provider clears its strikes. The provider docs give the firewall
rules.

The exhaustive, authoritative port→verdict table is `TestCfaaPortClassification`.

The Telegram exception is intentionally separate from the generic port table in
`ip_security_telegram.go`. Its compact ranges are an exact snapshot of
`https://core.telegram.org/getReflectorList` (154 IPv4 addresses / 616 endpoint
pairs as verified 2026-09-01), not Telegram's broader service networks. The
separate `91.108.9.38:595/TCP` entry is the protocol-v12 fallback in the current
official Telegram-iOS `OngoingCallContext`. The IP reputation check runs first
and therefore still wins over this exception. Set `AllowTelegramCalls=false` to
restore the ordinary privileged-port drop.

### 3.2 The blocklist: feeds, classes, attribution

The IPv4 blocklist aggregates public threat-intelligence feeds. For an egress
**destination** filter, the C2 / malware / hijacked-netblock class carries the
strongest signal; attacker-source lists are kept for breadth.

| Feed | Class | Format | License / attribution |
|------|-------|--------|-----------------------|
| The Spamhaus DROP list | hijacked/criminal netblocks | CIDR | Free; **credit + © + date retained** in the generated header |
| The Spamhaus DROPv6 list | hijacked/criminal IPv6 netblocks | CIDR (IPv6) | Free; © The Spamhaus Project |
| FireHOL level1 | composite (dshield + feodo + fullbogons + spamhaus_drop) | CIDR | Free (per-source terms) |
| abuse.ch ThreatFox | active malware C2 | CSV | CC0 |
| abuse.ch Feodo Tracker | botnet C2 | host | CC0 |
| stamparm/ipsum (level ≥ 3) | 30+ feed aggregate, confidence-thresholded | host | Unlicense |
| AlienVault OTX, Binary Defense, Blocklist.de, CINS Army, BruteForceBlocker, CruzIt, NiX Spam, Emerging Threats | attacker source / compromised / spam | host | public |
| abuse.ch SSLBL, darklist.de | (C2 SSL / attacker source) | host | **dead** — empty since early 2025; kept (deprecated) so the generator reports emptiness instead of silently shipping nothing |

Feed selection originally derives from `github.com/Naunter/BT_BlockLists`.

> Licensing: this is *factual IP data fetched at build time* from public feeds, not
> ported code, so it does not implicate clean-room concerns. The only binding
> obligation is preserving the Spamhaus DROP credit line, which the generator
> captures verbatim from the live feed into the output header.

### 3.3 Generation, representation, and lookup

`security/main.go` (run via `go generate ./...`) produces — and **only** ever
writes — the generated data files `ip_security_cfaa_block.go` and
`ip_security_messaging_meta.go` (the Meta prefixes, at the end of this
section). Both are validated before either is written. For the block tables:

1. **Fetch** feeds concurrently (descriptive custom UA, retries).
2. **Parse** — strip `#`/`;` comments; host IPs and CIDRs (IPv4 **and** IPv6) from
   line feeds, the IP column (minus `:port`) from CSV feeds; **octet-validated** via
   `net/netip`; **CIDR preserved** as a `[lo,hi]` range; reject any prefix broader
   than `/8` (IPv4) or `/16` (IPv6).
3. **Per-feed sanity** — each active feed has a min-count floor, and an
   IPv6-specific feed may additionally require an IPv6 entry floor. Any fetch error
   or below-floor active result is excluded from aggregation, and normal generation
   **aborts** without writing (protection never silently shrinks). `-allow-stale`
   permits a diagnostic reduced-data emission with an explicit disposition, but
   it is forbidden for release generation. A deprecated feed may be accepted
   empty only after a successful fetch; its fetch failures abort normally and
   remain visibly unavailable in diagnostic output.
4. **Merge** into a minimal sorted, pairwise-disjoint range set (overlapping and
   adjacent ranges coalesced).
5. **Subtract reserved space and the exempt addresses** — non-global IPv4
   (RFC 6890: `0/8, 10/8, 100.64/10, 127/8, 169.254/16, 172.16/12, 192.0.0/24,
   192.0.2/24, 192.88.99/24, 192.168/16, 198.18/15, 198.51.100/24, 203.0.113/24,
   224/4, 240/4`) and non-global IPv6
   (`::/8, 64:ff9b::/96, 100::/64, 2001:db8::/32, 2002::/16, fc00::/7, fe80::/10,
   ff00::/8`). The egress path already refuses these before the table; clipping also
   strips the large reserved blocks feeds (e.g. FireHOL fullbogons) sometimes include.
   The same step subtracts what the table must never hold, because the check runs
   before the port policy and the endpoint exceptions and sees only an address:
   - `CfaaReputationExemptAddrs`, single addresses: Telegram's published call
     endpoints and the resolvers;
   - `CfaaReputationExemptPrefixes`, whole ranges: the front addresses of delivery
     networks that share one address among many unrelated sites, as the network
     publishes them (Cloudflare, https://www.cloudflare.com/ips/). A feed lists such
     an address for one site behind it; an entry would refuse all of them.

   A listed block that crosses an exempt range keeps what lies outside it. Exempt
   addresses still get the port policy (§3.1) and payload inspection (§4). These two
   sets only shape the generated table, so a change to them comes with a regenerated
   table, which `security_policy_hash` identifies, and no new generation (§2.4.2).
6. **Aggregate sanity** — fail under `-min-ranges` (default 10k IPv4 ranges),
   under `-min-ranges6` (default 100 IPv6 ranges), or over `-max-coverage`
   (default 64M IPv4 addresses; poison guard).
7. **Emit** packed data, deterministic input provenance v1, and `gofmt`.

Each provenance record is emitted in declared feed order and contains the feed
name and exact URL, `content_sha256` and `content_bytes` for the decoded response
body before parser normalization (Go may transparently decompress HTTP responses),
the format-specific parsed counts, and a deterministic disposition. It contains
no fetch timestamp, response headers, or raw content. Dispositions are
`accepted_block`, `accepted_allow`, `accepted_deprecated`,
`skipped_below_min_count`, and `unavailable`.
Active feeds always require positive content bytes; a successfully fetched empty
deprecated feed is the sole accepted zero-byte case.

For release review, every configured feed must have exactly one record: each
nondeprecated security feed must be `accepted_block` with parsed IPv4-plus-IPv6
entries at or above its configured floor, and each deprecated feed must be
`accepted_deprecated`. No `skipped_below_min_count` or `unavailable` record is
releaseable. The hermetic generator tests enforce this contract against the
checked-in generated file. Release generation must never use `-allow-stale`.
Provenance hashes identify parser inputs, but this repository does not archive
or redistribute raw feed bodies; the checked-in generated tables plus the exact
Connect source hash in `release.lock` are the deployable authority.

A guard refuses to overwrite any file lacking a `DO NOT EDIT` marker, so the
generator can never clobber a hand-written source file.

**Representation.** The table is four constants — one `Count`/`Data` pair per family:

```go
const cfaaBlockedPrefixCount  = 64131
const cfaaBlockedPrefixData    = "\x01\x00\x9a\xb7\x01\x00\x9a\xb7" + ... // 8 bytes/record
const cfaaBlockedPrefix6Count = 214
const cfaaBlockedPrefix6Data  = "..."                                    // 32 bytes/record
```

Each `…Data` string holds `…Count` records, sorted ascending and pairwise disjoint —
IPv4 records are 8 bytes (big-endian `uint32` lo, then hi); IPv6 records are 32 bytes
(16-byte big-endian lo, then hi). Being string constants they live in the binary's
**read-only data segment**: package initialization performs **zero heap allocation**
and zero per-entry work. (Counts are illustrative — they drift with each regeneration.)

**Lookup.** `cfaaBlockedIp4(ip uint32)` and `cfaaBlockedIp6(ip [16]byte)`
(hand-written in `ip_security_cfaa.go`) binary-search the records **in place**,
decoding each record per probe via integer shifts — no allocation. The search finds
the first record whose lo exceeds the address; only the predecessor can contain it,
so it checks `addr <= hi` of that one record (~`log2(n)` comparisons over
cache-resident data). The IPv6 search (`cfaaSearch6`) compares 128-bit values as two
`uint64` halves.

> **Why ranges + binary search, not a map or trie.** The query is boolean
> membership, not longest-prefix-*value* lookup or live updates. Sorted merged
> ranges are the simplest structure that answers it, are naturally zero-allocation
> as static data, and are cache-friendly. The old `map[[4]byte]bool` could not
> represent CIDR at all and built itself with thousands of init-time `mapassign`
> allocations; a DIR-24-8 table needs ~16 MB; a Patricia/critbit trie adds
> pointer-chasing for no benefit here.

**Meta prefixes (`security/meta.go`).** The same run refreshes the Meta
prefix snapshot of the WhatsApp exception (§4.4.1a), so it does not go stale
between hand edits. Every release build runs it with `CONNECT_IP_UPDATE`
(build `all/run.sh`) and commits the result with the block tables.

1. **Fetch** the route and route6 objects for origin AS32934 from RADb, the
   registry Meta documents for its address space, and the source the snapshot
   always cited: `whois -h whois.radb.net -- '-i origin AS32934'`, over TCP 43,
   retried, bounded to 16 MiB, and rejected when it ends inside an object.
2. **Keep** only the objects Meta maintains itself: source `RADB` with mnt-by
   `MAINT-AS32934`, and source `RIPE` with mnt-by `fb-neteng`,
   `facebook-neteng` or `meta-mnt`; origin exactly AS32934; a canonical prefix
   of the object's family. Third-party registrations (an ISP-hosted cache),
   another registry's copy and RADb's RPKI-to-IRR conversions are left out.
3. **Collapse** the unique registrations to the fewest covering prefixes,
   sorted IPv4 then IPv6. The output depends only on the set of Meta's
   registrations, never on the order or the volatile attributes of the answer,
   so an unchanged registry rewrites the file byte for byte.
4. **Sanity** (calibrated 2026-10-05 against 433 IPv4 and 648 IPv6
   registrations collapsing to 23 and 5 prefixes and 531,968 IPv4
   addresses). A shrink aborts: under 200 IPv4 or 300 IPv6 registrations,
   12 IPv4 or 3 IPv6 prefixes, 200,000 IPv4 addresses, or an anchor no longer
   covered (31.13.64.0/18, 157.240.0.0/16 and 2a03:2880::/32, where
   WhatsApp's chat edge resolves). Growth past what a corrupted or poisoned
   answer would give aborts too: a registration broader than a /12 or a /24,
   or coverage over 4,194,304 IPv4 addresses or 1,048,576 IPv6 /48s.
5. **Emit** `var metaNetworkPrefixes` with one provenance v1 record: the
   server and query, the unique registrations per family and the SHA-256 of
   their sorted list, and the prefix counts (`disposition=accepted_allow`).

A failed check aborts before either file is written; `-allow-stale` keeps the
existing Meta file instead (diagnostic only, as above). The hermetic test
`TestCheckedInMetaSnapshot` requires the checked-in file to be exactly what the
generator writes for its own provenance and to meet the live bounds.

Regenerate: `go generate ./...` (or `cd security && go run .`). Flags: `-out`,
`-meta-out`, `-timeout`, `-allow-stale` (diagnostic only; forbidden for
release), `-max-coverage`, `-min-ranges`, `-min-ranges6`, `-max-bytes`,
`-force`.

---

## 4. Layer 2 — DMCA stateful deep-packet inspection

Reached only when the CFAA layer returns `cfaaPass`. The detector keeps a small
per-flow (5-tuple) state object and advances it one packet at a time until a
**terminal verdict**, evaluated on the **outbound** direction.

### 4.0 Privileged destination ports

A destination port below 1024 that the CFAA layer passes (443, 853, 465, 587/tcp,
993, 995, 80/tcp) is a **trusted service port**: no flow state is created and the
encrypted heuristic does not run, so non-TLS encrypted services there (Telegram
MTProto, OpenVPN/TCP, Noise messengers on 443) are allowed. A peer can still
listen on such a port, so when `InspectPrivilegedSignatures` is set (default) the
**stateless BitTorrent signatures (§4.3) run on every payload** and a match is
`bittorrent` → **Incident**. TLS (`0x16`/`0x17`), QUIC and ordinary HTTP fail each
signature's first comparison. The entropy heuristic deliberately never runs on
these ports (that would break apps that work today; IPSECURITY-UPDATE4 §10.8).

### 4.1 Design principles

1. **Whitelist positive standards/endpoints; drop sketchy unidentified encrypted
   traffic.** Traffic positively identified as TLS, DTLS, QUIC, STUN/TURN, RTP,
   RTCP, or an exact provider-scoped gaming endpoint is allowed. Traffic that
   looks fully encrypted but matches neither is dropped. Plaintext that is not a
   BitTorrent signature is allowed.
2. **Allow until decided.** Packets pass while a flow is still being inspected;
   enforcement begins only at a terminal verdict. This bounds inspection cost and
   accepts a small bounded leak rather than buffering.
3. **Clean-room from public specs.** Every signature/constant derives from published
   protocol definitions (BitTorrent BEPs; TLS/DTLS/QUIC/STUN RFCs), never a
   third-party implementation. Byte signatures are non-copyrightable protocol facts.
   WhatsApp publishes no wire format: its opening bytes are protocol facts read
   from public interoperable clients (§5), and no client code is incorporated.
4. **Egress only.**

### 4.2 State machine

Internal verdicts and their mapping (default settings):

| Internal verdict | Meaning | Maps to |
|------------------|---------|---------|
| `inspecting`     | Not yet decided | Allow (packet passes) |
| `bittorrent`     | Positive plaintext BitTorrent signature | **Incident** |
| `dropEncrypted`  | Looks fully encrypted and is not a sanctioned standard/endpoint | **Drop** |
| `allow`          | Sanctioned standard/endpoint, plaintext-unknown, or budget exhausted | Allow |

`LogOnly` forces every verdict to Allow (still recorded);
`ReportBittorrentIncident=false` turns a BitTorrent verdict into a silent Drop.

On the **first** observation: TCP `sawFlowStart = (SYN present)`; UDP
`sawFlowStart = true`. Then per packet:

1. Empty payload (SYN / pure ACK): no signal; remain `inspecting`.
2. Else increment `inspectedPackets`, examine up to `MaxInspectionPayload` leading
   bytes:
   - BitTorrent signature (§4.3) → terminal `bittorrent`;
   - provider-scoped gaming endpoint (§4.4.1) → terminal `allow`;
   - flow already allowed by an application standard (§4.4.2) → `allow`, and
     terminal `allow` once the budget is spent (the BitTorrent check above keeps
     running until then);
   - whitelisted stateless standard (§4.4) → terminal `allow`;
   - single-packet application standard (§4.4.2), matched over the complete
     payload → `allow`, unless the bytes after its header carry any BitTorrent
     signature → terminal `bittorrent`;
   - a pending two-packet application candidate confirmed → `allow`; a WhatsApp
     stream prefix that continues in the next segment stays pending; a failed
     candidate is judged normally below;
   - a packet that opens a two-packet application candidate, or starts a
     WhatsApp stream prefix that continues in later segments → consumes budget,
     is **not** counted as encrypted, remain `inspecting`;
   - provider-scoped messaging endpoint (§4.4.1a), the backstop behind the
     WhatsApp Noise detector → `allow`, terminal once the budget is spent (the
     BitTorrent check above keeps running until then);
   - structurally valid RTP/SRTP → keep up to two SSRC candidates; two coherent
     observations → terminal `allow`;
   - looks encrypted (§4.5) → increment `encryptedPackets`;
   - else if `>= MinEncryptedPayload` → mark `sawPlaintext`;
   - else (too short) → inconclusive, only consumes budget.
3. Terminal when: `sawPlaintext` → `allow`; or `DropUnsanctionedEncrypted` &&
   `sawFlowStart` && `encryptedPackets >= EncryptedDecisionPackets` →
   `dropEncrypted`; or `inspectedPackets >= InspectionPacketBudget` → `allow` (gave
   up). Otherwise remain `inspecting`.

Once terminal, the verdict is cached; subsequent packets take a lock-free fast path.

**Why `sawFlowStart` gates the encrypted drop.** The heuristic is only meaningful if
the detector saw the flow from the beginning (so it could observe a plaintext
handshake). A TCP flow joined mid-stream (e.g. after a hot reload) is all encrypted
application data and would falsely look unsanctioned; gating on `sawFlowStart`
prevents that for TCP. UDP has no equivalent signal (see §4.7).

### 4.3 BitTorrent signatures (→ Incident)

Position-anchored in the first payload-bearing packet/datagram; provenance is the
BitTorrent BEPs.

| Sub-protocol | L4 | Signature | Source |
|--------------|----|-----------|--------|
| Peer-wire handshake | TCP | First 20 bytes: `0x13` + `"BitTorrent protocol"` | BEP 3 |
| HTTP tracker | TCP | `GET` line with `info_hash=` and (`/announce` or `/scrape`) | BEP 3 |
| Mainline DHT (KRPC) | UDP | Bencoded `d1:ad2:id20:` / `d1:rd2:id20:`, or a `d`-dict with `1:y1:{q,r,e}` and a `1:t` key | BEP 5 |
| UDP tracker connect | UDP | 8-byte magic `00 00 04 17 27 10 19 80` then 32-bit action == 0 | BEP 15 |
| µTP carrying a handshake | UDP | v1 µTP header (first byte `(type<<4)\|1`, type ≤ 4, ext ≤ 2) whose payload at offset 20 begins with the peer-wire handshake | BEP 29 |

Bare µTP is only a weak structural hint (~2% of random datagrams match) and is **not**
a drop trigger by itself; encrypted µTP (MSE/PE) is left to the encrypted heuristic.
LSD (BEP 14) is org-local multicast and never traverses an exit node (rejected by the
public-unicast rule).

### 4.4 Whitelisted web and communication standards (→ Allow)

A flow positively identified as one of these is allowed terminally and never
re-inspected, so later high-entropy application-data packets are not mistaken for an
unsanctioned encrypted flow.

| Protocol | L4 | Signature | Source |
|----------|----|-----------|--------|
| TLS | TCP | Record `0x16`, version `0x03 0x0X`, first handshake byte `0x01` (ClientHello) | RFC 8446 / 5246 |
| DTLS | UDP | Record `0x16`, version `0xFE 0xFF`/`0xFE 0xFD`, handshake byte at offset 13 `0x01` | RFC 6347 / 9147 |
| QUIC | UDP | Long-header + fixed bit (`byte0 & 0xC0 == 0xC0`), recognized version (v1, v2, version-negotiation, greasing, IETF drafts) | RFC 9000 / 9369 |
| STUN / TURN control | UDP/TCP | RFC 7983 first byte 0–3, aligned and exact declared length, magic cookie `0x2112A442` | RFC 8489 / 7983 |
| TURN ChannelData | UDP/TCP | Channel `0x4000–0x4fff`; exact declared data length, optional UDP alignment padding / required TCP padding | RFC 8656 / 7983 |
| RTCP | UDP | Version 2, packet type 192–223, exact compound/reduced-size lengths, type-specific minima, final-packet-only padding | RFC 3550 / 7983 |
| RTP / SRTP | UDP | Version 2 and complete CSRC/extension header; then two packets with the same SSRC/payload type and coherent sequence/timestamp movement | RFC 3550 / 7983 |

The framing and header matchers live in `webStandardDetector`
(`ip_security_webstandard.go`), with RTP probation held in `dmcaFlowState` because
RFC 7983's RTP byte range alone covers one quarter of possible first-byte values.
Two candidate slots permit initial audio/video interleaving; duplicates and
out-of-order packets are ignored, while implausible forward gaps reset probation.
`WebStandardSettings` exposes `Tls`, `Dtls`, `Quic`, `Stun`, `Turn`, `Rtp`, and
`Rtcp` toggles, all enabled by default. **Adding another legitimate encrypted
protocol means adding a positive detector here**, not loosening the entropy heuristic.

#### 4.4.2 Application standards (→ Allow)

`ip_security_appstandard.go` positively recognizes non-web protocols whose
payloads look fully encrypted. Each is a fixed-format header or a cross-packet
invariant from a public specification:

| Protocol | L4 | Rule | Source |
|----------|----|------|--------|
| WireGuard | UDP | 148-byte initiation (`01 00 00 00`) opens; a transport datagram (`04 00 00 00`, ≥ 32 bytes, length ≡ 0 mod 16) confirms. Mid-stream: two transport datagrams with the same receiver index and a little-endian counter increasing by 1..2^20-1 | WireGuard whitepaper §5.4.2, §5.4.6 |
| OpenVPN | UDP, TCP (2-byte length prefix) | hard reset from the client (opcode 7 or 10, key id 0, ≥ 14 bytes) opens; a control/ack/reset packet (opcode 4, 5, 7, 10, 11) repeating the 8-byte session id confirms. Mid-stream: two `P_DATA_V2` (opcode 9) packets with the same key id and 24-bit peer id | OpenVPN protocol (`ssl_pkt.h`) |
| RTMP | TCP, first payload | `03`, 4-byte time, 4-byte zero word (the digest variant is not matched) | Adobe RTMP 1.0 §5.2 |
| Levin | TCP, first payload | signature `01 21 01 01 01 01 01 01`, `protocol_version == 1` (LE u32 at 29), body length ≤ 100,000,000 | Monero `levin_base.h` |
| RakNet | UDP | open connection request 1/2 (`05`/`07`) with the 16-byte offline magic at offset 1, or unconnected ping (`01`) with it at offset 9 | RakNet `MessageIdentifiers.h`, `RakPeer.cpp` |
| Ethereum discovery v4 | UDP, any packet while inspecting | `hash ‖ signature (65) ‖ packet-type ‖ packet-data`, 99–1280 bytes, type 1–6, data a canonical RLP list that fits; then `hash == keccak256(signature ‖ packet-type ‖ packet-data)` over the complete packet | devp2p `discv4.md` (Wire Protocol) |
| Ethereum RLPx | TCP, first payload | the whole segment is the initiator's auth: EIP-8 `auth-size (BE u16) == len − 2`, `auth-size ≥ 282` (ECIES overhead 113 + the minimal RLP auth body 169), then `04 ‖ x ‖ y` an uncompressed secp256k1 point (`x, y < p`, `y² = x³ + 7 mod p`); or the pre-EIP-8 auth, exactly 307 bytes starting with such a point | devp2p `rlpx.md` (Initial Handshake, ECIES), EIP-8, SEC 2 (secp256k1) |
| WhatsApp Noise | TCP 5222 and 443, from the first payload, in one or more segments | optional edge prefix `45 44 00 01` (`ED`, 0, 1) + routing info length (BE u24, ≤ 1024) + routing info; header `57 41` (`WA`) + two version bytes, each < 16; then the first Noise frame: length (BE u24, 36–65,536), `12` (HandshakeMessage.clientHello), its length as a canonical varint with `1 + varint size + length == frame length`, `0a 20` (ClientHello.ephemeral, 32 bytes) and the complete key. The frame may continue past the segment, and the verdict does not depend on where segments end | whatsmeow `socket` (`WAConnHeader`, `SendFrame`), `handshake.go`, `proto/waWa6`; Baileys `noise-handler.ts`, `Defaults`, `socket.ts`; yowsup noise layer; consonance `handshake.py` and `wa20`; nDPI `whatsapp.c` |

Rules: they run after the BitTorrent signatures, the gaming exception and the web
standards, and before the messaging exception (§4.4.1a); an allowed flow keeps
checking the BitTorrent signatures until its inspection budget is spent, and a
single-packet match whose remaining bytes carry a BitTorrent signature is
`bittorrent`. A two-packet opener is not counted as encrypted, so a random
BitTorrent flow whose first blob happens to match an opener (≈ 2^-32 per flow) is
dropped one packet later; repeated openers end at the budget.
`AppStandardSettings` (`Dmca.App`) has `Enabled`, `WireGuard`, `OpenVpn`, `Rtmp`,
`Levin`, `RakNet`, `EthereumDiscv4`, `EthereumRlpx`, `WhatsApp`, all on by default;
nil disables them.

**WhatsApp.** The chat transport is Noise Pipes (Meta's encryption whitepaper:
Curve25519, AES-GCM, SHA256). The public web clients write the header `WA 6 3`
(whatsmeow `WAMagicValue` 6 and `token.DictVersion` 3; Baileys `NOISE_WA_HEADER`),
use it as the prologue of `Noise_XX_25519_AESGCM_SHA256` and send it with the first
frame in one write: `57 41 06 03 00 00 24 12 22 0a 20` + the 32-byte key is their
whole opening. The mobile protocol, as yowsup and consonance implement it, adds the
edge prefix, uses the header `WA 4 0`, writes the edge header, the routing info and
the header separately, and opens with a Noise IK hello (ephemeral, encrypted
static key and payload) whose protobuf field numbers equal whatsmeow's.
nDPI matches the edge prefix with a 2- or 4-byte routing info starting `08`. The
detector therefore keeps a small parser state across the flow's first segments (no
payload bytes are held), accepts any version byte below 16, and lets the hello
frame span segments. A pending prefix is not counted as encrypted while its bytes
keep the structure; leaving it (or a retransmitted or reordered segment inside it)
fails the parse and the flow is judged as without the detector. The match is
structural: false-match odds for random bytes are 2^-16 (`WA`) × 2^-8 (versions)
× ≈ 2^-8 (frame length range) × 2^-8 (`12`) × ≤ 2^-8 (the two lengths agree) ×
2^-16 (`0a 20`) ≤ 2^-64. A plain peer-wire handshake can never match (it starts
with `13`), and MSE/PE's random `Ya` matches only as random bytes do. A modified
client can forge the opening (the accepted disguise class, §4.8). Port 443 is a
privileged port admitted before any flow state exists (§4.0), so on today's policy
the detector decides 5222 flows.

**Ethereum and the fan-out threat model.** Ethereum nodes talk to many peers on
user ports with payloads random from byte 0 — the flow-level profile of
encrypted BitTorrent. They are admitted per flow only by a cryptographic
invariant the flow itself carries, never by port, fan-out or entropy:

| Detector | Random payload | MSE/PE (`Ya` 96 + `PadA` 0–512) | Plain peer wire / tracker | µTP, DHT, UDP tracker |
|----------|----------------|---------------------------------|---------------------------|------------------------|
| discovery v4 | ≤ 2^-256 (keccak), and the hash only runs for the ≈ 1 in 200 datagrams that pass the structural checks | TCP: never (UDP only). Over µTP it is a UDP datagram: ≤ 2^-256 | never (TCP) | first bytes are fixed (`(type<<4)\|1`, `d1:`, the tracker magic) and would have to equal a keccak256 output: ≤ 2^-256; the signatures run first anyway |
| RLPx EIP-8 | 2^-16 (size) × 2^-8 (`04`) × ≈ 2^-255 (on curve) ≈ 2^-279 | same as random; the 148-byte and every length < 284 can never match | never: `13 42` declares 4,930 bytes and byte 2 is `i`; the signatures run first | never (UDP) |
| RLPx pre-EIP-8 | only at exactly 307 bytes: 2^-8 × ≈ 2^-255 | only `PadA = 211`: ≈ 2^-263 | never | never (UDP) |

A modified client can forge either invariant (compute a keccak, use a real
curve point), which is the accepted disguise class (§4.8); a stock BitTorrent
client cannot. The responder's ack/pong is ingress and is not inspected, so no
reverse-direction confirmation is used — none is needed at these
probabilities. **Discovery v5 is not detectable**: its header is AES-CTR
masked with the first 16 bytes of the *destination* node id, which the exit
never sees, so a v5 packet is indistinguishable from random; it shares the v4
socket, so a v5 datagram before any v4 packet on the same 5-tuple counts toward
the heuristic (a v4 packet while still inspecting admits the flow). An RLPx auth
split across TCP segments (MSS below ~500) is not matched and is dropped as
before.

#### 4.4.1 Steam/Valve provider exception (→ Allow)

`ip_security_gaming.go` allows Steam traffic only when all three dimensions match:

- destination belongs to Valve's published AS32590 Steam list (11 IPv4 prefixes or
  4 IPv6 prefixes, snapshot verified 2026-09-01);
- transport is TCP or UDP; and
- the destination port is labeled **remote** by Steam Support: TCP
  `80`, `443`, or `27015–27050`; UDP `3478`, `4379`, `4380`, or
  `27000–27250` (the union of its overlapping game/P2P ranges).

Steam's local Remote Play and dedicated/listen-server guidance is not independently
allowlisted. TCP 80/443 already follow the privileged/web policy, but remain in the
source-faithful remote-port matcher. For inspected high ports, the DMCA state machine
checks positive BitTorrent signatures first, then this exception, then protocol and
entropy classification. The CFAA IP blocklist is an earlier layer and remains
authoritative.

The source data is Valve's
[`ipv4.txt`](https://as32590.net/ipv4.txt) and
[`ipv6.txt`](https://as32590.net/ipv6.txt), linked from the official
[Steam required-ports page](https://help.steampowered.com/en/faqs/view/2EA8-4D75-DA21-31EB).
`GamingSecurityPolicySettings.Enabled` and `AllowSteam` are both enabled by default;
the settings are nested under `DmcaSecurityPolicySettings.Gaming`. A nil `Gaming`
setting disables all gaming exceptions.

#### 4.4.1a Meta/WhatsApp provider exception (→ Allow)

`ip_security_messaging.go` allows WhatsApp's chat session only when all three
dimensions match:

- destination belongs to the address space Meta registers for its own AS32934
  (`metaNetworkPrefixes`, generated and refreshed by every release build; 23
  IPv4 and 5 IPv6 prefixes at the first refresh, 2026-10-05);
- transport is TCP; and
- the destination port is `5222`, the WhatsApp chat port. `5223` is not included
  until a capture shows WhatsApp using it.

WhatsApp runs Noise on 5222, and after its short framing header the payload is
random, so the encrypted heuristic dropped it after `EncryptedDecisionPackets`
payloads. The WhatsApp Noise detector (§4.4.2) now recognizes the opening on any
address; this exception is its backstop on Meta's own address space, for WhatsApp
flows the detector does not recognize (a flow first seen mid-stream, an opening
that differs from the public clients' layout). It is evaluated after the
application standards and their pending candidates, so a recognized flow reports
`allow-app-standard:whatsapp` and the rest report `allow-messaging`. Unlike the
Steam allow it is not terminal on its first payload: like an application standard
the flow keeps checking the BitTorrent signatures for its whole inspection budget,
so a recognized BitTorrent flow to Meta on 5222 is still `bittorrent`. This
restores legitimate traffic the heuristic falsely drops; it disables no detector.

The source data is the `route`/`route6` objects for origin AS32934 in RADb
(`whois -h whois.radb.net -- '-i origin AS32934'`, the registry Meta documents for
its address space), keeping only the objects Meta maintains itself (RADb
`MAINT-AS32934` and the RIPE objects of its own maintainers), collapsed to their
covering prefixes. `security/main.go` regenerates it into
`ip_security_messaging_meta.go` with the CFAA tables (§3.3), so a provider's
snapshot is as fresh as its release; like the CFAA tables it is identified by
`security_policy_hash`, not by the rules generation (§2.4.2, which also says
what a stale snapshot means for WhatsApp users).
`MessagingSecurityPolicySettings.Enabled` and `AllowWhatsApp`
are both enabled by default under `DmcaSecurityPolicySettings.Messaging`; a nil
`Messaging` setting disables all messaging exceptions.

### 4.5 The "fully encrypted" heuristic

A payload is considered fully encrypted only if **all** hold over the inspected
prefix (clamped to `MaxInspectionPayload`):

- length `>= MinEncryptedPayload` (short payloads → inconclusive);
- printable-ASCII fraction `<= EncryptedMaxPrintableFraction`;
- set-bit fraction within `EncryptedPopcountBand` of 0.5;
- normalized Shannon entropy `>= EncryptedMinNormalizedEntropy`.

This is a *category* signal (random vs. not), **not** a positive BitTorrent
classifier — which is exactly why the positive standards whitelist is mandatory before it
can drop.

### 4.6 Configuration (`DmcaSecurityPolicySettings`)

| Setting | Default | Meaning |
|---------|---------|---------|
| `Enabled` | `true` | Master switch for payload inspection. |
| `LogOnly` | `false` | Evaluate + record, never enforce (dry-run). |
| `DropBittorrentSignature` | `true` | Enforce on positive BitTorrent signatures. |
| `ReportBittorrentIncident` | `true` | Signature hits → Incident vs. silent Drop. |
| `DropUnsanctionedEncrypted` | `true` | Enforce the encrypted heuristic. |
| `Gaming.Enabled` | `true` | Master switch for provider-scoped gaming exceptions. |
| `Gaming.AllowSteam` | `true` | Allow Valve-prefix + documented-remote-port Steam traffic after BitTorrent checks. |
| `Messaging.Enabled` | `true` | Master switch for provider-scoped messaging exceptions. |
| `Messaging.AllowWhatsApp` | `true` | Allow TCP/5222 to Meta's own AS32934 prefixes after BitTorrent checks and the application standards, the backstop for the WhatsApp Noise detector (§4.4.1a). |
| `App.Enabled` | `true` | Master switch for application standards (§4.4.2). |
| `App.WireGuard`, `.OpenVpn`, `.Rtmp`, `.Levin`, `.RakNet` | `true` | Individual application-standard detectors. |
| `App.EthereumDiscv4`, `.EthereumRlpx` | `true` | Ethereum devp2p discovery v4 and RLPx auth (§4.4.2). |
| `App.WhatsApp` | `true` | WhatsApp's Noise transport on TCP 5222 and 443 (§4.4.2). |
| `InspectPrivilegedSignatures` | `true` | Run the stateless BitTorrent signatures on privileged ports (§4.0); false restores the uninspected allow. |
| `InspectionPacketBudget` | `8` | Max payload packets before giving up (→ Allow). |
| `EncryptedDecisionPackets` | `3` | Encrypted-looking packets required before the heuristic drops. |
| `MaxInspectionPayload` | `512` | Max leading payload bytes examined per packet. |
| `MinEncryptedPayload` | `32` | Min payload length before "encrypted" may apply. |
| `EncryptedPopcountBand` | `0.10` | Max \|set-bit fraction − 0.5\|. |
| `EncryptedMaxPrintableFraction` | `0.50` | Max printable-ASCII fraction to be "encrypted". |
| `EncryptedMinNormalizedEntropy` | `0.85` | Min normalized entropy to be "encrypted". |
| `MaxFlows` | `65536` | Upper bound on tracked flows (memory). |

**Recommended rollout:** enable with `LogOnly: true`, measure would-be drops
(especially `dropEncrypted`) against production traffic, tune thresholds and the
whitelist, then set `LogOnly: false`.

### 4.7 Lifecycle and resource bounds

- **Keying.** Flows keyed by 5-tuple via `Ip6Path` (IPv4 mapped into v6), one table
  for both families.
- **Sharding.** 16 FNV-hashed shards keep per-packet lookup off a single lock;
  existing flows take a read lock, inserts a write lock, decided flows a lock-free
  atomic fast path.
- **Memory bound.** Each shard caps at `MaxFlows / 16`; over the cap the oldest flows
  are evicted (LRU by last-activity, `applyLruUserLimit`). No timer; eviction is lazy
  on insert.
- **Buffer safety.** Payload is read synchronously and never retained; flow state
  stores counters, two compact RTP candidates, and the verdict.

### 4.8 What it catches, and what it doesn't

**Reliably caught (near-zero FP):** plaintext peer-wire handshakes on any port;
mainline DHT, UDP/HTTP tracker traffic, µTP carrying a plaintext handshake. Catching
the plaintext control/discovery plane suppresses a swarm even when the peer-wire
stream is MSE-encrypted.

**Heuristic (lower confidence):** obfuscated peer-wire (MSE/PE) or encrypted µTP with
no plaintext control plane in view — caught by §4.5 after a leak of up to
`EncryptedDecisionPackets` packets.

Plaintext BitTorrent signatures are also caught on privileged ports (§4.0), so a
peer listening on 443 or a tracker announce on 80 is an incident.

**Not caught / evasions:** forced encryption with DHT/LSD/PEX disabled behind a
whitelisted-protocol disguise (a fake TLS ClientHello, a WireGuard/OpenVPN/RTMP
header or a WhatsApp opening prefixed by a modified client, or a forged discv4
hash / RLPx curve point); encrypted BitTorrent on a privileged port
(the entropy heuristic does not run there by design); a UDP flow joined
mid-stream (handshake missed; TCP is protected by `sawFlowStart`, UDP is not);
nested tunneling (VPN-over-VPN — WireGuard and OpenVPN are now admitted
deliberately: abuse inside them exits from the VPN server's address).

**Accepted FP surface (dropped by design):** fully encrypted protocols with no
plaintext structure on inspected ports: MSE/PE BitTorrent and encrypted µTP (the
target), Mosh, ZeroTier, Bitcoin BIP324 v2, Ethereum discovery v5 (masked with
the destination node id) and an RLPx auth split across TCP segments, obfs4, the
RTMP digest handshake, and
proprietary game/voice crypto outside a scoped exception. To spare one, add a
positive protocol detector (§4.4, §4.4.2) or a provider-prefix + remote-port
exception (§4.4.1, §4.4.1a). Quotas or a provider opt-in tier for the long tail are not
implemented (IPSECURITY-UPDATE4 §6.5, §10). Ethereum node operators keep peer
discovery by leaving discovery v4 enabled, which is admitted (§4.4.2).

---

## 5. Provenance and clean-room

- **CFAA blocklist** is factual IP data fetched at build time from public feeds (not
  ported code); only the Spamhaus DROP / DROPv6 credit must be retained.
- **DMCA detector** is a clean-room implementation from public protocol specs:
  BitTorrent BEP 3 / 5 / 14 / 15 / 29; TLS RFC 8446 / 5246; DTLS RFC 6347 / 9147;
  QUIC RFC 9000 / 9369; STUN RFC 8489; TURN RFC 8656; RTP/RTCP RFC 3550 and
  multiplexing RFC 7983; WireGuard whitepaper; OpenVPN protocol documentation;
  Adobe RTMP 1.0; Monero `levin_base.h`; RakNet message identifiers; Ethereum
  devp2p `discv4.md`, `rlpx.md` and EIP-8, with secp256k1 from SEC 2. Byte
  signatures and constants are functional protocol facts, not derived from any
  third-party implementation.
- **Steam exception** is factual prefix and port data published by Valve/Steam;
  no client or server implementation code is incorporated.
- **Meta exception** is factual prefix data from Meta's own AS32934 route
  registrations, fetched from RADb at build time; no client or server
  implementation code is incorporated.
- **WhatsApp Noise detector**: WhatsApp publishes no wire format. Meta's WhatsApp
  encryption whitepaper names the transport (Noise Pipes with Curve25519, AES-GCM
  and SHA256); the byte layout is read from public interoperable clients: whatsmeow
  (`socket/constants.go` `WAConnHeader`, `socket/framesocket.go` `SendFrame`,
  `handshake.go`, `proto/waWa6`, `binary/token` `DictVersion`), Baileys
  (`src/Utils/noise-handler.ts`, `src/Defaults/index.ts`, `src/Socket/socket.ts`),
  yowsup (`yowsup/layers/noise/layer.py`) and consonance (`consonance/handshake.py`,
  `consonance/proto/wa20_pb2.py`), with nDPI's `src/lib/protocols/whatsapp.c` for
  the edge prefix. Only layout facts are used; no code is incorporated.

---

## 6. Limitations and FIXMEs

- **The provider-local guard knows what the host can see.** It reads the
  interfaces of its own network namespace: a provider in a container sees the
  container's addresses, not the host's, and behind a NAT the router's public
  address is on no interface. Both are covered only by the observed addresses
  (`SetProviderObservedAddresses`). A default gateway outside every on-link
  prefix (a `/32` address with an on-link route) is not covered, nor is a home's
  other IPv4 subnets beyond the RFC 1918 and CGNAT blocks. Since rules
  generation 6 an IPv4 interface subnet wider than `/28` adds only the host's
  address, so a public IPv4 LAN wider than that (some campus and enterprise
  networks) and the gateway of a shared hosting segment are not covered, and
  neither is a route through a tunnel to a public block (§2.2.2 limits).
- **IPv6 reputation coverage is feed-limited.** Both families now have a reputation
  table, but public feeds carry far fewer IPv6 entries than IPv4 (currently ~200 v6
  ranges vs. ~64k v4), so IPv6 destinations lean more on the port policy in practice.
- **Plain DNS (53/udp) and HTTP (80/tcp) are allowed** pending inline protocol
  upgrade (DoH / HTTPS).
- **The CFAA policy is static.** Standing TODO: let a control message adjust the
  rules at runtime. DMCA settings are constructed at policy creation; threading them
  from higher-level data-plane settings is a follow-up if runtime config is needed.
- **Feeds are a build-time snapshot.** The block table and the Meta prefixes are
  only as fresh as the last regeneration, so a provider's copy is as fresh as
  its release; there is no runtime feed refresh.
- **The Meta prefixes come over plain whois.** TCP 43 has no transport
  integrity, so the bounds of §3.3 (registration breadth, coverage caps,
  anchors) limit what a corrupted answer can add, and the release commit shows
  every change. RIPE's REST API serves the same RADb objects over HTTPS (source
  `RADB-GRS`, a daily mirror, plus `RIPE`); on 2026-10-05 it gave the identical
  23 + 5 prefixes, so it is the alternative source if the builder cannot reach
  TCP 43 (not implemented).
- **Application standards are spec-derived, not capture-verified.** The fixtures in
  `testdata/ipsecurity` are synthesized from the specifications; captures from the
  real apps (Roblox, WhatsApp on 5222, X Spaces, console/voice crypto) are still
  needed to confirm which of them trip the heuristic.
- **The WhatsApp detector follows the public clients, not a capture.** The web
  layout (whatsmeow, Baileys) is exact. For the iOS and Android apps the current
  version bytes and write pattern are unknown, which is why any version below 16
  and any segmentation of the opening are accepted. A capture of WhatsApp iOS and
  Android sessions on 5222 and 443 through a provider build (or that build's local
  reason statistics: `allow-app-standard:whatsapp` versus `allow-messaging` for
  flows to Meta) should confirm the match and be reduced to a fixture.
- **The Steam exception is a hand-maintained snapshot.** Valve may update AS32590
  prefixes or Steam ports; refresh `ip_security_gaming.go` from the cited sources
  when this policy is maintained, and raise the rules generation with it (§2.4.2).
  The Meta prefixes are refreshed by every release build (§3.3).

---

## 7. Testing

`go test -run 'Cfaa|Dmca|WebStandard|Security|Fixture|WhatsApp|PublicUnicast|ProviderLocal|Ipv6' ./` covers the destination rules and both layers:

- **Destination rules:** every registry block's first and last address, its
  outside neighbors, the exceptions and the documentation decision
  (`TestIsPublicUnicastSpecialPurposeRegistry`), table consistency, malformed
  addresses, both roles refusing the new blocks and admitting only TCP to the
  synthetic speed server, zero allocation (`ip_security_public_test.go`); the
  IPv6 hygiene list (`ip_ipv6_hygiene_test.go`). The provider-local guard
  (`ip_security_local_test.go`), every test over an injected address read and
  clock: what the snapshot covers (interface addresses, the `/56`, a wider
  prefix, mapped addresses, nothing from non-public interfaces), an IPv4
  interface subnet only when `/28` or narrower (a shared `/24`, the `/28` against
  `/27` boundary, a point-to-point `/31`), an IPv6 interface prefix kept only
  down to `/48` (the `/48` against `/47` boundary), a `/8` or `/0` IPv4 mask and
  a `/16` or `/0` IPv6 mask adding only the address or its `/56`, mask parsing,
  a read on the interval and after `NetworkChanged` honoring an added and a
  removed address, failing closed before the first read, keeping the last
  snapshot after a failed read, observed addresses, the refresh loop idling
  without guards and the process loop staying out of a provider's synctest
  bubble, zero allocation, every provider construction path installing the
  guard, the client role allowing what the guard refuses, and the
  `provider-local` reason on a drop. The root cause
  (`ip_security_provider_local_root_cause_test.go`): on a host with a global
  IPv6 `/64` and a public IPv4 address, the host, its router, its `/64` and its
  IPv4 address are drops and a CGNAT address an incident for every
  relationship but a same-network one, through each provider entry. The real
  entry point (`ip_provider_local_test.go`): `RemoteUserNatProvider.ClientReceive`
  never hands a frame to the provider's own addresses or an observed address to
  the exit NAT, and still egresses a public destination; its provider-local and
  anycast destinations are drops while a not-public one is an incident; a
  neighbor and the gateway on a shared `/24`, the address
  past a `/28` block and a host outside the `/56` in a `/40` interface prefix
  reach the exit and are dialed. Service anycast
  (`ip_security_provider_anycast_test.go`): each service's request (PCP MAP,
  TURN Allocate, an SRP update), TCP and an echo to every service anycast
  address and the mapped forms of the IPv4 ones are provider-local drops
  through each provider entry and at `ClientReceive`, before the first read
  too, and refused as ICE candidates, while AS112 and AMT anycast and the
  client role are unchanged. The dial control (`ip_security_dial_test.go`):
  every class of address it receives, failing closed before the first read,
  the same subnet neighbors admitted as at `ClientReceive`, and as the control
  of `ConnectSettings` and of a datagram dialer, names that resolve to
  loopback, a private address, an observed address, the router or PCP anycast
  refused before any socket connects. The socket-time recheck
  (`ip_security_nat_dial_test.go`): an adopted NAT's TCP, UDP and ICMP egress
  refuse the host's own address and reach a neighbor on its `/24`.
  `TestSyntheticSpeedRangeIsNeverDialed`: the NAT never dials the benchmarking
  blocks.
- **CFAA:** `TestCfaaPortClassification` (full port table), `TestCfaaBlockedIps` (IP
  precedence), `TestCfaaDisabled`, `TestCfaaIngressMirrorsSourceDrops`,
  `TestCfaaBlockedPrefixInvariant` / `TestCfaaBlockedPrefix6Invariant` (packed data
  sorted/disjoint, v4 and v6), `TestCfaaBlockedIp4BruteForce` / `TestCfaaSearch6`
  (binary search vs. independent linear scan, v4 and v6), `TestCfaaInspectV6` (v6 port
  policy + IP block), `TestCfaaBlockedIp4ZeroAlloc` (allocation-free lookup).
- **Telegram:** exact range boundaries, holes, ports/transports, toggle behavior,
  and end-to-end ingress/egress coverage in `ip_security_telegram_test.go`.
- **Gaming:** exact Valve prefix snapshots, first/last/adjacent addresses, remote
  port boundaries, address-family/direction/toggle behavior, zero-allocation lookup,
  encrypted-flow allowance, and BitTorrent precedence in
  `ip_security_gaming_test.go`.
- **Meta exception:** the generated table's shape and the WhatsApp edges it
  must cover (`TestMetaNetworkPrefixInvariant`), first/last/adjacent addresses,
  scope and settings, zero allocation, encrypted-flow allowance and BitTorrent
  precedence in `ip_security_messaging_test.go`. Its generator in
  `go test ./security/` (`security/meta_test.go`): which registry objects are
  kept, collapse against brute force, determinism, every bound, whois framing,
  and `TestCheckedInMetaSnapshot`.
- **DMCA / communications:** signature, encrypted-heuristic, state-machine, and
  lifecycle tests in `ip_security_dmca_test.go`; strict STUN/TURN/RTP/RTCP parsing
  in `ip_security_webstandard_test.go`; stateful RTP continuity and near-miss
  enforcement in `ip_security_rtc_test.go`.
- **Application standards:** positive flows, near misses, toggles, BitTorrent
  precedence over every detector, MSE/encrypted µTP still dropped (including the
  148-byte variant), privileged-port signatures, zero allocation and a fuzz target
  in `ip_security_appstandard_test.go`; for Ethereum, positive discv4/RLPx
  flows, near misses of every structural and cryptographic check, every
  BitTorrent variant (MSE/PE paddings including 148 and 211, look-alikes that
  pass every structural check, encrypted µTP, the plaintext signatures on 30303
  and on privileged ports), random payloads, a differential fuzz target and
  zero allocation in `ip_security_appstandard_ethereum_test.go`; for WhatsApp,
  the web and mobile layouts in one or several segments, every split of the
  opening, near-miss headers and frames, other ports, BitTorrent precedence,
  the Meta exception as the backstop, the provider policy end to end, random
  payloads, a differential fuzz target against protowire and zero allocation in
  `ip_security_appstandard_whatsapp_test.go`.
- **Client fail fast:** `ip_remote_multi_client_policy_reject_test.go` (reset,
  unreachable, retry routing, incidents never hinted) and
  `ip_policy_hint_test.go` (hint ttl/bound with an injected clock, ICMPv6, block
  action reasons, override and batch paths).
- **Providers with older rules (§2.4.2):** `go test -run
  'ProviderPolicy|SecurityPolicyGeneration|SecurityPolicyRules|SecurityPolicyHash|ProviderDiagnostics' ./`.
  The generation order and the armed demerit, arming only on a rise of the
  client's dropped outbound packets at a provider that is not current, the
  retry offer holding only current providers (`TestProviderPolicyPreferenceSteersRetry`),
  both directions of compatibility with peers that lack the field (a
  descriptor without it), a real provider over in-memory transports, the
  rules-to-generation pin, that the pin covers the hand-maintained tables and
  not the feed-generated ones (`TestSecurityPolicyRulesPinCoversHandMaintainedTablesOnly`),
  and that the hash covers the feed-generated ones
  (`TestSecurityPolicyHashIdentifiesFeedTables`).
- **Fixtures:** `ip_security_fixture_test.go` replays the packet fixtures in
  `testdata/ipsecurity/` (synthesized from protocol specifications; see its
  README) through `InspectEgress` as the multi-client send path does and checks
  each fixture's expected verdict. Reason attribution and bounds are in
  `ip_security_reason_test.go`.
