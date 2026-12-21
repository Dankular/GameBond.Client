package pppoeline

import (
	"context"
	"fmt"
	"net/netip"
	"time"

	"gamebond.local/nativeedge/uplink"
	"github.com/Dankular/GameBond.Core/pppoe"
)

// OpenFunc opens raw Ethernet access for a line (platform specific).
type OpenFunc func(Line) (pppoe.FrameIO, error)

// Status is one line's live state for the dashboard.
type Status struct {
	Slot    int      `json:"slot"`
	State   string   `json:"state"`
	Local   string   `json:"local,omitempty"`
	Peer    string   `json:"peer,omitempty"`
	DNS     []string `json:"dns,omitempty"`
	MTU     int      `json:"mtu,omitempty"`
	IPv6    bool     `json:"ipv6,omitempty"`
	Reason  string   `json:"reason,omitempty"`
	Retries int64    `json:"attempts"`
}

type runLine struct {
	cfg Line
	cli *pppoe.Client
	net *pppoe.UDPNet
}

// Manager owns the sessions of all PPPoE lines.
type Manager struct {
	lines  map[string]*runLine
	bySlot map[int]*runLine
	change chan struct{}
}

// Start opens every line and starts its session. It returns before any session
// is up; use Up or Changes to follow them.
func Start(ctx context.Context, lines []Line, open OpenFunc, logf func(string, ...any)) (*Manager, error) {
	m := &Manager{lines: map[string]*runLine{}, bySlot: map[int]*runLine{}, change: make(chan struct{}, 1)}
	if logf == nil {
		logf = func(string, ...any) {}
	}
	for _, l := range lines {
		if _, dup := m.bySlot[l.Slot]; dup {
			return nil, fmt.Errorf("pppoe: slot %d configured twice", l.Slot)
		}
		auth, err := ParseAuth(l.Auth)
		if err != nil {
			return nil, err
		}
		io, err := open(l)
		if err != nil {
			return nil, fmt.Errorf("pppoe slot %d: %w", l.Slot, err)
		}
		slot := l.Slot
		cli, err := pppoe.NewClient(pppoe.Config{
			IO: io, Username: l.Username, Password: l.Password, Auth: auth,
			ServiceName: l.ServiceName, ACName: l.ACName, VLAN: uint16(l.VLAN), MTU: l.MTU, IPv6: l.IPv6,
			EchoInterval: time.Duration(l.EchoMS) * time.Millisecond,
			Log:          func(f string, a ...any) { logf("pppoe slot %d: "+f, append([]any{slot}, a...)...) },
		})
		if err != nil {
			io.Close()
			return nil, fmt.Errorf("pppoe slot %d: %w", l.Slot, err)
		}
		r := &runLine{cfg: l, cli: cli, net: pppoe.NewUDPNet(ctx, cli)}
		m.lines[ID(l.Slot)], m.bySlot[l.Slot] = r, r
		go func() { _ = cli.Run(ctx); io.Close() }()
		go func() {
			for {
				select {
				case ev := <-cli.Events():
					logf("pppoe slot %d: %s %s", slot, ev.State, ev.Reason)
					select {
					case m.change <- struct{}{}:
					default:
					}
				case <-ctx.Done():
					return
				}
			}
		}()
	}
	return m, nil
}

// Changes signals (coalesced) that some line changed state.
func (m *Manager) Changes() <-chan struct{} { return m.change }

// Has reports whether the slot is a PPPoE line.
func (m *Manager) Has(slot int) bool { _, ok := m.bySlot[slot]; return ok }

// Up reports whether the slot's session has an IPv4 address.
func (m *Manager) Up(slot int) bool {
	r := m.bySlot[slot]
	if r == nil {
		return false
	}
	st, l := r.cli.State()
	return st == pppoe.StateUp && l.IPv4
}

// Open implements client.Config.OpenVirtual: a new socket on the line.
func (m *Manager) Open(id string) (uplink.Conn, error) {
	r := m.lines[id]
	if r == nil {
		return nil, fmt.Errorf("pppoe: unknown line %q", id)
	}
	return r.net.ListenUDP(0)
}

// Status snapshots every line.
func (m *Manager) Status() []Status {
	var out []Status
	for slot, r := range m.bySlot {
		st, l := r.cli.State()
		s := Status{Slot: slot, State: st.String(), Retries: r.cli.Attempts(), MTU: l.MTU, IPv6: l.IPv6}
		if l.IPv4 {
			s.Local, s.Peer = l.Local.String(), l.Peer.String()
		}
		for _, d := range l.DNS {
			s.DNS = append(s.DNS, d.String())
		}
		out = append(out, s)
	}
	return out
}

// LocalAddr returns the slot's session address while up.
func (m *Manager) LocalAddr(slot int) (netip.Addr, bool) {
	r := m.bySlot[slot]
	if r == nil {
		return netip.Addr{}, false
	}
	if _, l := r.cli.State(); l.IPv4 {
		return l.Local, true
	}
	return netip.Addr{}, false
}
