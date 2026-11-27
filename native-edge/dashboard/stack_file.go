package dashboard

import (
	"encoding/json"
	"errors"
	"net/netip"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"gamebond.local/nativeedge/atomicio"
)

// The client daemon (which owns the netstack) publishes one JSON document with every read-only view
// (gvisorlink.StackView.Publish); the tray, which hosts this dashboard, serves it through FileStack.
const (
	stackFileRecheck = 500 * time.Millisecond // the file is stat-ed at most this often
	stackFileStale   = 15 * time.Second       // older than this is served with stale and age_seconds
	stackFileLimit   = 64 << 20
	stackTalkerLimit = 10
)

// stackUnavailable is what every FileStack method returns while the document cannot be served. The
// handlers answer 503 with it as the body (a nil source answers 503 as well).
type stackUnavailable struct {
	Error       string   `json:"error"`
	Unavailable []string `json:"unavailable"`
}

// FileStack is a StackSource backed by the daemon's published stack-view file.
type FileStack struct {
	path string
	now  func() time.Time

	mu      sync.Mutex
	checked time.Time
	mtime   time.Time
	size    int64
	doc     *stackFile
	bad     *stackUnavailable
}

// NewFileStack serves the document at path. A missing or unreadable file is reported as unavailable
// per request, never as a startup error, because the daemon may start after the tray.
func NewFileStack(path string) *FileStack { return &FileStack{path: path, now: time.Now} }

type stackFile struct {
	generated int64
	sections  map[string]map[string]any
	details   map[string]json.RawMessage
}

func (f *FileStack) load() (*stackFile, *stackUnavailable) {
	f.mu.Lock()
	defer f.mu.Unlock()
	now := f.now()
	if !f.checked.IsZero() && now.Sub(f.checked) < stackFileRecheck && (f.doc != nil || f.bad != nil) {
		return f.doc, f.bad
	}
	f.checked = now
	fail := func(msg string, notes ...string) (*stackFile, *stackUnavailable) {
		f.doc, f.bad = nil, &stackUnavailable{Error: msg, Unavailable: append([]string{msg}, notes...)}
		f.mtime, f.size = time.Time{}, 0
		return nil, f.bad
	}
	fi, err := os.Stat(f.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fail("stack view not published yet", "the client daemon writes "+f.path+" every 2 s while its gateway link is active")
		}
		return fail("stack view unreadable", err.Error())
	}
	if f.doc != nil && fi.ModTime().Equal(f.mtime) && fi.Size() == f.size {
		f.bad = nil
		return f.doc, nil
	}
	raw, err := atomicio.ReadBytesShared(f.path, stackFileLimit)
	if err != nil {
		return fail("stack view unreadable", err.Error())
	}
	doc, err := parseStackFile(raw)
	if err != nil {
		return fail("stack view file is corrupt or incomplete", err.Error())
	}
	f.doc, f.bad, f.mtime, f.size = doc, nil, fi.ModTime(), fi.Size()
	return doc, nil
}

func parseStackFile(raw []byte) (*stackFile, error) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil {
		return nil, err
	}
	d := &stackFile{sections: map[string]map[string]any{}}
	if g, ok := top["generated"]; !ok || json.Unmarshal(g, &d.generated) != nil || d.generated <= 0 {
		return nil, errors.New("missing generated timestamp")
	}
	for _, k := range []string{"nics", "stats", "routes", "nat", "flows", "devices", "dhcp", "arp", "segment"} {
		r, ok := top[k]
		if !ok {
			continue // a missing section is reported by that endpoint only
		}
		var m map[string]any
		if err := json.Unmarshal(r, &m); err != nil {
			return nil, errors.New("section " + k + ": " + err.Error())
		}
		d.sections[k] = m
	}
	if r, ok := top["device_details"]; ok {
		if err := json.Unmarshal(r, &d.details); err != nil {
			return nil, errors.New("section device_details: " + err.Error())
		}
	}
	return d, nil
}

// annotate returns m, or a shallow copy carrying stale and age_seconds when the document is old.
func (f *FileStack) annotate(d *stackFile, m map[string]any) map[string]any {
	age := f.now().Sub(time.Unix(d.generated, 0))
	if age <= stackFileStale {
		return m
	}
	out := make(map[string]any, len(m)+2)
	for k, v := range m {
		out[k] = v
	}
	out["stale"], out["age_seconds"] = true, int64(age.Seconds())
	return out
}

func missingSection(name string) stackUnavailable {
	return stackUnavailable{Error: "stack view section not published: " + name, Unavailable: []string{name + " is missing from the published document"}}
}

func (f *FileStack) section(name string) any {
	d, bad := f.load()
	if bad != nil {
		return *bad
	}
	m, ok := d.sections[name]
	if !ok {
		return missingSection(name)
	}
	return f.annotate(d, m)
}

func (f *FileStack) NICs() any    { return f.section("nics") }
func (f *FileStack) Stats() any   { return f.section("stats") }
func (f *FileStack) Routes() any  { return f.section("routes") }
func (f *FileStack) NAT() any     { return f.section("nat") }
func (f *FileStack) Devices() any { return f.section("devices") }
func (f *FileStack) DHCP() any    { return f.section("dhcp") }
func (f *FileStack) ARP() any     { return f.section("arp") }
func (f *FileStack) Segment() any { return f.section("segment") }

// Device returns the published detail for a MAC (any case). The bool is false for a device the
// document does not carry; while the document is unavailable it is true with a stackUnavailable value
// so the handler answers 503 rather than 404.
func (f *FileStack) Device(mac string) (any, bool) {
	d, bad := f.load()
	if bad != nil {
		return *bad, true
	}
	raw, ok := d.details[strings.ToLower(mac)]
	if !ok {
		return nil, false
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return stackUnavailable{Error: "stack view device detail is corrupt", Unavailable: []string{err.Error()}}, true
	}
	return f.annotate(d, m), true
}

// Flows applies the backend's filter (gvisorlink.StackView.Flows) to the published, unfiltered flow
// table: proto matches exactly, mac matches the row's owning device, and port matches either end.
// Top talkers are recomputed over the matching rows. The published table is bounded by the daemon, so
// a filter can only narrow what was published (truncated carries over).
func (f *FileStack) Flows(mac, proto string, port int) any {
	d, bad := f.load()
	if bad != nil {
		return *bad
	}
	src, ok := d.sections["flows"]
	if !ok {
		return missingSection("flows")
	}
	mac, proto = strings.ToLower(mac), strings.ToLower(proto)
	if mac == "" && proto == "" && port == 0 {
		return f.annotate(d, src)
	}
	ipToMAC := map[string]string{}
	var bridged []map[string]any
	if dv := d.sections["devices"]; dv != nil {
		list, _ := dv["devices"].([]any)
		for _, e := range list {
			row, _ := e.(map[string]any)
			if row == nil {
				continue
			}
			dm, _ := row["mac"].(string)
			if ip, _ := row["ip"].(string); ip != "" && dm != "" {
				ipToMAC[ip] = strings.ToLower(dm)
			}
			bridged = append(bridged, row)
		}
	}
	type talker struct {
		mac, ip string
		bytes   float64
	}
	talkers := map[string]*talker{}
	rows := []any{}
	all, _ := src["flows"].([]any)
	for _, e := range all {
		r, _ := e.(map[string]any)
		if r == nil {
			continue
		}
		rp, _ := r["proto"].(string)
		rm, _ := r["mac"].(string)
		s, _ := r["src"].(string)
		dst, _ := r["dst"].(string)
		if proto != "" && rp != proto {
			continue
		}
		if mac != "" && rm != mac {
			continue
		}
		if port > 0 && endpointPort(s) != port && endpointPort(dst) != port {
			continue
		}
		key := endpointHost(s)
		t := talkers[key]
		if t == nil {
			t = &talker{mac: ipToMAC[key], ip: key}
			talkers[key] = t
		}
		up, _ := r["bytes_up"].(float64)
		down, _ := r["bytes_down"].(float64)
		t.bytes += up + down
		rows = append(rows, r)
	}
	if proto == "" && port == 0 { // bridged devices are not stack flows; their bytes come from the bridge
		for _, row := range bridged {
			dm, _ := row["mac"].(string)
			up, _ := row["bytes_up"].(float64)
			down, _ := row["bytes_down"].(float64)
			if up+down == 0 || (mac != "" && strings.ToLower(dm) != mac) {
				continue
			}
			ip, _ := row["ip"].(string)
			talkers["mac:"+strings.ToLower(dm)] = &talker{mac: strings.ToLower(dm), ip: ip, bytes: up + down}
		}
	}
	list := make([]*talker, 0, len(talkers))
	for _, t := range talkers {
		list = append(list, t)
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].bytes != list[j].bytes {
			return list[i].bytes > list[j].bytes
		}
		return list[i].mac+list[i].ip < list[j].mac+list[j].ip
	})
	top := []any{}
	for _, t := range list[:min(len(list), stackTalkerLimit)] {
		top = append(top, map[string]any{"mac": t.mac, "ip": t.ip, "bytes": t.bytes})
	}
	out := make(map[string]any, len(src))
	for k, v := range src {
		out[k] = v
	}
	out["flows"], out["top_talkers"] = rows, top
	return f.annotate(d, out)
}

// endpointHost and endpointPort split a flow endpoint ("ip:port" for tcp and udp, "ip" for icmp).
func endpointHost(s string) string {
	if ap, err := netip.ParseAddrPort(s); err == nil {
		return ap.Addr().String()
	}
	return s
}

func endpointPort(s string) int {
	if ap, err := netip.ParseAddrPort(s); err == nil {
		return int(ap.Port())
	}
	return 0
}
