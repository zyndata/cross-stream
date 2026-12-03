package hub

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"time"

	"github.com/zyndata/cross-stream/internal/bond"
	"github.com/zyndata/cross-stream/internal/hub/uplink"
	"github.com/zyndata/cross-stream/internal/wire"
)

// A local link that reaches the internet from the server's own public IP (a
// USB-tethered phone still on the server's home Wi-Fi, the hub on the
// server's LAN) cannot reach the server when that router has no hairpin NAT:
// the path never comes alive. When a path has not been alive for
// ServerNetAfter (see serverNetFrom) or CaptiveFailAfter, the hub asks a
// STUN server through the link for its public IPv4 and compares it with the
// server endpoint's addresses (UplinkStatus.SameNetServer). A check before
// CaptiveFailAfter is followed by one at CaptiveFailAfter; rechecked every
// CaptiveRecheck while it matches; dropped when the path comes alive or
// stops, and never shown for an ALIVE path. Off with the captive probe
// (-captive-url off).

// ServerNetAfter is how long a path waits, not alive, before its public IP
// is checked when it has not been ALIVE since it started or is a phone's
// tether: past a first handshake that is merely slow (cold LTE: 1–3 s; a
// link on another network is never flagged anyway).
const ServerNetAfter = 3 * time.Second

// serverNetInfo is the last check of one running local path (upMu).
type serverNetInfo struct {
	lp       *localPath // the path it was made for: a restarted path starts over
	checking bool
	checked  time.Time
	same     bool
	retry    bool // the last check was before CaptiveFailAfter: once more then
}

// serverNetHint is the xs-hubctl status warning (terminal tools: English).
const serverNetHint = "reaches the internet from the server's own public IP and the router does not loop it back (no hairpin NAT): " +
	"connect it to another network (a phone: turn its Wi-Fi off)"

func (d *Daemon) publicIPVia(ctx context.Context, iface string) (netip.Addr, error) {
	if d.cfg.PublicIP != nil {
		return d.cfg.PublicIP(ctx, iface)
	}
	return uplink.PublicIP(ctx, uplink.DefaultSTUN, d.cfg.UplinkControl(iface))
}

// serverNetTickLocked checks the paths that do not come alive (upMu held;
// run after captiveTickLocked, which keeps badSince).
func (d *Daemon) serverNetTickLocked(lps []*localPath, alive map[uint8]bool, now time.Time) {
	for id, ni := range d.up.serverNet {
		if !slices.Contains(lps, ni.lp) {
			delete(d.up.serverNet, id)
		}
	}
	if c := d.client.Load(); c != d.up.netClient {
		d.up.netClient, d.up.netClientSince = c, now
	}
	off := d.captiveOff() || d.ctx == nil
	for _, lp := range lps {
		ni := d.up.serverNet[lp.id]
		if alive[lp.pid] {
			lp.wasAlive = true
			if ni != nil && ni.same {
				d.log.Info("local uplink no longer on the server's network", "uplink", lp.id, "iface", lp.iface)
			}
			delete(d.up.serverNet, lp.id)
			continue
		}
		if off || !serverNetDue(lp, ni, d.serverNetFrom(lp), now) {
			continue
		}
		if ni == nil {
			ni = &serverNetInfo{lp: lp}
			d.up.serverNet[lp.id] = ni
		}
		d.mu.Lock()
		uri := lp.ep
		d.mu.Unlock()
		if uri == "" {
			continue
		}
		early := now.Sub(lp.badSince) < CaptiveFailAfter
		ni.checking = true
		go func() {
			same, err := d.sameNetAsServer(d.ctx, lp.iface, uri)
			d.upMu.Lock()
			defer d.upMu.Unlock()
			if d.up.serverNet[lp.id] != ni {
				return // the path stopped or came alive meanwhile
			}
			ni.checking, ni.checked, ni.retry = false, now, early
			if err != nil {
				d.log.Debug("local uplink public IP check", "uplink", lp.id, "iface", lp.iface, "err", err)
				return
			}
			if same && !ni.same {
				d.log.Warn("local uplink "+serverNetHint, "uplink", lp.id, "iface", lp.iface)
			}
			ni.same = same
		}()
	}
}

// serverNetFrom is when ServerNetAfter starts for lp, not alive now (upMu
// held; zero: CaptiveFailAfter only). A path that was ALIVE waits
// CaptiveFailAfter, so a server restart or a short drop of the hub on the
// server's LAN with hairpin NAT does not flash the warning, except a
// phone's USB tether: the phone's Wi-Fi turned on changes its upstream under
// the same interface and address, and its path, ALIVE until then, just
// dies. Counted from the first tick that saw the tunnel client: a hub start
// (BONDED ~4 s after it) is not a path slow to connect.
func (d *Daemon) serverNetFrom(lp *localPath) time.Time {
	if d.up.netClient == nil || (lp.wasAlive && !phoneTether(lp.kind, d.up.present[lp.id].Driver)) {
		return time.Time{}
	}
	if lp.badSince.After(d.up.netClientSince) {
		return lp.badSince
	}
	return d.up.netClientSince
}

// phoneTetherDrivers are the kernel drivers of a phone's USB tether (Android
// RNDIS or NCM, iPhone). A USB Ethernet adapter or dock (r8152, ax88179,
// cdc_ether) is KindUSB too but is a wired link: it waits CaptiveFailAfter.
var phoneTetherDrivers = []string{"rndis_host", "cdc_ncm", "ipheth"}

// phoneTether reports a link that shares a phone's connection over USB: the
// phone's Wi-Fi when it is on, its mobile data otherwise. Bluetooth tethers
// are left out: a Bluetooth link is a backup by default and its path sleeps
// when idle, which counts as not alive here.
func phoneTether(k uplink.Kind, driver string) bool {
	return k == uplink.KindUSB && slices.Contains(phoneTetherDrivers, driver)
}

// serverNetDue reports whether the public IP of lp, not alive now, is to be
// checked (ni: its last check, nil = none; from: serverNetFrom).
func serverNetDue(lp *localPath, ni *serverNetInfo, from, now time.Time) bool {
	if lp.badSince.IsZero() || (ni != nil && ni.checking) {
		return false
	}
	bad := now.Sub(lp.badSince)
	switch {
	case ni == nil || ni.checked.IsZero():
		return bad >= CaptiveFailAfter || (!from.IsZero() && now.Sub(from) >= ServerNetAfter)
	case ni.same:
		return now.Sub(ni.checked) >= CaptiveRecheck
	default: // a clean or failed result: once more at CaptiveFailAfter if it was early
		return ni.retry && bad >= CaptiveFailAfter
	}
}

// sameNetAsServer reports whether iface reaches the internet from one of
// the addresses of the server endpoint uri.
func (d *Daemon) sameNetAsServer(ctx context.Context, iface, uri string) (bool, error) {
	ep, err := wire.ParseEndpoint(uri)
	if err != nil {
		return false, err
	}
	ctx, cancel := context.WithTimeout(ctx, 2*uplink.ProbeTimeout)
	defer cancel()
	var server []netip.Addr
	if a, err := netip.ParseAddr(ep.Host); err == nil {
		server = []netip.Addr{a.Unmap()}
	} else if server, err = net.DefaultResolver.LookupNetIP(ctx, "ip4", ep.Host); err != nil {
		return false, fmt.Errorf("resolve %s: %w", ep.Host, err)
	}
	pub, err := d.publicIPVia(ctx, iface)
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(server, func(a netip.Addr) bool { return a.Unmap() == pub.Unmap() }), nil
}

// sameNetLocked reports the check of link id's running path lp, whose bond
// path is p (upMu held). An ALIVE path reaches the server: a check that
// ended just after it came alive is dropped on the next tick, not shown.
func (d *Daemon) sameNetLocked(id string, lp *localPath, p bond.PathStats) bool {
	ni := d.up.serverNet[id]
	return lp != nil && ni != nil && ni.lp == lp && ni.same && p.State != bond.Alive.String()
}

// serverNetWarnings are the status warnings of links on the server's network.
func serverNetWarnings(uplinks []UplinkStatus) []string {
	var out []string
	for _, u := range uplinks {
		if u.SameNetServer {
			out = append(out, fmt.Sprintf("local link %s %s", u.Name, serverNetHint))
		}
	}
	return out
}
