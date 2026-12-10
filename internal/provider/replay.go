package provider

import (
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"syscall"
)

// IsReplayableTransportError reports whether a Client.Do failure can be replayed without
// duplicating a completion. Frontends (Cloudflare, Google, NIM) silently drop idle
// keep-alive sockets, so the first write fails with ECONNRESET/EPIPE/EOF before the
// request reached the model — free retry. Once delivered, replay can double-bill or
// re-run tool side effects: timeouts (upstream may still be generating), caller cancels,
// and route-level faults (DNS, refused, TLS) return false and defer to cross-account
// failover.
func IsReplayableTransportError(err error) bool {
	if err == nil {
		return false
	}
	// Caller hangup or post-send deadline: not a stale socket, replay buys nothing.
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	// Timeouts mean a live socket path (connect stall, or headers awaited after the
	// write): instant replay stalls identically, and upstream may already be generating.
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return false
	}

	var opErr *net.OpError
	if errors.As(err, &opErr) {
		if errors.Is(opErr.Err, net.ErrClosed) {
			// The runtime retired the socket under us: nothing was sent.
			return true
		}
		switch opErr.Op {
		case "dial":
			// Connect-phase faults never delivered a byte; refused is the exception — an
			// instant retry hits the same wall.
			return !errors.Is(opErr.Err, syscall.ECONNREFUSED)
		case "read", "write":
			return errors.Is(opErr.Err, syscall.ECONNRESET) || errors.Is(opErr.Err, syscall.EPIPE)
		}
		return false
	}

	// Dead reused connections also surface unwrapped: net.ErrClosed or a bare EOF from
	// the transport read loop.
	if errors.Is(err, net.ErrClosed) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) {
		return true
	}
	msg := err.Error()
	return strings.HasSuffix(msg, ": EOF") ||
		strings.Contains(msg, "use of closed network connection")
}
