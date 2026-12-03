package uplink

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"syscall"
	"time"
)

// DefaultSTUN answers STUN binding requests (RFC 8489) with the address it
// sees: the same provider as DefaultProbeURL.
const DefaultSTUN = "stun.l.google.com:19302"

// stunResend is how long one binding request waits before it is sent again.
const stunResend = time.Second

const (
	stunMagic          = 0x2112A442
	stunBindingRequest = 0x0001
	stunBindingSuccess = 0x0101
	stunMappedAddr     = 0x0001
	stunXORMappedAddr  = 0x0020
	stunHeaderLen      = 20
)

var errSTUN = errors.New("stun: malformed binding response")

// PublicIP asks a STUN server for the public IPv4 address of a UDP socket
// made by control (bound to the uplink), within ProbeTimeout. The server
// name is resolved by the system resolver.
func PublicIP(ctx context.Context, server string, control func(network, address string, c syscall.RawConn) error) (netip.Addr, error) {
	ctx, cancel := context.WithTimeout(ctx, ProbeTimeout)
	defer cancel()
	d := net.Dialer{Control: control}
	c, err := d.DialContext(ctx, "udp4", server)
	if err != nil {
		return netip.Addr{}, fmt.Errorf("stun: %w", err)
	}
	defer func() { _ = c.Close() }()
	stop := context.AfterFunc(ctx, func() { _ = c.SetDeadline(time.Now()) })
	defer stop()
	var tid [12]byte
	_, _ = rand.Read(tid[:])
	req := make([]byte, stunHeaderLen)
	binary.BigEndian.PutUint16(req[0:], stunBindingRequest)
	binary.BigEndian.PutUint32(req[4:], stunMagic)
	copy(req[8:], tid[:])
	buf := make([]byte, 1500)
	for {
		if _, err := c.Write(req); err != nil {
			return netip.Addr{}, fmt.Errorf("stun: %w", err)
		}
		_ = c.SetReadDeadline(time.Now().Add(stunResend))
		for {
			n, err := c.Read(buf)
			if ctx.Err() != nil {
				return netip.Addr{}, fmt.Errorf("stun: no answer from %s: %w", server, ctx.Err())
			}
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				break // send again
			}
			if err != nil {
				return netip.Addr{}, fmt.Errorf("stun: %w", err)
			}
			if a, err := ParseBindingResponse(buf[:n], tid); err == nil {
				return a, nil
			}
		}
	}
}

// ParseBindingResponse returns the IPv4 address of a STUN binding success
// response to the request with transaction id tid (XOR-MAPPED-ADDRESS, or
// MAPPED-ADDRESS from an old server).
func ParseBindingResponse(b []byte, tid [12]byte) (netip.Addr, error) {
	if len(b) < stunHeaderLen || binary.BigEndian.Uint16(b[0:]) != stunBindingSuccess ||
		binary.BigEndian.Uint32(b[4:]) != stunMagic || [12]byte(b[8:20]) != tid {
		return netip.Addr{}, errSTUN
	}
	n := int(binary.BigEndian.Uint16(b[2:]))
	if stunHeaderLen+n > len(b) {
		return netip.Addr{}, errSTUN
	}
	var mapped netip.Addr
	for a := b[stunHeaderLen : stunHeaderLen+n]; len(a) >= 4; {
		typ, l := binary.BigEndian.Uint16(a[0:]), int(binary.BigEndian.Uint16(a[2:]))
		if 4+l > len(a) {
			return netip.Addr{}, errSTUN
		}
		v := a[4 : 4+l]
		// value: reserved, family (1 = IPv4), port, address
		if l == 8 && v[1] == 0x01 {
			ip := [4]byte(v[4:8])
			switch typ {
			case stunXORMappedAddr:
				binary.BigEndian.PutUint32(ip[:], binary.BigEndian.Uint32(ip[:])^stunMagic)
				return netip.AddrFrom4(ip), nil
			case stunMappedAddr:
				mapped = netip.AddrFrom4(ip)
			}
		}
		a = a[min(4+(l+3)&^3, len(a)):]
	}
	if mapped.IsValid() {
		return mapped, nil
	}
	return netip.Addr{}, errSTUN
}
