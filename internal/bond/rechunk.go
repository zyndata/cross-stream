package bond

import (
	"time"

	"github.com/zyndata/cross-stream/internal/wire"
)

// Re-chunking of reliable payloads that no path can carry any more: the PEP
// cuts stream data at the tunnel MTU of the moment, and a large-MTU path
// that dies or is re-probed smaller (ReprobeMTU) leaves queued payloads and
// re-sends that fit no path. Reliable payloads are never dropped, so they
// are split into smaller ones instead (decisions.md [fix 2026-12-03]).

// streamDataHeader is the size of a STREAM_DATA frame without its data.
const streamDataHeader = wire.FrameHeaderLen + 12

// reliableFit is the largest outer datagram a reliable payload can count
// on: the largest MTU (MinPathMTU while unprobed) among the live, unguarded
// paths of the first tier pick tries (normal, else overflow: secondary and
// overflow-only normal paths, else backup; in a fallback tier the paths that
// are not overflow-only, as pick takes them). 0 means no such path: nothing
// to fit, wait for one.
func (e *Engine) reliableFit() int {
	var fit, near [3]int // by tier: every live unguarded path, those not overflow-only
	for _, p := range e.order {
		cls, ok := p.dataClass()
		if !ok || p.guarded || p.state == Dead {
			continue
		}
		t := p.tier(cls)
		fit[t] = max(fit[t], p.maxDatagram())
		if !p.overflowOnly {
			near[t] = max(near[t], p.maxDatagram())
		}
	}
	for t, f := range fit {
		switch {
		case f == 0:
		case t > 0 && near[t] > 0:
			return near[t]
		default:
			return f
		}
	}
	return 0
}

// splitReliable cuts a reliable payload into payloads of at most limit
// bytes. STREAM_DATA frames are split into pieces with their offsets (the
// peer places data by offset); other stream frames move whole, in order. ok
// is false when b is not a list of stream frames or holds a frame other
// than STREAM_DATA that is bigger than limit.
func splitReliable(b []byte, limit int) (parts [][]byte, ok bool) {
	if limit <= streamDataHeader {
		return nil, false
	}
	var cur []byte
	for rest := b; len(rest) > 0; {
		if !IsReliable(rest) {
			return nil, false
		}
		f, next, err := wire.ReadFrame(rest)
		if err != nil {
			return nil, false
		}
		raw := rest[:len(rest)-len(next)]
		rest = next
		if len(cur)+len(raw) <= limit {
			cur = append(cur, raw...)
			continue
		}
		d, isData := f.(*wire.StreamData)
		if !isData {
			if len(raw) > limit {
				return nil, false
			}
			parts, cur = append(parts, cur), append([]byte(nil), raw...)
			continue
		}
		off, data := d.Offset, d.Data
		for {
			room := limit - len(cur) - streamDataHeader
			if room < min(len(data), 1) { // not a byte (or an empty frame) fits: next payload
				parts, cur = append(parts, cur), nil
				continue
			}
			n := min(room, len(data))
			if cur, err = wire.AppendFrame(cur, &wire.StreamData{StreamID: d.StreamID, Offset: off, Data: data[:n]}); err != nil {
				return nil, false
			}
			off, data = off+uint64(n), data[n:]
			if len(data) == 0 {
				break
			}
			parts, cur = append(parts, cur), nil
		}
	}
	if len(cur) > 0 {
		parts = append(parts, cur)
	}
	return parts, len(parts) > 0
}

// rechunkQueue splits the queued reliable payloads that do not fit
// reliableFit when the head does not (all were cut for the same MTU).
func (e *Engine) rechunkQueue() {
	fit := e.reliableFit()
	if fit == 0 || IPOverhead+len(e.relq[0].pkt) <= fit {
		return
	}
	if _, ok := splitReliable(e.relq[0].pkt, fit-IPOverhead); !ok {
		return
	}
	out := make([]queued, 0, len(e.relq)+len(e.relq)/2)
	for _, q := range e.relq {
		var parts [][]byte
		ok := false
		if IPOverhead+len(q.pkt) > fit {
			parts, ok = splitReliable(q.pkt, fit-IPOverhead)
		}
		if !ok {
			out = append(out, q)
			continue
		}
		e.relBytes -= len(q.pkt)
		for _, b := range parts {
			out = append(out, queued{pkt: b, at: q.at})
			e.relBytes += len(b)
		}
	}
	e.relq = out
}

// rechunkResend splits a reliable re-send that does not fit reliableFit.
// The first piece keeps sp's seq, so the peer's reorder buffer sees that
// seq filled (whichever copy arrives: the peer's PEP places data by offset
// and drops what it has); the other pieces go to the front of the reliable
// queue as new payloads.
func (e *Engine) rechunkResend(now time.Time, sp *sentPacket) {
	fit := e.reliableFit()
	if fit == 0 || IPOverhead+len(sp.pkt) <= fit {
		return
	}
	parts, ok := splitReliable(sp.pkt, fit-IPOverhead)
	if !ok {
		return
	}
	sp.pkt = parts[0] // a new slice: copies already sent keep their bytes
	front := make([]queued, 0, len(parts)-1+len(e.relq))
	for _, b := range parts[1:] {
		front = append(front, queued{pkt: b, at: now})
		e.relBytes += len(b)
	}
	e.relq = append(front, e.relq...)
}
