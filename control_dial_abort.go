package connect

// control_dial_abort.go -- a control dial this host aborted is dialed again.
//
// A phone aborts the app's sockets as its vpn is established or torn down: the
// connect or the tls handshake's read of a dial fails with "software caused
// connection abort" (ECONNABORTED; WSAECONNABORTED on windows), whatever the
// destination. The control dials, the tls dials of the api requests and of the
// platform transports, returned that abort, and the request or the transport's
// dial failed with it: a field log of 2026-11-28 lost six control dials this
// way, each within two seconds of the vpn's establish, one of them a jwt
// refresh that then waited twelve minutes to retry. Such a dial now waits
// `ConnectSettings.AbortedDialRedialTimeout`, by which the vpn is up, and is
// dialed again over the routing it left, up to
// `ConnectSettings.AbortedDialRedialCount` times. A dial that fails any other
// way returns as before, and so does one whose context ends during the wait.

import (
	"context"
	"errors"
	"net"
	"syscall"
	"time"
)

// Whether this host aborted the dial's socket: an abort the routing or the
// stack made locally, which says nothing about the destination.
func dialAbortedByHost(err error) bool {
	// windows numbers it in winsock's range, where syscall.ECONNABORTED is a
	// value of syscall's own that no socket returns; no other system returns
	// winsock numbers
	return errors.Is(err, syscall.ECONNABORTED) || errors.Is(err, syscall.Errno(10053))
}

// Wraps a control dial, named `tag` in the log ("api", "platform"), so a dial
// this host aborted is dialed again after the settings' wait, up to their
// count. The wrapped dial is otherwise transparent.
func redialAbortedControlDial(tag string, settings *ConnectSettings, dial DialContextFunction) DialContextFunction {
	return func(ctx context.Context, network string, addr string) (net.Conn, error) {
		conn, err := dial(ctx, network, addr)
		for redialCount := 0; err != nil && redialCount < settings.AbortedDialRedialCount && dialAbortedByHost(err); redialCount += 1 {
			// one line per abort: aborts come only with this host's own
			// routing changes
			loggerOrDefault(settings.Log).Infof(
				"[net]%s dial to %s aborted by this host (%s): dialing again in %s\n",
				tag, addr, err, max(0, settings.AbortedDialRedialTimeout),
			)
			if 0 < settings.AbortedDialRedialTimeout {
				select {
				case <-ctx.Done():
					return nil, err
				case <-time.After(settings.AbortedDialRedialTimeout):
				}
			} else if ctx.Err() != nil {
				return nil, err
			}
			conn, err = dial(ctx, network, addr)
		}
		return conn, err
	}
}
