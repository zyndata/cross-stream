package hub

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"time"

	"github.com/zyndata/cross-stream/internal/hub/uplink"
	"github.com/zyndata/cross-stream/internal/wire"
)

// A local link that reaches the internet from the server's own public IP (a
// USB-tethered phone still on the server's home Wi-Fi, the hub on the
// server's LAN) cannot reach the server when that router has no hairpin NAT:
// the path never comes alive. When a path has not been alive for
// CaptiveFailAfter, the hub asks a STUN server through the link for its
// public IPv4 and compares it with the server endpoint's addresses
// (UplinkStatus.SameNetServer). Rechecked every CaptiveRecheck while it
// matches; dropped when the path comes alive or stops. Off with the captive
// probe (-captive-url off).

// serverNetInfo is the last check of one running local path (upMu).
type serverNetInfo struct {
	lp       *localPath // the path it was made for: a restarted path starts over
	checking bool
	checked  time.Time
	same     bool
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
	if d.captiveOff() || d.ctx == nil {
		return
	}
	for _, lp := range lps {
		ni := d.up.serverNet[lp.id]
		if alive[lp.pid] {
			if ni != nil && ni.same {
				d.log.Info("local uplink no longer on the server's network", "uplink", lp.id, "iface", lp.iface)
			}
			delete(d.up.serverNet, lp.id)
			continue
		}
		if lp.badSince.IsZero() || now.Sub(lp.badSince) < CaptiveFailAfter {
			continue
		}
		if ni == nil {
			ni = &serverNetInfo{lp: lp}
			d.up.serverNet[lp.id] = ni
		}
		if ni.checking || (!ni.checked.IsZero() && (!ni.same || now.Sub(ni.checked) < CaptiveRecheck)) {
			continue
		}
		d.mu.Lock()
		uri := lp.ep
		d.mu.Unlock()
		if uri == "" {
			continue
		}
		ni.checking = true
		go func() {
			same, err := d.sameNetAsServer(d.ctx, lp.iface, uri)
			d.upMu.Lock()
			defer d.upMu.Unlock()
			if d.up.serverNet[lp.id] != ni {
				return // the path stopped or came alive meanwhile
			}
			ni.checking, ni.checked = false, now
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

// sameNetLocked reports the check of link id's running path lp (upMu held).
func (d *Daemon) sameNetLocked(id string, lp *localPath) bool {
	ni := d.up.serverNet[id]
	return lp != nil && ni != nil && ni.lp == lp && ni.same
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
