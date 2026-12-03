package bond

import (
	"encoding/binary"
	"time"

	"github.com/zyndata/cross-stream/internal/wire"
)

// Priority lane of reliable payloads (decisions.md [fix 2026-12-03]): a PEP
// connection's setup and the window grants must not wait behind up to
// ReliableBacklogMax of bulk stream data, nor lose a round trip when one
// copy is lost. The peer takes reliable payloads in any order.

// controlOnly reports whether a reliable payload is a few stream control
// frames: OPEN, OPEN_RESULT and WINDOW, at most SmallPacket bytes.
// STREAM_DATA is not, nor STREAM_CLOSE and STREAM_RESET: they follow their
// stream's data. Ahead of data still queued or in flight, a RESET makes the
// peer drop the tail its origin sent before the reset.
func controlOnly(b []byte) bool {
	if len(b) == 0 || len(b) > SmallPacket {
		return false
	}
	for len(b) > 0 {
		if len(b) < wire.FrameHeaderLen {
			return false
		}
		switch wire.FrameType(b[0]) {
		case wire.FrameStreamOpen, wire.FrameStreamOpenResult, wire.FrameStreamWindow:
		default:
			return false
		}
		n := wire.FrameHeaderLen + int(binary.BigEndian.Uint16(b[1:]))
		if n > len(b) {
			return false
		}
		b = b[n:]
	}
	return true
}

// flushRelCtl sends the reliable control payloads, after the priority IP
// packets and before the reliable and IP queues, each with a copy on a
// second path like a critical packet (TCP SYN, DNS). They are never dropped.
func (e *Engine) flushRelCtl(now time.Time) {
	for len(e.relctl) > 0 {
		q := e.relctl[0]
		p := e.pick(now, IPOverhead+len(q.pkt), nil, now.Sub(q.at), false)
		if p == nil {
			return
		}
		e.relctl[0] = queued{}
		e.relctl = e.relctl[1:]
		e.sendNew(now, p, q.pkt, pktClass{critical: true}, false)
	}
	e.relctl = nil
}
