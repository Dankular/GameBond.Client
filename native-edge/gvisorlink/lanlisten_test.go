package gvisorlink

import (
	"bytes"
	"encoding/binary"
	"testing"
	"time"

	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/header"
)

// A bridged device opens a TCP connection to the client's segment address; the listener accepts it and the
// SYN-ACK goes back out the LAN NIC at the device's MAC. Without a listener the NIC stays silent to TCP.
func TestListenLANAcceptsADevicesConnection(t *testing.T) {
	h := newRoutedLink(t, false, nil)
	if err := h.stack.AddStaticNeighbor(lanNIC, header.IPv4ProtocolNumber, tcpip.AddrFrom4(routedDevice.As4()), tcpip.LinkAddress(string(ps5MAC[:]))); err != nil {
		t.Fatal(err)
	}
	syn := deviceFrame(lanMACBytes, ps5MAC, tcpIPv4(routedDevice, routedClient, 41000, 8085, 0x02))
	if _, handled := h.HandleLANFrame(syn); handled {
		t.Fatal("with no listener the stack must not take unsolicited TCP")
	}
	ln, err := h.ListenLAN(8085)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.ListenLAN(8085); err == nil {
		t.Fatal("a second listener on the same port must fail")
	}
	if _, handled := h.HandleLANFrame(syn); !handled {
		t.Fatal("with a listener the SYN must be injected into the stack")
	}
	deadline := time.After(time.Second)
	for {
		select {
		case f := <-h.lanOut:
			ip := ethernetIPv4Payload(f)
			if ip == nil || ip[9] != 6 {
				continue
			}
			tcp := ip[20:]
			if !bytes.Equal(f[0:6], ps5MAC[:]) || binary.BigEndian.Uint16(tcp[0:2]) != 8085 || binary.BigEndian.Uint16(tcp[2:4]) != 41000 || tcp[13]&0x12 != 0x12 {
				t.Fatalf("expected a SYN-ACK from :8085 to the device, got flags %x ports %d->%d", tcp[13], binary.BigEndian.Uint16(tcp[0:2]), binary.BigEndian.Uint16(tcp[2:4]))
			}
			ln.Close()
			if _, handled := h.HandleLANFrame(syn); handled {
				t.Fatal("closing the listener must close the gate again")
			}
			return
		case <-deadline:
			t.Fatal("no SYN-ACK reached the LAN")
		}
	}
}
