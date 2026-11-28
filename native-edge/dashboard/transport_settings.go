package dashboard

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/netip"

	"gamebond.local/nativeedge/lan"
	"gamebond.local/nativeedge/appconfig"
)

func typedValue(value any, into any) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, into)
}

func (s *Server) lanDevices(w http.ResponseWriter, r *http.Request) {
	s.configSectionWithConfig(w, r, func(cfg map[string]any) map[string]any {
		devices := cfg["lan_devices"]
		if devices == nil {
			devices = []any{}
		}
		discover := s.o.Adapters
		if discover == nil {
			discover = discoverAdapters
		}
		rows, err := discover()
		out := map[string]any{"lan_devices": devices, "client_tunnel_ip": cfg["client_tunnel_ip"], "interface_indices": cfg["interface_indices"], "interface_ids": cfg["interface_ids"], "adapters": rows}
		if err != nil {
			out["adapter_error"] = err.Error()
		}
		var ids []string
		var indices []int
		_ = typedValue(cfg["interface_ids"], &ids)
		_ = typedValue(cfg["interface_indices"], &indices)
		discoverUSB := s.o.USBNetworkDevices
		if discoverUSB == nil {
			discoverUSB = discoverUSBNetworkDevices
		}
		hardware, usbErr := discoverUSB()
		out["ps5_adapters"] = ps5Adapters(rows, hardware, ids, indices)
		if usbErr != nil {
			out["ps5_adapter_error"] = "USB device identification failed; refresh adapters to retry."
		}
		return out
	}, func(cfg map[string]any, raw []byte) (map[string]any, error) {
		var list []any
		if json.Unmarshal(raw, &list) != nil || list == nil {
			return nil, errors.New("LAN devices must be a list")
		}
		if err := validateLANConfig(raw, cfg); err != nil {
			return nil, err
		}
		return map[string]any{"lan_devices": list}, nil
	})
}

func validateLANConfig(raw []byte, cfg map[string]any) error {
	clientIP, _ := cfg["client_tunnel_ip"].(string)
	if clientIP == "" {
		clientIP = "10.77.0.2"
	}
	client, err := netip.ParseAddr(clientIP)
	if err != nil || !client.Is4() {
		return errors.New("invalid client tunnel address")
	}
	var ids []string
	var indices []int
	if typedValue(cfg["interface_ids"], &ids) != nil || typedValue(cfg["interface_indices"], &indices) != nil {
		return errors.New("invalid selected adapter configuration")
	}
	devices, err := lan.LoadDevices(raw, client, ids, indices)
	if err != nil {
		return err
	}
	for _, device := range devices {
		for _, index := range indices {
			if device.InterfaceIndex != 0 && device.InterfaceIndex == index {
				return errors.New("LAN gateway adapter is already selected as a VPN uplink")
			}
		}
	}
	return nil
}

func object(raw []byte) (map[string]any, error) {
	if !json.Valid(raw) {
		return nil, errors.New("invalid JSON object")
	}
	m, err := appconfig.ParseConfig(raw)
	if err != nil || m == nil {
		return nil, errors.New("request must be an object")
	}
	return m, nil
}
