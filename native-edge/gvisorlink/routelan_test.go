package gvisorlink

import (
	"bytes"
	"encoding/binary"
	"net/netip"
	"testing"
	"time"

	"gamebond.local/nativeedge/gatewaycfg"
	"gamebond.local/nativeedge/lan"
	"github.com/Dankular/GameBond.Core/bond"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/header"
)

var (
	routedDevice   = netip.MustParseAddr("10.77.0.50")
	routedExit     = netip.MustParseAddr("10.77.0.1")
	routedClient   = netip.MustParseAddr("10.77.0.2")
	routedInternet = netip.MustParseAddr("8.8.8.8")
)

type routedHarness struct {
	*Link
	lanOut chan []byte
	bondTx chan bond.QueuedPacket
}

// newRoutedLink builds a provisioned link with the routed LAN on. classify may be nil.
func newRoutedLink(t *testing.T, routeLAN bool, classify func([]byte, time.Time) (bond.QueuedPacket, bool)) *routedHarness {
	t.Helper()
	h := &routedHarness{lanOut: make(chan []byte, 32), bondTx: make(chan bond.QueuedPacket, 32)}
	l, err := New(Options{ClientIP: netip.MustParseAddr("10.200.0.2"),
		Send: func(q bond.QueuedPacket) bool {
			h.bondTx <- q
			return true
		},
		DeliverIP: func([]byte) {},
		LANWrite:  func(f []byte) { h.lanOut <- append([]byte(nil), f...) },
		DHCP: &DHCPConfig{Reservations: []lan.Reservation{{MAC: ps5MAC, IP: routedDevice, Name: "ps5"}},
			DNS: []netip.Addr{netip.MustParseAddr("1.1.1.1")}, LeaseSeconds: 600},
		RouteLAN: routeLAN, ClassifyFrame: classify})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(l.Close)
	h.Link = l
	provision(t, l)
	if err := l.stack.AddStaticNeighbor(bondNIC, header.IPv4ProtocolNumber, tcpip.AddrFrom4(routedExit.As4()), tcpip.LinkAddress(string(peerMAC))); err != nil {
		t.Fatalf("neighbor: %s", err)
	}
	return h
}

func deviceFrame(dstMAC []byte, src [6]byte, ip []byte) []byte {
	f := append(append([]byte(nil), dstMAC...), src[:]...)
	f = append(f, 0x08, 0x00)
	return append(f, ip...)
}

func arpRequestFrame(senderMAC [6]byte, sender, target netip.Addr) []byte {
	f := make([]byte, 42)
	copy(f[0:6], []byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff})
	copy(f[6:12], senderMAC[:])
	binary.BigEndian.PutUint16(f[12:14], 0x0806)
	binary.BigEndian.PutUint16(f[14:16], 1)
	binary.BigEndian.PutUint16(f[16:18], 0x0800)
	f[18], f[19] = 6, 4
	binary.BigEndian.PutUint16(f[20:22], 1)
	copy(f[22:28], senderMAC[:])
	s, d := sender.As4(), target.As4()
	copy(f[28:32], s[:])
	copy(f[38:42], d[:])
	return f
}

func TestRoutedLANAnswersTheGatewayWithTheLANMAC(t *testing.T) {
	h := newRoutedLink(t, true, nil)
	reply, handled := h.HandleLANFrame(arpRequestFrame(ps5MAC, routedDevice, routedExit))
	if !handled || len(reply) != 42 {
		t.Fatalf("the gateway ARP must be answered locally, handled=%v len=%d", handled, len(reply))
	}
	if !bytes.Equal(reply[6:12], lanMACBytes) || !bytes.Equal(reply[22:28], lanMACBytes) || !bytes.Equal(reply[0:6], ps5MAC[:]) {
		t.Fatalf("reply must come from the LAN NIC MAC to the asker: %x", reply)
	}
	if !bytes.Equal(reply[28:32], routedExit.AsSlice()) || !bytes.Equal(reply[38:42], routedDevice.AsSlice()) {
		t.Fatalf("reply must say the gateway address is at the LAN MAC: %x", reply)
	}
	// ARP for somebody else, or from outside the segment, is left to the bridge.
	if _, handled := h.HandleLANFrame(arpRequestFrame(ps5MAC, routedDevice, netip.MustParseAddr("10.77.0.99"))); handled {
		t.Fatal("ARP for another host must stay with the bridge")
	}
	if _, handled := h.HandleLANFrame(arpRequestFrame(ps5MAC, netip.MustParseAddr("192.168.9.9"), routedExit)); handled {
		t.Fatal("ARP from outside the segment must stay with the bridge")
	}
}

func TestRoutedLANIsOffByDefault(t *testing.T) {
	h := newRoutedLink(t, false, nil)
	if _, handled := h.HandleLANFrame(arpRequestFrame(ps5MAC, routedDevice, routedExit)); handled {
		t.Fatal("without RouteLAN the exit's gateway must keep answering")
	}
	frame := deviceFrame(lanMACBytes, ps5MAC, udpIPv4(routedDevice, routedInternet, 40000, 53, []byte("q")))
	if _, handled := h.HandleLANFrame(frame); handled {
		t.Fatal("without RouteLAN a device frame must keep crossing the bond as Ethernet")
	}
	if _, ok := h.Status()["routed_lan"]; ok {
		t.Fatal("status must not report a routed LAN that is off")
	}
}

// The core of the mode: a device's packet leaves the bond NIC as the client's segment address with the device's own
// policy, and the reply comes back to the device's own address and MAC.
func TestRoutedLANMasqueradesAndReturnsToTheDevice(t *testing.T) {
	var classified int
	h := newRoutedLink(t, true, func(frame []byte, _ time.Time) (bond.QueuedPacket, bool) {
		classified++
		return bond.QueuedPacket{Flow: "device-flow", Priority: true, Replicate: true, Tag: 46}, true
	})
	frame := deviceFrame(lanMACBytes, ps5MAC, udpIPv4(routedDevice, routedInternet, 40000, 3074, []byte("game")))
	if _, handled := h.HandleLANFrame(frame); !handled {
		t.Fatal("a device packet addressed to the gateway MAC must be routed by the client")
	}
	var q bond.QueuedPacket
	var out []byte
	select {
	case q = <-h.bondTx:
		f, ok := bond.UnwrapFrame(q.Payload)
		if !ok {
			t.Fatal("the packet was not an Ethernet frame")
		}
		out = ethernetIPv4Payload(f)
	case <-time.After(time.Second):
		t.Fatal("nothing left the bond NIC")
	}
	if out == nil || !bytes.Equal(out[12:16], routedClient.AsSlice()) || !bytes.Equal(out[16:20], routedInternet.AsSlice()) {
		t.Fatalf("the exit must see the client's segment address, got %v -> %v", out[12:16], out[16:20])
	}
	if !q.Priority || !q.Replicate || q.Tag != 46 {
		t.Fatalf("the device's policy must follow the packet through NAT: %+v", q)
	}
	if classified != 1 {
		t.Fatalf("expected one classification, got %d", classified)
	}
	natPort := binary.BigEndian.Uint16(out[20:22])

	reply := udpIPv4(routedInternet, routedClient, 3074, natPort, []byte("state"))
	back := append(append(append([]byte(nil), bondMACBytes...), peerMAC...), 0x08, 0x00)
	h.ReceiveEthernet(append(back, reply...))
	deadline := time.After(time.Second)
	for {
		select {
		case f := <-h.lanOut:
			ip := ethernetIPv4Payload(f)
			if ip == nil {
				continue // the gateway announcement
			}
			if !bytes.Equal(f[0:6], ps5MAC[:]) {
				t.Fatalf("the reply must go to the device's MAC, got %x", f[0:6])
			}
			if !bytes.Equal(ip[16:20], routedDevice.AsSlice()) || binary.BigEndian.Uint16(ip[22:24]) != 40000 || !bytes.Equal(ip[12:16], routedInternet.AsSlice()) {
				t.Fatalf("the reply was not translated back to the device: %x", ip)
			}
		case <-deadline:
			t.Fatal("the reply never reached the LAN")
		}
		break
	}
	routed, _ := h.Status()["routed_lan"].(map[string]any)
	if routed == nil || routed["frames"].(uint64) != 1 {
		t.Fatalf("status must count the routed frame: %v", h.Status())
	}
}

func TestRoutedLANLeavesOtherFramesToTheBridge(t *testing.T) {
	h := newRoutedLink(t, true, nil)
	cases := map[string][]byte{
		"on-link destination":    deviceFrame(lanMACBytes, ps5MAC, udpIPv4(routedDevice, netip.MustParseAddr("10.77.0.60"), 1, 2, []byte("x"))),
		"exit MAC (stale cache)": deviceFrame(peerMAC, ps5MAC, udpIPv4(routedDevice, routedInternet, 1, 2, []byte("x"))),
		"source outside segment": deviceFrame(lanMACBytes, ps5MAC, udpIPv4(netip.MustParseAddr("192.168.9.9"), routedInternet, 1, 2, []byte("x"))),
		"broadcast":              deviceFrame([]byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff}, ps5MAC, udpIPv4(routedDevice, routedInternet, 1, 2, []byte("x"))),
	}
	for name, frame := range cases {
		if _, handled := h.HandleLANFrame(frame); handled {
			t.Errorf("%s must keep taking the bridge path", name)
		}
	}
	select {
	case <-h.bondTx:
		t.Fatal("nothing may leave the bond NIC for frames the router did not claim")
	case <-time.After(100 * time.Millisecond):
	}
}

func TestRoutedLANRoutesPutTheExitOnTheBondAndTheRestOfTheSegmentBehindTheLAN(t *testing.T) {
	prefix := netip.MustParsePrefix("10.77.0.0/24")
	def := composeRoutes(nil, nil, routedExit)
	got := withRoutedLAN(def, prefix, routedExit)
	if len(got) != 3 || got[0].NIC != bondNIC || got[0].Destination.Prefix() != 32 || got[1].NIC != lanNIC || got[1].Destination.Prefix() != 24 {
		t.Fatalf("exit host route first, then the segment behind the LAN NIC: %+v", got)
	}
	if got[2].NIC != bondNIC || got[2].Destination.Prefix() != 0 {
		t.Fatalf("the default route stays last: %+v", got[2])
	}
}

func TestRoutedLANAnnouncesTheGateway(t *testing.T) {
	h := newRoutedLink(t, true, nil)
	select {
	case f := <-h.lanOut:
		if len(f) != 42 || binary.BigEndian.Uint16(f[12:14]) != 0x0806 || !bytes.Equal(f[6:12], lanMACBytes) || !bytes.Equal(f[28:32], routedExit.AsSlice()) {
			t.Fatalf("expected a gratuitous ARP for the gateway from the LAN MAC: %x", f)
		}
	case <-time.After(time.Second):
		t.Fatal("no gratuitous ARP after provisioning")
	}
}

// The live gateway-config (HomeNet) installs its own NAT table with a masquerading wan zone on the bond NIC. A routed
// device must still leave as the client's segment address under that table, and a port forward onto a routed device
// must leave through the LAN NIC.
func TestRoutedLANWorksUnderTheAppliedGatewayConfig(t *testing.T) {
	h := newRoutedLink(t, true, nil)
	cfg := &gatewaycfg.Config{Version: 1, Firewall: &gatewaycfg.Firewall{
		Defaults: gatewaycfg.FirewallDefaults{Input: "accept", Forward: "accept", Output: "accept"},
		Zones: []gatewaycfg.Zone{
			{Name: "lan", NICs: []string{"lan"}, Input: "accept", Forward: "accept"},
			{Name: "wan", NICs: []string{"bond"}, Input: "accept", Forward: "accept", Masq: true, MSSClamp: true},
		},
		Forwardings: []gatewaycfg.Forwarding{{Src: "lan", Dest: "wan"}},
		NAT:         []gatewaycfg.NATRule{{ID: "default-masq", Name: "Masquerade lan to wan", Enabled: true, Type: "masquerade", SrcZone: "lan", DestZone: "wan"}},
	}}
	ap := NewFirewallApplier(h.Link)
	mustApply(t, ap, cfg)
	frame := deviceFrame(lanMACBytes, ps5MAC, udpIPv4(routedDevice, routedInternet, 40001, 3074, []byte("game")))
	if _, handled := h.HandleLANFrame(frame); !handled {
		t.Fatal("routed frame must be claimed under an applied config")
	}
	select {
	case q := <-h.bondTx:
		f, _ := bond.UnwrapFrame(q.Payload)
		ip := ethernetIPv4Payload(f)
		if ip == nil || !bytes.Equal(ip[12:16], routedClient.AsSlice()) {
			t.Fatalf("applied config must still masquerade the device to the segment address: %x", ip)
		}
	case <-time.After(time.Second):
		t.Fatal("nothing left the bond NIC under the applied config")
	}
}

// An exit-forwarded connection (a port forward on the client's gateway config, destination the client's segment address)
// must reach a routed device through the LAN NIC at the device's own MAC, and its reply must go back out the bond.
func TestPortForwardOntoARoutedDevice(t *testing.T) {
	h := newRoutedLink(t, true, nil)
	cfg := &gatewaycfg.Config{Version: 1, Firewall: &gatewaycfg.Firewall{
		Defaults: gatewaycfg.FirewallDefaults{Input: "accept", Forward: "accept", Output: "accept"},
		Zones: []gatewaycfg.Zone{
			{Name: "lan", NICs: []string{"lan"}, Input: "accept", Forward: "accept"},
			{Name: "wan", NICs: []string{"bond"}, Input: "accept", Forward: "accept", Masq: true},
		},
		Forwardings: []gatewaycfg.Forwarding{{Src: "lan", Dest: "wan"}, {Src: "wan", Dest: "lan"}},
		NAT:         []gatewaycfg.NATRule{{ID: "m", Name: "m", Enabled: true, Type: "masquerade", SrcZone: "lan", DestZone: "wan"}},
		PortForwards: []gatewaycfg.PortForward{{ID: "pf", Name: "ps5", Enabled: true, SrcZone: "wan", Proto: "udp",
			SrcDPort: "3074", DestIP: routedDevice.String(), DestPort: "3074"}},
	}}
	mustApply(t, NewFirewallApplier(h.Link), cfg)
	// The device speaks first, so its MAC is known to the stack.
	h.HandleLANFrame(deviceFrame(lanMACBytes, ps5MAC, udpIPv4(routedDevice, routedInternet, 40002, 53, []byte("hello"))))
	<-h.bondTx
	peer := netip.MustParseAddr("203.0.113.9")
	in := udpIPv4(peer, routedClient, 50000, 3074, []byte("join"))
	back := append(append(append([]byte(nil), bondMACBytes...), peerMAC...), 0x08, 0x00)
	h.ReceiveEthernet(append(back, in...))
	deadline := time.After(time.Second)
	for {
		select {
		case f := <-h.lanOut:
			ip := ethernetIPv4Payload(f)
			if ip == nil {
				continue // gateway announcement
			}
			if !bytes.Equal(f[0:6], ps5MAC[:]) || !bytes.Equal(ip[16:20], routedDevice.AsSlice()) || binary.BigEndian.Uint16(ip[22:24]) != 3074 {
				t.Fatalf("forward must reach the device at its MAC and address: dst %x %v:%d", f[0:6], ip[16:20], binary.BigEndian.Uint16(ip[22:24]))
			}
			reply := deviceFrame(lanMACBytes, ps5MAC, udpIPv4(routedDevice, peer, 3074, 50000, []byte("ok")))
			h.HandleLANFrame(reply)
			select {
			case q := <-h.bondTx:
				fr, _ := bond.UnwrapFrame(q.Payload)
				out := ethernetIPv4Payload(fr)
				if out == nil || !bytes.Equal(out[12:16], routedClient.AsSlice()) || !bytes.Equal(out[16:20], peer.AsSlice()) || binary.BigEndian.Uint16(out[20:22]) != 3074 {
					t.Fatalf("the device's reply must leave as the forwarded address to the peer: %x", out)
				}
			case <-time.After(time.Second):
				t.Fatal("the device's reply never left the bond")
			}
			return
		case <-deadline:
			t.Fatal("the forwarded packet never reached the LAN")
		}
	}
}
