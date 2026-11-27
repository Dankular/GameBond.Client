package dashboard

import (
	"net"
	"net/http"
	"strconv"
	"strings"
)

// StackSource is the read-only view of the client's netstack and L2 segment that the /api/stack/*
// and /api/l2/* endpoints serve. Every method returns a JSON-ready value; gvisorlink.StackView.API()
// implements it. The dashboard never touches stack internals and never writes through it.
type StackSource interface {
	NICs() any
	Stats() any
	Routes() any
	NAT() any
	Flows(mac, proto string, port int) any
	Devices() any
	Device(mac string) (any, bool)
	DHCP() any
	ARP() any
	Segment() any
}

// registerStackAPI wires the read-only stack and L2 endpoints. Writes (reservations, policy) and
// packet capture are a later phase; capture answers 501 so the UI can tell it apart from a typo.
func (s *Server) registerStackAPI(mux *http.ServeMux) {
	get := func(f func() any) http.HandlerFunc {
		return s.guard(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet {
				reply(w, 405, map[string]any{"error": "GET only"})
				return
			}
			if s.o.Stack == nil {
				reply(w, 503, map[string]any{"error": "stack view not attached"})
				return
			}
			replyStack(w, f())
		})
	}
	mux.HandleFunc("/api/stack/nics", get(func() any { return s.o.Stack.NICs() }))
	mux.HandleFunc("/api/stack/stats", get(func() any { return s.o.Stack.Stats() }))
	mux.HandleFunc("/api/stack/routes", get(func() any { return s.o.Stack.Routes() }))
	mux.HandleFunc("/api/stack/nat", get(func() any { return s.o.Stack.NAT() }))
	mux.HandleFunc("/api/l2/devices", get(func() any { return s.o.Stack.Devices() }))
	mux.HandleFunc("/api/l2/dhcp", get(func() any { return s.o.Stack.DHCP() }))
	mux.HandleFunc("/api/l2/arp", get(func() any { return s.o.Stack.ARP() }))
	mux.HandleFunc("/api/l2/segment", get(func() any { return s.o.Stack.Segment() }))
	mux.HandleFunc("/api/stack/flows", s.guard(s.stackFlows))
	mux.HandleFunc("/api/l2/devices/", s.guard(s.l2Device))
	mux.HandleFunc("/api/stack/capture", s.guard(func(w http.ResponseWriter, r *http.Request) {
		reply(w, 501, map[string]any{"error": "not implemented"})
	}))
}

// normaliseMAC accepts any case and the usual separators and returns the lower-case colon form of a
// 48-bit address.
func normaliseMAC(s string) (string, bool) {
	hw, err := net.ParseMAC(s)
	if err != nil || len(hw) != 6 {
		return "", false
	}
	return strings.ToLower(hw.String()), true
}

func (s *Server) stackFlows(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		reply(w, 405, map[string]any{"error": "GET only"})
		return
	}
	q := r.URL.Query()
	mac := ""
	if v := q.Get("mac"); v != "" {
		var ok bool
		if mac, ok = normaliseMAC(v); !ok {
			reply(w, 400, map[string]any{"error": "mac must be a 48-bit address like aa:bb:cc:dd:ee:ff"})
			return
		}
	}
	proto := strings.ToLower(q.Get("proto"))
	switch proto {
	case "", "tcp", "udp", "icmp":
	default:
		reply(w, 400, map[string]any{"error": "proto must be tcp, udp or icmp"})
		return
	}
	port := 0
	if v := q.Get("port"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 65535 {
			reply(w, 400, map[string]any{"error": "port must be 1-65535"})
			return
		}
		port = n
	}
	if s.o.Stack == nil {
		reply(w, 503, map[string]any{"error": "stack view not attached"})
		return
	}
	replyStack(w, s.o.Stack.Flows(mac, proto, port))
}

func (s *Server) l2Device(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		reply(w, 405, map[string]any{"error": "GET only"})
		return
	}
	raw := strings.TrimPrefix(r.URL.Path, "/api/l2/devices/")
	mac, ok := normaliseMAC(raw)
	if !ok {
		reply(w, 400, map[string]any{"error": "mac must be a 48-bit address like aa:bb:cc:dd:ee:ff"})
		return
	}
	if s.o.Stack == nil {
		reply(w, 503, map[string]any{"error": "stack view not attached"})
		return
	}
	d, found := s.o.Stack.Device(mac)
	if !found {
		reply(w, 404, map[string]any{"error": "unknown device"})
		return
	}
	replyStack(w, d)
}

// replyStack answers 200 with the view, or 503 when a file-backed source has nothing to serve yet.
func replyStack(w http.ResponseWriter, v any) {
	if _, down := v.(stackUnavailable); down {
		reply(w, 503, v)
		return
	}
	reply(w, 200, v)
}
