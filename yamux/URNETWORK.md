# Local go-yamux dependency

This directory is the source distribution of `github.com/libp2p/go-yamux/v5
v5.1.0`, copied from the Go module cache after checking it against the
`h1:8Qlxj4E9JGJAQVW6+uj2o7mqkqsIVlSUGmTWhlXzoHE=` hash that connect's go.sum
recorded for v5.1.0, except for:

- the changes to `incomingStream` and `OpenStream` in `session.go`, described
  below, with `refuseIncomingStream` beside them;
- the added test `refusal_test.go`;
- `go.mod`'s go version;
- the removed upstream `.github/` directory (libp2p's GitHub workflows).

The upstream MPL-2.0 (`LICENSE`) and BSD (`LICENSE-BSD`) licenses and
source headers are preserved. The modified `session.go` stays under MPL-2.0.

## The change

go-yamux v5.1.0 asks the memory manager (libp2p's resource manager) for a
span and an initial stream window for every incoming stream. When either is
refused, `incomingStream` returned the error to the receive loop, which ends
the session: the peer's connection and every healthy stream on it close. A
stream past `MaxIncomingStreams` is only reset. connect's gossip node bounds
the memory of all peers together (`gossip/node.go`,
`newNodeResourceManager`), and a mesh identity costs nothing, so a few peers
holding their window growth could fill that budget and make any other peer's
next stream open drop that peer's whole connection.

The change resets only the refused stream, the way a stream past
`MaxIncomingStreams` is reset, and finishes a span whose initial window was
refused. Two cases keep their fatal error, as before: a SYN that reuses the
id of a registered stream (a protocol error; resetting it would reach the
existing stream), and a failure to send the reset.

The same change was qualified on 2026-11-19 against the checksum-verified
v5.1.0 source (span refusal, window refusal, span finished once, an existing
stream still writable, a later stream admitted, the fatal cases kept) and is
carried by urfoundation/meso-miner#101.

The outbound side had the same flaw in `OpenStream`: a refused span or
initial window returned the error but kept the inflight SYN slot it had taken
(and, for a refused window, the span). The slot is only given back when a
stream is acknowledged, so after `AcceptBacklog` refusals every later open of
the session blocked until its context ended. The change gives back the slot
and finishes the span on both refusals.

## Tests

- `refusal_test.go` here: `go test -race ./...` in this directory, which also
  runs the upstream suite. The refusal tests fail on the unmodified
  `session.go` and pass with the change.
- connect's `gossip/node_yamux_refusal_test.go`,
  `TestGossipNodeMemoryRefusalKeepsExistingStream`: the gossip node with its
  memory budget full refuses one stream and keeps the connection and the
  stream already open on it. It fails with v5.1.0 and passes with this
  directory.

## Consumers

Go ignores a dependency's replacements, so every main module that builds
connect's gossip node replaces `github.com/libp2p/go-yamux/v5` with this
directory, as it does `github.com/pion/sctp` with `../sctp`: connect, sdk
(main, build, cgo, js), server and sn. A module that left it out would build
the gossip node with the unmodified v5.1.0 again.

## When to drop it

Drop this directory and every `replace github.com/libp2p/go-yamux/v5` when a
go-yamux release resets a stream whose memory reservation is refused instead
of returning the error from `incomingStream`, and connect requires that
release: run both tests above against it first.
