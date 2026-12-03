package transport

import "net"

// UDPBuffer is the receive and send buffer asked for on every tunnel UDP
// socket. The kernel default (rmem_default, 208 KiB on Linux) holds ~90
// full-size datagrams, ~10 ms at 100 Mb/s: a reader that stalls longer than
// that loses the burst, and the bond counts it as path loss (decisions
// 2026-12-03).
const UDPBuffer = 4 << 20

// TuneUDP asks for UDPBuffer-sized receive and send buffers on c and returns
// the sizes the OS reports afterwards (0 where unknown). Best effort: errors
// keep the defaults. Linux: SO_RCVBUFFORCE/SO_SNDBUFFORCE when allowed (root
// or CAP_NET_ADMIN), else the normal options, capped by rmem_max/wmem_max.
func TuneUDP(c *net.UDPConn) (rcv, snd int) {
	if c == nil {
		return 0, 0
	}
	return setSockBufs(c, UDPBuffer)
}
