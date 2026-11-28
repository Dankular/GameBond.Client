package dashboard

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

)

const uplinkGUID = "{11111111-1111-1111-1111-111111111111}"
const spareGUID = "{22222222-2222-2222-2222-222222222222}"

func transportFixture(t *testing.T) (*Server, string, string) {
	s, url, config, _ := start(t)
	cfg, err := readConfig(config)
	if err != nil {
		t.Fatal(err)
	}
	cfg["client_tunnel_ip"] = "10.77.0.2"
	cfg["interface_indices"] = []int{22}
	cfg["interface_ids"] = []string{uplinkGUID}
	if err := writeConfig(config, cfg); err != nil {
		t.Fatal(err)
	}
	s.o.RootPath = filepath.Dir(config)
	s.o.USBNetworkDevices = func() ([]USBNetworkDevice, error) { return nil, nil }
	s.o.Adapters = func() ([]Adapter, error) {
		return []Adapter{
			{Index: 22, ID: uplinkGUID, Name: "Ethernet", Up: true, Addresses: []string{"192.168.1.93"}, Gateway: "192.168.1.1"},
			{Index: 25, ID: spareGUID, Name: "USB device", Up: true, Addresses: []string{"192.168.5.1"}, Gateway: "192.168.5.2"},
		}, nil
	}
	return s, url[:strings.Index(url, "/?t=")], config
}

func TestLANSettingsValidateWithUplinkContext(t *testing.T) {
	s, base, config := transportFixture(t)
	good := `[{"name":"Console","tunnel_ip":"10.77.0.5","interface_id":"` + spareGUID + `","interface_index":25,"dns":["1.1.1.1"]}]`
	if c, b := do(t, "PUT", base+"/api/lan-devices", s.token, good); c != 200 {
		t.Fatal(c, b)
	}
	if c, b := do(t, "GET", base+"/api/lan-devices", s.token, ""); c != 200 || !strings.Contains(b, "Console") || !strings.Contains(b, "USB device") {
		t.Fatal(c, b)
	}
	before, _ := os.ReadFile(config)
	for _, bad := range []string{`null`, `{}`, strings.Replace(good, "10.77.0.5", "10.77.0.2", 1), strings.Replace(good, spareGUID, uplinkGUID, 1), strings.Replace(good, `"interface_index":25`, `"interface_index":22`, 1), strings.Replace(good, `"1.1.1.1"`, `"::1"`, 1)} {
		if c, b := do(t, "PUT", base+"/api/lan-devices", s.token, bad); c != 422 {
			t.Fatalf("%s: %d %s", bad, c, b)
		}
	}
	if c, b := do(t, "PUT", base+"/api/networks", s.token, `[25]`); c != 422 {
		t.Fatal("LAN adapter selected as uplink", c, b)
	}
	after, _ := os.ReadFile(config)
	if string(before) != string(after) {
		t.Fatal("rejected settings changed config")
	}
	if c, _ := do(t, "PUT", base+"/api/lan-devices", "", good); c != 403 {
		t.Fatal("unauthenticated write", c)
	}
}

func TestLinkSettingsKeepOneSelectedLinkEnabled(t *testing.T) {
	s, base, _ := transportFixture(t)
	if c, b := do(t, "PUT", base+"/api/links", s.token, `{"22":{"role":"never"}}`); c != 422 {
		t.Fatal(c, b)
	}
	if c, b := do(t, "PUT", base+"/api/links", s.token, `{"22":{"role":"backup"}}`); c != 200 {
		t.Fatal(c, b)
	}
}

