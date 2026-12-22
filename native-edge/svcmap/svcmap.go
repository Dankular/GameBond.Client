// Package svcmap finds the home-network services HomeNet manages (the routers, the devolo unit, the Starlink dish) by
// what they are, not by an address someone typed once. The addresses and subnets can change: a new lease, a router moved
// to another subnet, a unit replaced. The map probes candidate addresses through the same paths the client uses (the
// bridged LAN through the client's own stack, or this PC's networks directly), recognises each device by a fingerprint of
// what it answers, and keeps the verified address. Forwards that name a role instead of an address follow it.
//
// Probing is deliberately light: one TCP connect and one plain GET / (or a TLS handshake to read the certificate) per
// candidate port, private addresses only, no credentials and no login attempts. Nothing is written to any device.
package svcmap

import (
	"bufio"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// Via says which path reaches an address.
type Via string

const (
	ViaLAN  Via = "lan"  // the bridged LAN, dialed from the client's own stack
	ViaHost Via = "host" // this PC's own networks
)

// Candidate is an address that might be a service.
type Candidate struct {
	Addr   netip.Addr
	MAC    string
	Via    Via
	Name   string // what the DHCP lease or neighbor table calls it, when known
	Vendor string
}

// Probe is what one candidate answered.
type Probe struct {
	Addr   netip.Addr
	Via    Via
	Port   int
	Open   bool
	TLS    bool
	Status int
	Server string
	Title  string
	Body   string // first few KB, lower-cased for matching
	Cert   string // subject common name when TLS
	// What the candidate is called and its hardware address, so a rule can combine what it answered with what is known.
	MAC, Name, Vendor string
	// TPLink is set when the front page is the TP-Link web UI stub (a redirect to /webpages/index.html); the page it
	// redirects to has been fetched and is part of Body.
	TPLink bool
}

// Role is a service to find.
type Role struct {
	Name   string
	Title  string
	Ports  []int // probed in this order
	Via    []Via // paths that may hold it (the order is the preference)
	Match  func(Probe) bool
	Hint   func(Candidate) bool // cheap pre-filter used to order candidates, never to decide
	Sticky string               // an address or MAC seen before, tried first
}

// Target is where a role was found.
type Target struct {
	Role     string     `json:"role"`
	Title    string     `json:"title"`
	Addr     netip.Addr `json:"addr"`
	Via      Via        `json:"via"`
	MAC      string     `json:"mac,omitempty"`
	Evidence string     `json:"evidence"`
	Verified time.Time  `json:"verified"`
	Port     int        `json:"port"`
	Probed   int        `json:"candidates_probed"`
	Previous string     `json:"previous,omitempty"` // the address it moved from
	MovedAt  time.Time  `json:"moved_at,omitempty"`
}

// Env is what the map needs from the outside world; tests supply fakes.
type Env struct {
	Candidates func() []Candidate
	Dial       func(ctx context.Context, via Via, to netip.AddrPort) (net.Conn, error)
	Now        func() time.Time
}

type Map struct {
	env      Env
	roles    []Role
	mu       sync.Mutex
	found    map[string]Target
	missing  map[string]string // role -> why it was not found, the last time
	flight   map[string]chan struct{}
	missedAt map[string]time.Time // role -> when a search last came up empty
	missSig  map[string]int       // role -> how many candidate addresses there were then
	OnChange func(Snapshot)
}

func New(env Env, roles []Role) *Map {
	if env.Now == nil {
		env.Now = time.Now
	}
	return &Map{env: env, roles: roles, found: map[string]Target{}, missing: map[string]string{}, flight: map[string]chan struct{}{}, missedAt: map[string]time.Time{}, missSig: map[string]int{}}
}

const (
	freshFor = 60 * time.Second
	// missRetry is how long a failed search is trusted. Every forwarded connection asks, so without it each request to a
	// service that is not found would probe every candidate address again, which small router web servers do not survive.
	missRetry = 3 * time.Minute
	// missRecheck is the shortest wait before a miss is looked at again when new addresses have appeared since.
	missRecheck   = 20 * time.Second
	probeTimeout  = 1500 * time.Millisecond
	maxCandidates = 48
	concurrency   = 8
)

func (m *Map) role(name string) (Role, bool) {
	for _, r := range m.roles {
		if r.Name == name {
			return r, true
		}
	}
	return Role{}, false
}

// Resolve returns where a role is now. A target verified in the last minute is returned as it is; otherwise it is
// verified again, and searched for when it is no longer there. Concurrent callers share one search.
func (m *Map) Resolve(ctx context.Context, name string) (Target, error) {
	role, ok := m.role(name)
	if !ok {
		return Target{}, fmt.Errorf("no service role %q", name)
	}
	m.mu.Lock()
	if t, ok := m.found[name]; ok && m.env.Now().Sub(t.Verified) < freshFor {
		m.mu.Unlock()
		return t, nil
	}
	if at, ok := m.missedAt[name]; ok {
		age := m.env.Now().Sub(at)
		grown := age >= missRecheck && len(m.env.Candidates()) != m.missSig[name]
		if age < missRetry && !grown {
			m.mu.Unlock()
			return m.cached(name)
		}
	}
	if ch, busy := m.flight[name]; busy {
		m.mu.Unlock()
		select {
		case <-ch:
		case <-ctx.Done():
			return Target{}, ctx.Err()
		}
		return m.cached(name)
	}
	ch := make(chan struct{})
	m.flight[name] = ch
	m.mu.Unlock()

	m.search(ctx, role)

	m.mu.Lock()
	if t, ok := m.found[name]; ok && m.env.Now().Sub(t.Verified) < freshFor {
		delete(m.missedAt, name)
	} else {
		m.missedAt[name] = m.env.Now()
		m.missSig[name] = len(m.env.Candidates())
	}
	delete(m.flight, name)
	close(ch)
	m.mu.Unlock()
	return m.cached(name)
}

func (m *Map) cached(name string) (Target, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if t, ok := m.found[name]; ok && m.env.Now().Sub(t.Verified) < 5*freshFor {
		return t, nil
	}
	why := m.missing[name]
	if why == "" {
		why = "not found"
	}
	return Target{}, fmt.Errorf("%s: %s", name, why)
}

func (m *Map) search(ctx context.Context, r Role) {
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	// 1. the place it was last found
	m.mu.Lock()
	prev, hadPrev := m.found[r.Name]
	m.mu.Unlock()
	cands := m.env.Candidates()
	if hadPrev {
		for _, c := range cands {
			if c.Addr == prev.Addr {
				if t, ok := m.check(ctx, r, c); ok {
					m.store(r, t, prev, hadPrev)
					return
				}
			}
		}
	}
	// 2. everything else, most likely first
	ordered := orderCandidates(r, cands, prev)
	if len(ordered) > maxCandidates {
		ordered = ordered[:maxCandidates]
	}
	type res struct {
		t  Target
		ok bool
	}
	out := make(chan res, len(ordered))
	sem := make(chan struct{}, concurrency)
	var wg sync.WaitGroup
	probed := 0
	for _, c := range ordered {
		if hadPrev && c.Addr == prev.Addr {
			continue // already tried and failed
		}
		probed++
		wg.Add(1)
		sem <- struct{}{}
		go func(c Candidate) {
			defer wg.Done()
			defer func() { <-sem }()
			if ctx.Err() != nil {
				return
			}
			t, ok := m.check(ctx, r, c)
			out <- res{t, ok}
		}(c)
	}
	wg.Wait()
	close(out)
	var best *Target
	for x := range out {
		if !x.ok {
			continue
		}
		x := x
		if best == nil || prefer(r, x.t, *best) {
			best = &x.t
		}
	}
	if best != nil {
		best.Probed = probed
		m.store(r, *best, prev, hadPrev)
		return
	}
	m.mu.Lock()
	m.missing[r.Name] = fmt.Sprintf("%d candidate address(es) probed on %s, none answered like %s", probed, portsText(r.Ports), r.Title)
	if hadPrev {
		m.missing[r.Name] += fmt.Sprintf("; it was at %s", prev.Addr)
	}
	m.mu.Unlock()
}

func portsText(p []int) string {
	s := make([]string, len(p))
	for i, x := range p {
		s[i] = fmt.Sprint(x)
	}
	return strings.Join(s, "/")
}

// prefer picks between two matches: the path listed first in the role, then the lower address (stable).
func prefer(r Role, a, b Target) bool {
	ia, ib := viaRank(r, a.Via), viaRank(r, b.Via)
	if ia != ib {
		return ia < ib
	}
	return a.Addr.Less(b.Addr)
}

func viaRank(r Role, v Via) int {
	for i, x := range r.Via {
		if x == v {
			return i
		}
	}
	return len(r.Via)
}

func orderCandidates(r Role, cands []Candidate, prev Target) []Candidate {
	allowed := map[Via]bool{}
	for _, v := range r.Via {
		allowed[v] = true
	}
	var out []Candidate
	for _, c := range cands {
		if allowed[c.Via] && c.Addr.Is4() && c.Addr.IsPrivate() {
			out = append(out, c)
		}
	}
	score := func(c Candidate) int {
		s := 0
		if prev.MAC != "" && strings.EqualFold(c.MAC, prev.MAC) {
			s += 4
		}
		if r.Sticky != "" && (strings.EqualFold(c.MAC, r.Sticky) || c.Addr.String() == r.Sticky) {
			s += 3
		}
		if r.Hint != nil && r.Hint(c) {
			s += 2
		}
		return s
	}
	sort.SliceStable(out, func(i, j int) bool { return score(out[i]) > score(out[j]) })
	return out
}

// check probes one candidate on the role's ports and reports whether it is that service.
func (m *Map) check(ctx context.Context, r Role, c Candidate) (Target, bool) {
	for _, port := range r.Ports {
		p := m.probe(ctx, c, port)
		if p.Open && r.Match(p) {
			ev := fmt.Sprintf("port %d answered", port)
			switch {
			case p.Title != "":
				ev = fmt.Sprintf("port %d page title %q", port, p.Title)
			case p.Cert != "":
				ev = fmt.Sprintf("port %d certificate for %q", port, p.Cert)
			case p.Server != "":
				ev = fmt.Sprintf("port %d server %q", port, p.Server)
			}
			return Target{Role: r.Name, Title: r.Title, Addr: c.Addr, Via: c.Via, MAC: strings.ToLower(c.MAC), Evidence: ev, Verified: m.env.Now(), Port: port}, true
		}
	}
	return Target{}, false
}

func (m *Map) store(r Role, t, prev Target, hadPrev bool) {
	m.mu.Lock()
	if hadPrev && prev.Addr != t.Addr {
		t.Previous, t.MovedAt = prev.Addr.String(), m.env.Now()
	} else if hadPrev {
		t.Previous, t.MovedAt = prev.Previous, prev.MovedAt
	}
	m.found[r.Name] = t
	delete(m.missing, r.Name)
	cb := m.OnChange
	snap := m.snapshotLocked()
	m.mu.Unlock()
	if cb != nil && (!hadPrev || prev.Addr != t.Addr || prev.Via != t.Via) {
		cb(snap)
	}
}

var titleRe = regexp.MustCompile(`(?is)<title[^>]*>(.*?)</title>`)

// probe connects, and for web ports reads the first part of the front page. It never sends credentials.
func (m *Map) probe(ctx context.Context, c Candidate, port int) Probe {
	p := Probe{Addr: c.Addr, Via: c.Via, Port: port, MAC: strings.ToLower(c.MAC), Name: strings.ToLower(c.Name), Vendor: strings.ToLower(c.Vendor)}
	dctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	conn, err := m.env.Dial(dctx, c.Via, netip.AddrPortFrom(c.Addr, uint16(port)))
	if err != nil {
		return p
	}
	defer conn.Close()
	p.Open = true
	_ = conn.SetDeadline(time.Now().Add(2 * probeTimeout))
	var rw io.ReadWriter = conn
	if port == 443 || port == 8443 {
		tc := tls.Client(conn, &tls.Config{InsecureSkipVerify: true, ServerName: "", MinVersion: tls.VersionTLS10}) // identification only; nothing sensitive is sent
		if err := tc.HandshakeContext(dctx); err != nil {
			return p
		}
		p.TLS = true
		if st := tc.ConnectionState(); len(st.PeerCertificates) > 0 {
			p.Cert = st.PeerCertificates[0].Subject.CommonName
		}
		rw = tc
	}
	if port == 80 || port == 443 || port == 8080 || port == 8443 {
		status, server, body := httpGet(rw, c.Addr.String(), "/")
		p.Status, p.Server = status, server
		if mt := titleRe.FindStringSubmatch(body); mt != nil {
			p.Title = strings.TrimSpace(mt[1])
		}
		p.Body = strings.ToLower(server + "\n" + body)
		// TP-Link's front page is only a redirect; the model is on the page it points at.
		if strings.Contains(p.Body, "url=/webpages/index.html") {
			p.TPLink = true
			if more := m.fetch(ctx, c, port, "/webpages/index.html"); more != "" {
				p.Body += "\n" + strings.ToLower(more)
			}
		}
	}
	return p
}

// fetch reads one more page from the same candidate on a new connection (plain GET, no credentials).
func (m *Map) fetch(ctx context.Context, c Candidate, port int, path string) string {
	dctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	conn, err := m.env.Dial(dctx, c.Via, netip.AddrPortFrom(c.Addr, uint16(port)))
	if err != nil {
		return ""
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(2 * probeTimeout))
	var rw io.ReadWriter = conn
	if port == 443 || port == 8443 {
		tc := tls.Client(conn, &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS10})
		if tc.HandshakeContext(dctx) != nil {
			return ""
		}
		rw = tc
	}
	_, _, body := httpGet(rw, c.Addr.String(), path)
	return body
}

// Snapshot is the published picture.
type Snapshot struct {
	At       time.Time         `json:"at"`
	Services []Target          `json:"services"`
	Missing  map[string]string `json:"missing,omitempty"`
}

func (m *Map) Snapshot() Snapshot {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.snapshotLocked()
}

func (m *Map) snapshotLocked() Snapshot {
	s := Snapshot{At: m.env.Now(), Missing: map[string]string{}}
	for _, r := range m.roles {
		if t, ok := m.found[r.Name]; ok {
			s.Services = append(s.Services, t)
		} else if w := m.missing[r.Name]; w != "" {
			s.Missing[r.Name] = w
		}
	}
	return s
}

// Refresh verifies or searches every role once; used on a timer so the published map stays current without traffic.
func (m *Map) Refresh(ctx context.Context) {
	for _, r := range m.roles {
		m.mu.Lock()
		if t, ok := m.found[r.Name]; ok {
			t.Verified = time.Time{} // force a re-check
			m.found[r.Name] = t
		}
		m.mu.Unlock()
		_, _ = m.Resolve(ctx, r.Name)
	}
}

// httpGet sends a plain HTTP/1.1 GET with only a Host header and reads the response by its Content-Length (or to the end,
// capped). Small embedded web servers in home routers drop requests that carry extra headers such as Connection: close
// or a User-Agent, so nothing else is sent; this is identification only and carries no credentials.
func httpGet(rw io.ReadWriter, host, path string) (status int, server, body string) {
	fmt.Fprintf(rw, "GET %s HTTP/1.1\r\nHost: %s\r\n\r\n", path, host)
	resp, err := http.ReadResponse(bufio.NewReader(io.LimitReader(rw, 65536)), nil)
	if err != nil {
		return 0, "", ""
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 16384))
	return resp.StatusCode, resp.Header.Get("Server"), string(raw)
}
