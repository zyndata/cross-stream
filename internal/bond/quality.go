package bond

import "time"

// Path quality guards (docs/openmptcprouter-notes.md, phase 10, review #26).
const (
	// A path is far from the best path when its srtt is above GuardFactor ×
	// the best path's srtt, or above GuardRTT while the best path is below
	// it; it stays far until it is below GuardRelease of that limit (the
	// phase 10 guard). A far path is guarded (no new data, not in the
	// reorder hold) when it is also more than GuardEnterMargin above the
	// best path's srtt, again released below GuardRelease of the limit;
	// otherwise it is overflow-only: new data only while the normal paths
	// are saturated, like a secondary path, so a fast path with room keeps
	// every packet. The margin matters below an 87.5 ms best path: a
	// guarded path carries nothing and keeps its idle RTT while the best
	// path's srtt is its loaded one, so next to a 15 ms link the ratio alone
	// kept 55–150 ms relays out for good (review #26).
	//
	// GuardMargin is the RTT spread at which holdTime reaches MaxHold.
	// GuardEnterMargin = GuardMargin / GuardRelease (175 ms, the spread 3 ×
	// an 87.5 ms best allows), so the release limit is 0.8 × the best path's
	// srtt + GuardMargin: an idle path about GuardMargin above the best one
	// is released, and its srtt under load does not guard it again.
	GuardMargin      = (MaxHold - holdSpreadSlack) / 2
	GuardEnterMargin = GuardMargin * 5 / 4
	GuardRTT         = 500 * time.Millisecond
	GuardFactor      = 3
	GuardRelease     = 0.8
	// FlapWindow: a path that dies this soon after it came back needs twice
	// the PONGs next time (PongsToAlive → … → MaxPongsToAlive); FlapReset of
	// stable life resets it.
	FlapWindow      = 30 * time.Second
	FlapReset       = 5 * time.Minute
	MaxPongsToAlive = 12
)

// updateGuards recomputes which paths are guarded and which take only the
// overflow.
func (e *Engine) updateGuards() {
	// The reference is the fastest path that carries data now: an ALIVE
	// path of the best class in use. A sleeping backup or a SUSPECT path
	// with a low RTT must not get the working paths guarded.
	var best time.Duration
	found := false
	top := 3
	for _, p := range e.order {
		if cls, ok := p.dataClass(); ok && p.state == Alive && p.rtt.has {
			top = min(top, classRank(cls))
		}
	}
	for _, p := range e.order {
		cls, ok := p.dataClass()
		if !ok || p.state != Alive || !p.rtt.has || classRank(cls) != top {
			continue
		}
		if !found || p.rtt.srtt < best {
			best, found = p.rtt.srtt, true
		}
	}
	for _, p := range e.order {
		if !found || p.state == Dead || !p.rtt.has {
			p.guarded, p.overflowOnly = false, false
			continue
		}
		s := p.rtt.srtt
		// guarded implies far (its limits are never lower), so a path that
		// was guarded or overflow-only was far.
		far := s > best && s > guardLimit(best, 0, p.guarded || p.overflowOnly)
		if !p.takesOverflow(top) {
			// A far path of a lower class (a backup next to a normal path)
			// gets no data anyway: guarded as before review #26, so it stays
			// out of the reorder hold.
			p.guarded, p.overflowOnly = far, false
			continue
		}
		p.guarded = s > best && s > guardLimit(best, GuardEnterMargin, p.guarded)
		p.overflowOnly = far && !p.guarded
	}
}

// takesOverflow reports whether p can carry the overflow while top is the
// best class in use: a path of that class, or a secondary path next to
// normal ones.
func (p *path) takesOverflow(top int) bool {
	cls, ok := p.dataClass()
	if !ok {
		return false
	}
	r := classRank(cls)
	return r == top || top == 0 && r == 1
}

// splitOverflow splits the paths of a fallback tier (no normal path can
// send: secondary, else backup) into the ones that take every packet and the
// overflow-only ones, so a far path takes only the overflow whatever class is
// in use. With no near path left, all of them take every packet.
func splitOverflow(ps []*path) (first, overflow []*path) {
	for _, p := range ps {
		if p.overflowOnly {
			overflow = append(overflow, p)
		} else {
			first = append(first, p)
		}
	}
	if len(first) == 0 {
		return ps, nil
	}
	return first, overflow
}

// guardLimit is the srtt above which a path is far from a best path at
// best (margin 0) or guarded (margin GuardEnterMargin); held: the path is
// far or guarded now, so it is released below GuardRelease of the limit.
func guardLimit(best, margin time.Duration, held bool) time.Duration {
	limit := max(GuardFactor*best, best+margin)
	if best <= GuardRTT {
		limit = min(limit, GuardRTT)
	}
	if held {
		limit = time.Duration(float64(limit) * GuardRelease)
	}
	return limit
}

// tier is the scheduler tier of a path of class cls: normal, overflow
// (secondary, or a normal path far from the best one) or backup.
func (p *path) tier(cls Priority) int {
	if cls == Normal && p.overflowOnly {
		return 1
	}
	return classRank(cls)
}

// classRank orders the priorities the way the scheduler tries them.
func classRank(c Priority) int {
	switch c {
	case Normal:
		return 0
	case Secondary:
		return 1
	}
	return 2
}

// pongsToAlive is how many PONGs in a row bring p back from DEAD.
func (p *path) pongsToAlive() int {
	if p.pongsNeeded == 0 {
		return PongsToAlive
	}
	return p.pongsNeeded
}

// noteDeath doubles the PONGs p needs next time if it died soon after it
// came back (anti-flap).
func (p *path) noteDeath(now time.Time) {
	if !p.aliveSince.IsZero() && now.Sub(p.aliveSince) < FlapWindow {
		p.pongsNeeded = min(2*p.pongsToAlive(), MaxPongsToAlive)
	}
	p.aliveSince, p.died = time.Time{}, true
}

// noteStable resets the anti-flap penalty after FlapReset alive.
func (p *path) noteStable(now time.Time) {
	if p.pongsNeeded != 0 && !p.aliveSince.IsZero() && now.Sub(p.aliveSince) >= FlapReset {
		p.pongsNeeded = 0
	}
}
