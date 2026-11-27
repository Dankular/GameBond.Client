// Package gatewaycfg is the versioned gateway configuration (docs/gateway-config.md): the document,
// the Applier interface the stack-facing packages implement, and the transaction manager.
package gatewaycfg

import "context"

// Config is the gateway-config document, version 1.
type Config struct {
	Version   int       `json:"version"`
	Revision  int64     `json:"revision"`
	UpdatedAt string    `json:"updated_at,omitempty"`
	Note      string    `json:"note,omitempty"`
	Firewall  *Firewall `json:"firewall,omitempty"`
	DNS       *DNS      `json:"dns,omitempty"`
	DHCP      *DHCP     `json:"dhcp,omitempty"`
}

type Firewall struct {
	Defaults     FirewallDefaults `json:"defaults"`
	Zones        []Zone           `json:"zones"`
	Forwardings  []Forwarding     `json:"forwardings"`
	Rules        []Rule           `json:"rules"`
	PortForwards []PortForward    `json:"port_forwards"`
	NAT          []NATRule        `json:"nat"`
}

type FirewallDefaults struct {
	Input   string `json:"input"`   // accept|drop|reject
	Forward string `json:"forward"` // accept|drop|reject
	Output  string `json:"output"`  // accept|drop|reject
}

type Zone struct {
	Name     string   `json:"name"`
	NICs     []string `json:"nics"` // stack NIC names: app, bond, lan
	Input    string   `json:"input"`
	Forward  string   `json:"forward"`
	Masq     bool     `json:"masq"`
	MSSClamp bool     `json:"mss_clamp"`
}

type Forwarding struct {
	Src  string `json:"src"`
	Dest string `json:"dest"`
}

type Rule struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Enabled  bool   `json:"enabled"`
	Src      string `json:"src"`   // zone, "" = any
	Dest     string `json:"dest"`  // zone, "" = any (input to the gateway itself is "gateway")
	Proto    string `json:"proto"` // tcp|udp|icmp|any
	SrcIP    string `json:"src_ip,omitempty"`
	SrcMAC   string `json:"src_mac,omitempty"`
	DestIP   string `json:"dest_ip,omitempty"`
	SrcPort  string `json:"src_port,omitempty"`
	DestPort string `json:"dest_port,omitempty"`
	Target   string `json:"target"` // accept|drop|reject
	Log      bool   `json:"log,omitempty"`
}

type PortForward struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Enabled  bool   `json:"enabled"`
	SrcZone  string `json:"src_zone"`
	Proto    string `json:"proto"` // tcp|udp|tcpudp
	SrcDPort string `json:"src_dport"`
	DestIP   string `json:"dest_ip"`
	DestPort string `json:"dest_port"`
}

type NATRule struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Enabled  bool   `json:"enabled"`
	Type     string `json:"type"` // masquerade|snat
	SrcZone  string `json:"src_zone,omitempty"`
	DestZone string `json:"dest_zone,omitempty"`
	SrcIP    string `json:"src_ip,omitempty"`
	SNATIP   string `json:"snat_ip,omitempty"`
}

type DNS struct {
	LocalDomain string      `json:"local_domain"`
	Upstreams   []string    `json:"upstreams"`
	Records     []DNSRecord `json:"records"`
}

type DNSRecord struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Type  string `json:"type"` // A|CNAME
	Value string `json:"value"`
	TTL   int    `json:"ttl"`
}

type DHCP struct {
	RangeStart   string        `json:"range_start"`
	RangeEnd     string        `json:"range_end"`
	LeaseSeconds int           `json:"lease_seconds"`
	Leases       []StaticLease `json:"leases"`
}

type StaticLease struct {
	MAC  string `json:"mac"`
	IP   string `json:"ip"`
	Name string `json:"name"`
}

// ValidationError points at the offending field with a JSON path such as "firewall.rules[2].dest_port".
type ValidationError struct {
	Path    string `json:"path"`
	Message string `json:"message"`
}

// Change is one difference between two documents.
type Change struct {
	Path   string `json:"path"`
	Op     string `json:"op"` // add|remove|change
	Before any    `json:"before,omitempty"`
	After  any    `json:"after,omitempty"`
}

// Applier makes one section of the document real in the gVisor stack.
type Applier interface {
	// Name is "firewall", "dns" or "dhcp".
	Name() string
	// Validate reports what this applier cannot honour (a rule the stack cannot express is an error,
	// never silently skipped).
	Validate(c *Config) []ValidationError
	// Apply installs the section atomically: all or nothing, idempotent. It must not block the data path.
	Apply(ctx context.Context, c *Config) error
	// Status is a small JSON-able summary for gw/state.json (rule counts, last error).
	Status() map[string]any
}

// Counter is a packets/bytes hit counter for one rule.
type Counter struct {
	Packets uint64 `json:"packets"`
	Bytes   uint64 `json:"bytes"`
}

// CounterSource is optionally implemented by an Applier that can report per-rule hits keyed by rule id.
type CounterSource interface {
	Counters() map[string]Counter
}
