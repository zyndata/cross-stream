package hub

import (
	"context"
	"net/netip"
	"time"

	"github.com/zyndata/cross-stream/internal/crypto"
	"github.com/zyndata/cross-stream/internal/session"
)

// UplinkPoll is how often a handshake with no uplink looks for one again; a
// path added to the client wakes it at once.
const UplinkPoll = 250 * time.Millisecond

// handshakeResult is a valid RESP to the dialer's latest INIT.
type handshakeResult struct {
	resp session.RespPayload
	keys crypto.Keys
	r    respMsg
}

// wake makes a pending handshake wait look again (a path was added, the
// probe interval changed). It never blocks.
func (c *Client) wake() {
	c.init() // SetProbeEvery can run before Run or Enroll has initialised c.kick
	select {
	case c.kick <- struct{}{}:
	default:
	}
}

// handshake sends INITs with backoff until a valid RESP arrives (attempts 0 =
// no limit). Each attempt goes to the next endpoint (Conn) or the current
// uplink. Without an uplink, Run (attempts 0) sends nothing and does not
// count an attempt: it polls every UplinkPoll, is woken by AddPath, and the
// backoff starts over on the first path. Enroll (attempts > 0) counts such a
// pass, so it stays bounded. In Run over the daemon's uplinks (no Conn), a
// path AddPath adds or re-adds while an INIT waits for its RESP gets the
// next INIT soon (see await), at most once per path id in one handshake, so
// a flapping link cannot undo the backoff; Enroll keeps its pace.
func (c *Client) handshake(ctx context.Context, attempts int) (session.RespPayload, crypto.Keys, respMsg, error) {
	init := session.InitPayload{V: session.ProtocolVersion, SW: c.Version, HubName: c.Name, Paths: []int{0}}
	if c.Token != nil {
		s := c.Token.String()
		init.EnrollToken = &s
	}
	d := &session.Dialer{Local: c.Key, Server: c.ServerKey, Payload: init}
	idle := false                 // the last pass found no uplink
	tried := make(map[uint8]bool) // paths that got an INIT because they were added
	jump, next := false, uint8(0) // the next INIT goes on path next
	var added func() bool         // a path for the next INIT was added (nil: not asked)
	if attempts == 0 && c.Conn == nil {
		added = func() bool {
			for !jump {
				id, ok := c.nextAdded()
				if !ok {
					break
				}
				if !tried[id] {
					tried[id], jump, next = true, true, id
				}
			}
			return jump
		}
	}
	for attempts == 0 || d.Attempts() < attempts {
		var (
			pid uint8
			via session.Sender
			ok  bool
		)
		if jump {
			pid, jump = next, false
			via, ok = c.pathVia(pid)
		}
		if !ok {
			c.clearAdded() // the paths added so far are in the uplink's choice
			pid, via, ok = c.uplink()
		}
		if !ok && attempts == 0 {
			if !idle {
				c.Log.Debug("no uplink for the handshake yet")
			}
			idle = true
			res, err := c.await(ctx, d, time.Now(), func() time.Duration { return UplinkPoll }, true, nil)
			if res != nil || err != nil {
				return res.out(err)
			}
			continue
		}
		if idle { // a path after none: the 1/2/4/8 s backoff starts over
			d.Reset()
		}
		idle = false
		init.Paths = []int{int(pid)}
		d.Payload = init
		pkt, err := d.Begin(pid)
		if err != nil {
			return session.RespPayload{}, crypto.Keys{}, respMsg{}, err
		}
		var to netip.AddrPort
		if len(c.Endpoints) > 0 {
			to = c.Endpoints[(d.Attempts()-1)%len(c.Endpoints)]
		}
		sent := time.Now()
		if !ok {
			c.Log.Debug("no uplink for the handshake yet")
		} else if _, err := via.WriteToUDPAddrPort(pkt, to); err != nil {
			c.Log.Warn("send handshake", "to", to, "path", pid, "err", err)
		}
		due := func() time.Duration { return max(d.Wait(), time.Duration(c.probe.Load())) }
		res, err := c.await(ctx, d, sent, due, !ok, added)
		if res != nil || err != nil {
			return res.out(err)
		}
		if jump {
			c.Log.Info("no handshake response yet, retrying on an added path", "to", to, "path", pid,
				"next", next, "attempt", d.Attempts())
			continue
		}
		c.Log.Info("no handshake response, retrying", "to", to, "path", pid, "attempt", d.Attempts())
	}
	return session.RespPayload{}, crypto.Keys{}, respMsg{}, ErrNoResponse
}

// nextAdded returns the oldest path AddPath added since the handshake last
// looked that the client still has, and forgets it and those before it.
func (c *Client) nextAdded() (uint8, bool) {
	c.pmu.Lock()
	defer c.pmu.Unlock()
	for len(c.added) > 0 {
		id := c.added[0]
		c.added = c.added[1:]
		if c.paths[id] != nil {
			return id, true
		}
	}
	return 0, false
}

// clearAdded forgets the paths AddPath added so far.
func (c *Client) clearAdded() {
	c.pmu.Lock()
	c.added = nil
	c.pmu.Unlock()
}

// pathVia returns the sender of a path the client knows.
func (c *Client) pathVia(id uint8) (session.Sender, bool) {
	c.pmu.Lock()
	defer c.pmu.Unlock()
	if p := c.paths[id]; p != nil {
		return p.via, true
	}
	return nil, false
}

// await waits for the RESP to the dialer's latest INIT until the next pass is
// due at from + due(). It returns nil, nil when that time comes. A wake ends
// an empty wait (nothing sent) at once; otherwise it reads due() again and
// only brings the retry forward (leaving DIRECT's probe interval retries
// now, entering it does not stretch a running wait). When added (nil: not
// asked) reports a path added for the next INIT, at the start or on a wake,
// that INIT is due RetryFirst after from at the latest: at once when this
// INIT is that old, else when a RESP over a working path has likely come
// (the next INIT voids this one).
func (c *Client) await(ctx context.Context, d *session.Dialer, from time.Time, due func() time.Duration, empty bool,
	added func() bool) (*handshakeResult, error) {
	wait := func() time.Duration {
		w := due()
		if added != nil && added() {
			w = min(w, session.RetryFirst)
		}
		return w
	}
	deadline := from.Add(wait())
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-timer.C:
			return nil, nil
		case <-c.kick:
			if empty {
				return nil, nil
			}
			if next := from.Add(wait()); next.Before(deadline) {
				deadline = next
				left := time.Until(deadline)
				if left <= 0 {
					return nil, nil
				}
				timer.Reset(left)
			}
		case r := <-c.resps:
			resp, keys, err := d.Finish(r.h, r.msg)
			if err != nil {
				c.Log.Debug("handshake response ignored", "err", err)
				continue
			}
			return &handshakeResult{resp: resp, keys: keys, r: r}, nil
		}
	}
}

// out returns the result as handshake's values (err when res is nil).
func (res *handshakeResult) out(err error) (session.RespPayload, crypto.Keys, respMsg, error) {
	if res == nil {
		return session.RespPayload{}, crypto.Keys{}, respMsg{}, err
	}
	return res.resp, res.keys, res.r, nil
}
