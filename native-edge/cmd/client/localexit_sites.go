package main

import (
	"net/netip"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

const (
	siteMinTTL = 10 * time.Minute // learned addresses stay diverted at least this long
	siteMaxTTL = 6 * time.Hour
)

// siteRules decides which destinations a device reaches through the local line: names that end in one of
// the configured domains, and the addresses those names resolved to (learned from the DNS answers the
// local line returned, so they are the addresses a local viewer would be given).
type siteRules struct {
	domains []string // lower case, no leading dot

	mu    sync.Mutex
	addrs map[netip.Addr]time.Time // address -> expiry
}

func newSiteRules(domains []string) *siteRules {
	r := &siteRules{addrs: map[netip.Addr]time.Time{}}
	for _, d := range domains {
		d = strings.Trim(strings.ToLower(strings.TrimSpace(d)), ".")
		if d != "" {
			r.domains = append(r.domains, d)
		}
	}
	return r
}

// matchName reports whether name is one of the domains or a subdomain of one.
func (r *siteRules) matchName(name string) bool {
	name = strings.Trim(strings.ToLower(name), ".")
	for _, d := range r.domains {
		if name == d || strings.HasSuffix(name, "."+d) {
			return true
		}
	}
	return false
}

// queryName returns the first question name of a DNS query payload.
func queryName(payload []byte) (string, bool) {
	var p dnsmessage.Parser
	h, err := p.Start(payload)
	if err != nil || h.Response {
		return "", false
	}
	q, err := p.Question()
	if err != nil {
		return "", false
	}
	return q.Name.String(), true
}

// learn records the IPv4 addresses of a DNS response whose question matches. It returns how many it added.
func (r *siteRules) learn(payload []byte, now time.Time) int {
	var p dnsmessage.Parser
	h, err := p.Start(payload)
	if err != nil || !h.Response {
		return 0
	}
	q, err := p.Question()
	if err != nil || !r.matchName(q.Name.String()) {
		return 0
	}
	if err := p.SkipAllQuestions(); err != nil {
		return 0
	}
	added := 0
	r.mu.Lock()
	defer r.mu.Unlock()
	for {
		a, err := p.AnswerHeader()
		if err != nil {
			break
		}
		if a.Type != dnsmessage.TypeA {
			if p.SkipAnswer() != nil {
				break
			}
			continue
		}
		res, err := p.AResource()
		if err != nil {
			break
		}
		ttl := time.Duration(a.TTL) * time.Second
		ttl = min(max(ttl, siteMinTTL), siteMaxTTL)
		addr := netip.AddrFrom4(res.A)
		if _, known := r.addrs[addr]; !known {
			added++
		}
		r.addrs[addr] = now.Add(ttl)
	}
	for k, exp := range r.addrs {
		if now.After(exp) {
			delete(r.addrs, k)
		}
	}
	return added
}

// has reports whether dst is a learned, unexpired address.
func (r *siteRules) has(dst netip.Addr, now time.Time) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	exp, ok := r.addrs[dst]
	return ok && now.Before(exp)
}

func (r *siteRules) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.addrs)
}
