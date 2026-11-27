package lan

import (
	"encoding/binary"
	"net/netip"
	"testing"
	"time"
)

func vlanARPRequest(src [6]byte, srcIP, targetIP [4]byte, tags ...vlanTagSpec) []byte {
	f := []byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff}
	f = append(f, src[:]...)
	for _, tg := range tags {
		f = binary.BigEndian.AppendUint16(f, tg.tpid)
		f = binary.BigEndian.AppendUint16(f, tg.tci)
	}
	f = binary.BigEndian.AppendUint16(f, 0x0806)
	f = append(f, 0, 1, 8, 0, 6, 4, 0, 1)
	f = append(f, src[:]...)
	f = append(f, srcIP[:]...)
	f = append(f, 0, 0, 0, 0, 0, 0)
	return append(f, targetIP[:]...)
}

func vlanLocalRouter(t *testing.T, verified bool) (*LocalRouter, *MemoryIO) {
	t.Helper()
	dev, wire := MemoryPair([6]byte{2, 0, 0, 0, 0, 0xaa}, [6]byte{2, 0, 0, 0, 0, 0xbb})
	cfg := LocalConfig{Networks: []NetworkConfig{
		{Name: "v10", InterfaceID: "trunk0", Prefix: netip.MustParsePrefix("10.10.0.1/24"), VLANID: 10},
		{Name: "v20", InterfaceID: "trunk0", Prefix: netip.MustParsePrefix("10.20.0.1/24"), VLANID: 20},
	}}
	r, err := NewLocalRouter(cfg, []FramePort{
		{Network: cfg.Networks[0], IO: wire, VLANVerified: verified},
		{Network: cfg.Networks[1], IO: wire, VLANVerified: verified},
	}, nil, nil, time.Now)
	if err != nil {
		if verified {
			t.Fatal(err)
		}
		return nil, dev
	}
	return r, dev
}

// A tagged local network refuses to start unless the adapter's tagged-frame handling was verified.
// Nothing in the production tree ever sets VLANVerified, so this path is effectively unreachable.
func TestVLANLocalRouterFailsClosedWithoutVerification(t *testing.T) {
	r, _ := vlanLocalRouter(t, false)
	if r != nil {
		t.Fatal("tagged local network started without VLANVerified")
	}
}

func TestVLANLocalRouterAnswersARPPerVLANAndCountsRejects(t *testing.T) {
	r, dev := vlanLocalRouter(t, true)
	host := [6]byte{2, 0, 0, 0, 0, 0x55}
	// ARP for the VLAN-10 gateway in VLAN 10: answered, reply tagged 10.
	r.HandleFrame("id:trunk0", vlanARPRequest(host, [4]byte{10, 10, 0, 50}, [4]byte{10, 10, 0, 1}, vlanTagSpec{0x8100, 10}))
	got, _ := dev.Read(50 * time.Millisecond)
	if len(got) < 18 || binary.BigEndian.Uint16(got[12:14]) != 0x8100 || binary.BigEndian.Uint16(got[14:16])&0x0fff != 10 {
		t.Fatalf("ARP reply is not tagged VLAN 10: %x", got)
	}
	// Same gateway IP asked on VLAN 20: VLAN 20's gateway is a different address, so no answer (no cross-talk).
	r.HandleFrame("id:trunk0", vlanARPRequest(host, [4]byte{10, 20, 0, 50}, [4]byte{10, 10, 0, 1}, vlanTagSpec{0x8100, 20}))
	if got, _ := dev.Read(20 * time.Millisecond); len(got) != 0 {
		t.Fatalf("VLAN 10 gateway answered on VLAN 20: %x", got)
	}
	before := r.stats.VLANRejected
	// Unconfigured VLAN 30.
	r.HandleFrame("id:trunk0", vlanARPRequest(host, [4]byte{10, 30, 0, 50}, [4]byte{10, 30, 0, 1}, vlanTagSpec{0x8100, 30}))
	// QinQ (0x88a8 outer): the router only understands one 0x8100 tag, so the key falls to vlan 0.
	r.HandleFrame("id:trunk0", vlanARPRequest(host, [4]byte{10, 10, 0, 50}, [4]byte{10, 10, 0, 1}, vlanTagSpec{0x88a8, 100}, vlanTagSpec{0x8100, 10}))
	// Untagged and priority-tagged (VID 0) frames on a tagged-only adapter.
	r.HandleFrame("id:trunk0", vlanARPRequest(host, [4]byte{10, 10, 0, 50}, [4]byte{10, 10, 0, 1}))
	r.HandleFrame("id:trunk0", vlanARPRequest(host, [4]byte{10, 10, 0, 50}, [4]byte{10, 10, 0, 1}, vlanTagSpec{0x8100, 5 << 13}))
	if after := r.stats.VLANRejected; after-before != 4 {
		t.Fatalf("VLANRejected rose by %d, want 4 (unknown VLAN, QinQ, untagged, VID 0)", after-before)
	}
	if got, _ := dev.Read(20 * time.Millisecond); len(got) != 0 {
		t.Fatalf("rejected frame produced a reply: %x", got)
	}
}

func TestVLANLocalConfigValidation(t *testing.T) {
	load := func(js string) error {
		_, err := LoadLocalConfig([]byte(js), nil, nil, nil, nil, nil)
		return err
	}
	ok := `[{"name":"a","interface_id":"{12345678-1234-1234-1234-123456789abc}","prefix":"10.1.0.1/24","vlan_id":10},{"name":"b","interface_id":"{12345678-1234-1234-1234-123456789abc}","prefix":"10.2.0.1/24","vlan_id":20}]`
	if err := load(ok); err != nil {
		t.Fatalf("valid trunk sharing rejected: %v", err)
	}
	for name, js := range map[string]string{
		"vlan 0":                     `[{"name":"a","interface_id":"{12345678-1234-1234-1234-123456789abc}","prefix":"10.1.0.1/24","vlan_id":0}]`,
		"vlan 4095":                  `[{"name":"a","interface_id":"{12345678-1234-1234-1234-123456789abc}","prefix":"10.1.0.1/24","vlan_id":4095}]`,
		"vlan negative":              `[{"name":"a","interface_id":"{12345678-1234-1234-1234-123456789abc}","prefix":"10.1.0.1/24","vlan_id":-1}]`,
		"vlan string":                `[{"name":"a","interface_id":"{12345678-1234-1234-1234-123456789abc}","prefix":"10.1.0.1/24","vlan_id":"10"}]`,
		"duplicate vlan":             `[{"name":"a","interface_id":"{12345678-1234-1234-1234-123456789abc}","prefix":"10.1.0.1/24","vlan_id":10},{"name":"b","interface_id":"{12345678-1234-1234-1234-123456789abc}","prefix":"10.2.0.1/24","vlan_id":10}]`,
		"tagged then untagged share": `[{"name":"b","interface_id":"{12345678-1234-1234-1234-123456789abc}","prefix":"10.2.0.1/24","vlan_id":10},{"name":"a","interface_id":"{12345678-1234-1234-1234-123456789abc}","prefix":"10.1.0.1/24"}]`,
	} {
		if err := load(js); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if err := load(`[{"name":"a","interface_id":"{12345678-1234-1234-1234-123456789abc}","prefix":"10.1.0.1/24","vlan_id":4094}]`); err != nil {
		t.Errorf("vlan 4094 rejected: %v", err)
	}
	// Order dependence: the same untagged+tagged pair is accepted when the untagged network is listed first.
	mixed := `[{"name":"a","interface_id":"{12345678-1234-1234-1234-123456789abc}","prefix":"10.1.0.1/24"},{"name":"b","interface_id":"{12345678-1234-1234-1234-123456789abc}","prefix":"10.2.0.1/24","vlan_id":10}]`
	if err := load(mixed); err == nil {
		t.Logf("FINDING (low): untagged network followed by a tagged network on one adapter is accepted, but the reverse order is rejected (order-dependent validation in LoadLocalConfig)")
	}
}
