module github.com/urnetwork/connect

go 1.27.4

require (
	github.com/decred/dcrd/dcrec/secp256k1/v4 v4.4.1
	github.com/docopt/docopt-go v0.0.0-20180111231733-ee0de3bc6815
	github.com/golang-jwt/jwt/v5 v5.4.0
	github.com/gopacket/gopacket v1.8.1
	github.com/gorilla/websocket v1.5.4-0.20240701034025-d67f41855da4
	github.com/huin/goupnp v1.3.1
	github.com/libp2p/go-libp2p v0.52.0
	github.com/libp2p/go-libp2p-pubsub v0.19.0
	github.com/libp2p/go-netroute v0.4.0
	github.com/multiformats/go-multiaddr v0.16.1
	github.com/multiformats/go-multiaddr-fmt v0.1.0
	github.com/multiformats/go-multistream v0.6.1
	github.com/pion/datachannel v1.6.4
	github.com/pion/dtls/v3 v3.1.16
	github.com/pion/ice/v4 v4.4.10
	github.com/pion/logging v0.2.4
	github.com/pion/rtp v1.10.6
	github.com/pion/sctp v1.12.2
	github.com/pion/transport/v5 v5.1.6
	github.com/pion/webrtc/v4 v4.2.29
	github.com/quic-go/qpack v0.6.0
	github.com/refraction-networking/utls v1.8.2
	github.com/rivo/uniseg v0.4.7
	github.com/theodorsm/covert-dtls v1.5.1
	github.com/urnetwork/glog v0.0.0
	github.com/urnetwork/quic-go v0.0.0
	github.com/wlynxg/anet v0.0.5
	golang.org/x/crypto v0.59.0
	golang.org/x/net v0.63.0
	golang.org/x/sys v0.50.0
	golang.org/x/text v0.44.0
	google.golang.org/protobuf v1.36.12
	gvisor.dev/gvisor v0.0.0-20260909230408-9b1144b679cb
	src.agwa.name/tlshacks v0.0.4
)

require (
	github.com/andybalholm/brotli v1.3.0 // indirect
	github.com/benbjohnson/clock v1.3.5 // indirect
	github.com/beorn7/perks v1.0.1 // indirect
	github.com/cespare/xxhash/v2 v2.3.0 // indirect
	github.com/davidlazar/go-crypto v0.0.0-20200604182044-b73af7476f6c // indirect
	github.com/filecoin-project/go-clock v0.1.0 // indirect
	github.com/flynn/noise v1.1.0 // indirect
	github.com/google/btree v1.1.3 // indirect
	github.com/google/uuid v1.6.0 // indirect
	github.com/hashicorp/golang-lru/v2 v2.0.7 // indirect
	github.com/ipfs/go-cid v0.6.2 // indirect
	github.com/jackpal/go-nat-pmp v1.1.0 // indirect
	github.com/jbenet/go-temp-err-catcher v0.1.0 // indirect
	github.com/klauspost/compress v1.20.5 // indirect
	github.com/klauspost/cpuid/v2 v2.4.2 // indirect
	github.com/koron/go-ssdp v0.9.2 // indirect
	github.com/libp2p/go-buffer-pool v0.1.0 // indirect
	github.com/libp2p/go-flow-metrics v0.3.0 // indirect
	github.com/libp2p/go-libp2p-asn-util v0.4.1 // indirect
	github.com/libp2p/go-msgio v0.3.0 // indirect
	github.com/libp2p/go-reuseport v0.4.0 // indirect
	github.com/libp2p/go-yamux/v5 v5.1.0 // indirect
	github.com/mr-tron/base58 v1.3.1 // indirect
	github.com/multiformats/go-base32 v0.1.0 // indirect
	github.com/multiformats/go-base36 v0.2.0 // indirect
	github.com/multiformats/go-multiaddr-dns v0.6.0 // indirect
	github.com/multiformats/go-multibase v0.3.0 // indirect
	github.com/multiformats/go-multicodec v0.10.0 // indirect
	github.com/multiformats/go-multihash v0.3.0 // indirect
	github.com/multiformats/go-varint v0.1.0 // indirect
	github.com/munnerz/goautoneg v0.0.0-20191010083416-a7dc8b61c822 // indirect
	github.com/pandatix/go-abnf v0.5.5 // indirect
	github.com/pbnjay/memory v0.0.0-20210728143218-7b4eea64cf58 // indirect
	github.com/pion/interceptor v0.1.51 // indirect
	github.com/pion/mdns/v2 v2.2.2 // indirect
	github.com/pion/randutil v0.1.0 // indirect
	github.com/pion/rtcp v1.2.20 // indirect
	github.com/pion/sdp/v3 v3.0.20 // indirect
	github.com/pion/srtp/v3 v3.1.3 // indirect
	github.com/pion/stun/v3 v3.1.7 // indirect
	github.com/pion/stun/v4 v4.0.1 // indirect
	github.com/pion/transport/v4 v4.1.3 // indirect
	github.com/pion/turn/v5 v5.1.4 // indirect
	github.com/prometheus/client_golang v1.25.0 // indirect
	github.com/prometheus/client_model v0.6.3 // indirect
	github.com/prometheus/common v0.74.0 // indirect
	github.com/prometheus/procfs v0.23.0 // indirect
	github.com/spaolacci/murmur3 v1.1.0 // indirect
	golang.org/x/exp v0.0.0-20261201173642-769317750722 // indirect
	golang.org/x/sync v0.25.0 // indirect
	golang.org/x/time v0.16.0 // indirect
	lukechampine.com/blake3 v1.5.3 // indirect
)

retract [v0.0.1, v1.0.0]

retract v0.2.0 // retract self

replace github.com/urnetwork/glog => ../glog

// URnetwork's quic-go, its own module (../quic-go/URNETWORK.md).
// Go ignores a dependency's replacements, so each main module that builds
// connect selects the sibling checkout, as it does glog.
replace github.com/urnetwork/quic-go => ../quic-go

replace github.com/pion/sctp => ./sctp

// go-yamux v5.1.0 with an incoming stream refused by the resource manager
// reset on its own instead of closing the session (yamux/URNETWORK.md). Go
// ignores a dependency's replacements, so each main module that builds the
// gossip node selects this directory too. Drop it only as "When to drop it"
// in yamux/URNETWORK.md says.
replace github.com/libp2p/go-yamux/v5 => ./yamux

// URnetwork's gvisor. Go ignores a dependency's replacements, so a module that
// requires a published connect runs on the public gvisor: ask for what only
// ours has through an interface, as tun.go's carrierPacingEndpoint.
// internal/publicmodules builds connect that way.
replace gvisor.dev/gvisor => ../gvisor
