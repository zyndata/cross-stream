package transport

import (
	"net"

	"golang.org/x/sys/unix"
)

// setSockBufs sets c's receive and send buffers to n bytes and returns the
// sizes the kernel reports (it doubles the value asked for).
func setSockBufs(c *net.UDPConn, n int) (rcv, snd int) {
	rc, err := c.SyscallConn()
	if err != nil {
		return 0, 0
	}
	_ = rc.Control(func(fd uintptr) {
		rcv = setSockBuf(int(fd), unix.SO_RCVBUFFORCE, unix.SO_RCVBUF, n)
		snd = setSockBuf(int(fd), unix.SO_SNDBUFFORCE, unix.SO_SNDBUF, n)
	})
	return rcv, snd
}

// setSockBuf asks for n bytes with force (past the sysctl maximum; needs
// CAP_NET_ADMIN), else with opt (capped by the maximum), and never shrinks a
// buffer that is already larger.
func setSockBuf(fd, force, opt, n int) int {
	if cur, err := unix.GetsockoptInt(fd, unix.SOL_SOCKET, opt); err == nil && cur >= 2*n {
		return cur
	}
	if unix.SetsockoptInt(fd, unix.SOL_SOCKET, force, n) != nil {
		_ = unix.SetsockoptInt(fd, unix.SOL_SOCKET, opt, n)
	}
	got, err := unix.GetsockoptInt(fd, unix.SOL_SOCKET, opt)
	if err != nil {
		return 0
	}
	return got
}
