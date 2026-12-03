package transport

import (
	"net"
	"testing"
)

func TestTuneUDP(t *testing.T) {
	if rcv, snd := TuneUDP(nil); rcv != 0 || snd != 0 {
		t.Fatalf("nil conn: %d/%d", rcv, snd)
	}
	c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	if rcv, snd := TuneUDP(c); rcv <= 0 || snd <= 0 {
		t.Fatalf("buffers %d/%d after TuneUDP", rcv, snd)
	}
}
