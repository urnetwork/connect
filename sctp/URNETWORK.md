# Local SCTP dependency

This directory is the unmodified source distribution of
`github.com/pion/sctp v1.12.2`, except for:

- the flight-state change in `association.go`, described below;
- `reassembly_queue.go`, which clears the references to chunks it has
  delivered or dropped, so a slice's backing array doesn't keep them;
- `ack_timer.go` and `rtx_timer.go`, whose `close` lets go of the association,
  since the Go runtime can keep a stopped timer and all its function reaches;
- `association_test.go`, whose wait for a protocol violation's ABORT looks for
  its reason first when both are ready;
- `go.mod`'s go version;
- the added tests `association_cwnd_limited_test.go`,
  `association_service_window_test.go`, `reassembly_queue_retention_test.go`,
  `timer_release_test.go` and `toolchain_compatibility_test.go`;
- the removed upstream `.github/` directory (pion's GitHub workflows and git
  hook scripts; we do not use GitHub Actions) and `AGENTS.md`.

The upstream MIT license and source headers are preserved.

Blocking SCTP writes admit one message at a time. A writer scheduling gap can
empty the internal pending queue while an application still has a bounded
backlog. Using only that instantaneous queue as the slow-start growth signal
suppresses growth under normal per-write service costs. The local change
records the last actually sent TSN when sending is blocked by cwnd (not rwnd),
retains that observation through its cumulative acknowledgement, and clears
it when cwnd decreases and when the peer restarts the association. It changes
no initial/minimum cwnd, ACK policy, reliability, packet format,
congestion-avoidance increment, or loss timer.

Every main module consuming Connect must explicitly replace
`github.com/pion/sctp` with this directory; Go does not inherit replacements
from dependency modules. Connect, SDK main/build/cgo/js, server, proxy,
and sn declare the replacement. Do not patch the Go module
cache or rely on an untracked
temporary modfile.

A module that requires a published Connect or SDK and declares no replacement
gets the unmodified v1.12.2. The two work with each other: the packet format is
the same. Without the changes here its sending rate grows more slowly after a
scheduling gap, and it holds memory longer: delivered chunks, and a closed
association while the runtime keeps its stopped timers.
`internal/publicmodules` checks that Connect builds with it.

Run `go test -race -short ./...` here as well as Connect's
`TestProviderUdpSctpCompactQueueAdmitsColdHighRttFixedOffer`,
`TestProviderUdpSctpCompactQueueServiceCostPreservesFixedOffer`, and loss/RTT
controls. The detailed experiments, rejected alternatives, and remaining
physical/profile requirements are recorded in `../../MEMSTEADY.md` and
`tests/PERFVAR-MEASUREMENTS.md`. This local integration is not a physical
performance or 24-MiB iOS-profile qualification.
