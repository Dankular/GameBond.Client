package homenet

import "testing"

func TestJoinLinesUpByHardwareAddressAndSaysWhatOneSideLacks(t *testing.T) {
	gb := []map[string]any{
		{"mac": "C0:15:1B:B2:80:AC", "ip": "10.78.0.10", "name": "PS5", "state": "active"},
		{"mac": "7c:e8:b1:28:da:54", "ip": "10.78.0.13", "name": "govee-h6076", "state": "active"},
		{"mac": "be:67:f8:f3:5a:3e", "ip": "10.78.0.107", "name": "Rich-s-S21", "state": "active"},
		{"mac": "1c:61:b4:39:88:e8", "ip": "10.78.0.11", "name": "Archer", "vendor": "TP-Link", "state": "active"},
		{"mac": "0e:1b:59:a4:f1:00", "ip": "10.78.0.108", "name": "", "state": "active"},
	}
	clients := []EndDevice{
		{MAC: "7c:e8:b1:28:da:54", Active: true, Default: "espressif", Display: "Govee H6076 lights", Notes: "on the Archer"},
		{MAC: "c0:15:1b:b2:80:ac", Active: true, Default: "PS5-B280AC", Display: "PS5-B280AC"},
		{MAC: "0e:1b:59:a4:f1:00", Active: true, Default: "network device", Display: "network device"},
		{MAC: "b4:2e:99:64:d2:3f", Active: true, Default: "DAN-PC", Display: "DAN-PC"}, // not on the bridged LAN
	}
	infra := []Device{{ID: "ax73", Name: "Archer AX73 / AX5400", Kind: "router", State: "online"}, {ID: "starlink", Name: "Starlink Dish", Kind: "satellite_terminal", State: "online"}}
	svc := []ServiceAt{{Role: "archer", Addr: "10.78.0.11", MAC: "1c:61:b4:39:88:e8", Via: "lan"}}
	rows := Join(gb, clients, infra, svc)
	by := map[string]Row{}
	for _, r := range rows {
		by[r.MAC+"|"+r.Name] = r
	}
	find := func(mac string) Row {
		for _, r := range rows {
			if r.MAC == mac {
				return r
			}
		}
		t.Fatal("missing", mac)
		return Row{}
	}
	g := find("7c:e8:b1:28:da:54")
	if g.Name != "Govee H6076 lights" || g.NameFrom != "homenet" || !g.GameBond || !g.HomeNet || g.Notes == "" {
		t.Fatal("a name someone gave it in HomeNet beats the DHCP host name:", g)
	}
	if p := find("c0:15:1b:b2:80:ac"); p.Name != "PS5" || !p.HomeNet || p.Mismatch != "" {
		t.Fatal("matches case-insensitively; HomeNet's auto name does not replace GameBond's real one:", p)
	}
	if p := find("be:67:f8:f3:5a:3e"); p.HomeNet || p.Mismatch == "" {
		t.Fatal("a device only GameBond sees is said so:", p)
	}
	if p := find("b4:2e:99:64:d2:3f"); p.GameBond || p.Mismatch != "" || p.Note == "" || p.Name != "DAN-PC" {
		t.Fatal("a device only HomeNet sees is on another network, said so but not flagged as a gap:", p)
	}
	if p := find("0e:1b:59:a4:f1:00"); p.NameFrom != "generic" {
		t.Fatal("two generic names stay generic and honest:", p)
	}
	a := find("1c:61:b4:39:88:e8")
	if !a.Infra || a.Role != "archer" || a.Name != "Archer AX73 / AX5400" || !a.HomeNet || !a.GameBond || a.Mismatch != "" {
		t.Fatal("the router joins HomeNet's device record through the service map:", a)
	}
	if rows[0].Infra != true {
		t.Fatal("infrastructure first")
	}
	hasDish := false
	for _, r := range rows {
		if r.Role == "satellite_terminal" && r.State == "online" {
			hasDish = true
		}
	}
	if !hasDish {
		t.Fatal("infrastructure without a hardware address is still listed")
	}
	_ = by
}

func TestGivenNamesOnlyCarryWhatSomeoneTypedIn(t *testing.T) {
	g := GivenNames([]EndDevice{
		{MAC: "AA:BB:CC:00:00:01", Display: "Govee H6076 lights", Default: "espressif", Notes: "on the Archer"},
		{MAC: "aa:bb:cc:00:00:02", Display: "PS5-B280AC", Default: "PS5-B280AC"},
		{MAC: "aa:bb:cc:00:00:03", Display: "network device", Default: "network device"},
	})
	if len(g) != 1 || g["aa:bb:cc:00:00:01"]["name"] != "Govee H6076 lights" || g["aa:bb:cc:00:00:01"]["notes"] == "" {
		t.Fatal(g)
	}
}

func TestAnOfflineDeviceOnlyGameBondRemembersIsNotAGap(t *testing.T) {
	rows := Join([]map[string]any{{"mac": "0a:8f:95:ba:11:0b", "ip": "10.78.0.101", "name": "Jocelyn-s-S26", "state": "offline", "last_seen": float64(1797950000)},
		{"mac": "be:67:f8:f3:5a:3e", "ip": "10.78.0.107", "name": "Rich-s-S21", "state": "online"}}, []EndDevice{}, nil, nil)
	for _, r := range rows {
		switch r.Name {
		case "Jocelyn-s-S26":
			if r.Mismatch != "" || r.State != "offline" || r.LastSeen != 1797950000 {
				t.Fatal("offline and remembered is not a gap:", r)
			}
		case "Rich-s-S21":
			if r.Mismatch == "" {
				t.Fatal("online and unknown to HomeNet still is:", r)
			}
		}
	}
}

func TestUnknownHomeNetClientListIsNotReportedAsEveryDeviceMissing(t *testing.T) {
	gb := []map[string]any{{"mac": "c0:15:1b:b2:80:ac", "ip": "10.78.0.10", "name": "PS5", "state": "active"}}
	if rows := Join(gb, nil, nil, nil); rows[0].Mismatch != "" {
		t.Fatal("no client list yet is not a gap:", rows[0])
	}
	if rows := Join(gb, []EndDevice{}, nil, nil); rows[0].Mismatch == "" {
		t.Fatal("an empty list that HomeNet really sent is a gap")
	}
}

func TestParseClientsDistinguishesUnreadableFromEmpty(t *testing.T) {
	if parseClients("not json") != nil {
		t.Fatal("unreadable is nil")
	}
	if got := parseClients(`{"count":0,"clients":[]}`); got == nil || len(got) != 0 {
		t.Fatal("an empty list HomeNet sent is empty, not unknown:", got)
	}
	if got := parseClients(`{"clients":[{"mac":"aa:bb:cc:00:00:01","active":true}]}`); len(got) != 1 {
		t.Fatal(got)
	}
}
