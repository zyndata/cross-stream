package relay

import (
	"time"

	"golang.org/x/sys/unix"
)

// userTimeout sets TCP_USER_TIMEOUT: the kernel closes the connection when
// sent data stays unacknowledged for d (and ends keepalive probing after d).
// Best effort: an error leaves the OS default.
func userTimeout(fd uintptr, d time.Duration) {
	_ = unix.SetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_USER_TIMEOUT, int(d.Milliseconds()))
}
