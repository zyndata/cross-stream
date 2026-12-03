//go:build !linux

package transport

import "net"

// setSockBufs sets c's receive and send buffers to n bytes and returns n for
// each one the OS accepted (0 for a refused one).
func setSockBufs(c *net.UDPConn, n int) (rcv, snd int) {
	if c.SetReadBuffer(n) == nil {
		rcv = n
	}
	if c.SetWriteBuffer(n) == nil {
		snd = n
	}
	return rcv, snd
}
