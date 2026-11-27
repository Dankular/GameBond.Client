// Package segstate is the client's declaration of the bridged segment: DHCP range, DNS upstreams,
// reservations and the device table. The client owns it; exits and the control plane follow it.
// See docs/client-authoritative-l2.md.
package segstate

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"gamebond.local/nativeedge/atomicio"
)

// Version is the wire version of Document.
const Version = 1

// Device kinds.
const (
	KindReserved = "reserved"
	KindDynamic  = "dynamic"
)

// Document is the v1 wire format.
type Document struct {
	Version      int           `json:"version"`
	SegmentID    string        `json:"segment_id"`
	Revision     int64         `json:"revision"` // unix milliseconds, strictly increasing
	UpdatedAt    string        `json:"updated_at"`
	DHCP         DHCP          `json:"dhcp"`
	DNS          DNS           `json:"dns"`
	Reservations []Reservation `json:"reservations"`
	Devices      []Device      `json:"devices"`
}

// DHCP is the dynamic range and lease settings.
type DHCP struct {
	RangeStart   string `json:"range_start"`
	RangeEnd     string `json:"range_end"`
	LeaseSeconds int    `json:"lease_seconds"`
	Gateway      string `json:"gateway"`
	MTU          int    `json:"mtu"`
}

// DNS is the resolver configuration.
type DNS struct {
	Upstreams []string `json:"upstreams"`
}

// Reservation pins an address to a MAC.
type Reservation struct {
	MAC  string `json:"mac"`
	IP   string `json:"ip"`
	Name string `json:"name"`
}

// Device is one device seen on the segment. LeaseExpires and LastSeen are RFC3339 and omitted when
// unknown.
type Device struct {
	MAC          string `json:"mac"`
	IP           string `json:"ip"`
	Name         string `json:"name"`
	Kind         string `json:"kind"`
	LeaseExpires string `json:"lease_expires,omitempty"`
	LastSeen     string `json:"last_seen,omitempty"`
	Port         string `json:"port"`
}

// Config is the part of the document that comes from configuration and provisioning.
type Config struct {
	DHCP         DHCP
	DNSUpstreams []string
	Reservations []Reservation
}

// Store holds the live document, persists it atomically and notifies listeners. Mutators only mark
// the document dirty; a flush (debounced) assigns the new revision, so a burst of changes yields one
// revision.
type Store struct {
	mu       sync.Mutex
	path     string
	now      func() time.Time
	debounce time.Duration

	segmentID string
	cfg       Config
	devices   map[string]*Device // by lower-case MAC
	revision  int64
	dirty     bool
	changed   []func(Document)
	kick      chan struct{}
	writeErrs uint64
}

// Open creates the store. A readable persisted file at path restores the revision floor and the
// device table, so revisions stay monotonic across restarts. An empty path disables persistence.
func Open(path, segmentID string, now func() time.Time) *Store {
	if now == nil {
		now = time.Now
	}
	if segmentID == "" {
		segmentID = "home-lan"
	}
	s := &Store{path: path, now: now, debounce: time.Second, segmentID: segmentID, devices: map[string]*Device{}, kick: make(chan struct{}, 1)}
	if path != "" {
		var d Document
		if err := atomicio.ReadJSONShared(path, 0, &d); err == nil && d.Version == Version && d.SegmentID == segmentID {
			s.revision = d.Revision
			for i := range d.Devices {
				dev := d.Devices[i]
				dev.MAC = strings.ToLower(dev.MAC)
				s.devices[dev.MAC] = &dev
			}
		}
	}
	return s
}

// SetDebounce overrides the 1 s debounce (tests).
func (s *Store) SetDebounce(d time.Duration) {
	s.mu.Lock()
	s.debounce = d
	s.mu.Unlock()
}

// WriteErrors is how many persists failed.
func (s *Store) WriteErrors() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.writeErrs
}

// OnChange registers a listener called (outside the lock) with each new revision, in order.
func (s *Store) OnChange(f func(Document)) {
	s.mu.Lock()
	s.changed = append(s.changed, f)
	s.mu.Unlock()
}

func (s *Store) markLocked() {
	s.dirty = true
	select {
	case s.kick <- struct{}{}:
	default:
	}
}

// SetConfig replaces the configured part of the document. It is a change only when it differs, and
// reserved devices follow the reservations.
func (s *Store) SetConfig(c Config) {
	c.Reservations = append([]Reservation{}, c.Reservations...)
	for i := range c.Reservations {
		c.Reservations[i].MAC = strings.ToLower(c.Reservations[i].MAC)
	}
	sort.Slice(c.Reservations, func(i, j int) bool { return c.Reservations[i].MAC < c.Reservations[j].MAC })
	c.DNSUpstreams = append([]string{}, c.DNSUpstreams...)
	s.mu.Lock()
	defer s.mu.Unlock()
	if sameConfig(s.cfg, c) {
		return
	}
	s.cfg = c
	for mac, d := range s.devices { // a reservation that went away leaves a dynamic device
		if _, ok := s.reservedLocked(mac); !ok && d.Kind == KindReserved {
			d.Kind = KindDynamic
		}
	}
	for _, r := range c.Reservations {
		d := s.deviceLocked(r.MAC)
		d.Kind, d.IP, d.Name = KindReserved, r.IP, r.Name
	}
	s.markLocked()
}

func sameConfig(a, b Config) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return string(x) == string(y)
}

func (s *Store) deviceLocked(mac string) *Device {
	mac = strings.ToLower(mac)
	d := s.devices[mac]
	if d == nil {
		d = &Device{MAC: mac, Kind: KindDynamic}
		s.devices[mac] = d
	}
	return d
}

func (s *Store) reservedLocked(mac string) (Reservation, bool) {
	for _, r := range s.cfg.Reservations {
		if r.MAC == mac {
			return r, true
		}
	}
	return Reservation{}, false
}

// Lease records a granted lease. A reserved MAC stays kind reserved.
func (s *Store) Lease(mac, ip, name string, expires time.Time, reserved bool) {
	mac = strings.ToLower(mac)
	s.mu.Lock()
	defer s.mu.Unlock()
	d := s.deviceLocked(mac)
	kind := KindDynamic
	if _, ok := s.reservedLocked(mac); ok || reserved {
		kind = KindReserved
	}
	exp := expires.UTC().Format(time.RFC3339)
	// A reservation names its device; a DHCP hostname only names a device that has no name yet.
	setName := name != "" && (kind == KindDynamic || d.Name == "") && d.Name != name
	changed := d.IP != ip || d.Kind != kind || d.LeaseExpires != exp || setName
	d.IP, d.Kind, d.LeaseExpires, d.LastSeen = ip, kind, exp, s.now().UTC().Format(time.RFC3339)
	if setName {
		d.Name = name
	}
	if changed {
		s.markLocked()
	}
}

// Release drops a lease: the device stays in the table but without an address (dynamic) or lease.
func (s *Store) Release(mac string) {
	mac = strings.ToLower(mac)
	s.mu.Lock()
	defer s.mu.Unlock()
	d := s.devices[mac]
	if d == nil {
		return
	}
	if _, ok := s.reservedLocked(mac); !ok {
		d.IP = ""
	}
	d.LeaseExpires = ""
	s.markLocked()
}

// Seen notes a device on the bridge. A device not yet known (or on a new port) is a change; a known
// one only has its last_seen refreshed, which rides along with the next revision.
func (s *Store) Seen(mac, port string) {
	mac = strings.ToLower(mac)
	s.mu.Lock()
	defer s.mu.Unlock()
	d := s.devices[mac]
	changed := d == nil
	if changed {
		d = s.deviceLocked(mac)
	}
	d.LastSeen = s.now().UTC().Format(time.RFC3339)
	if d.Port != port {
		d.Port = port
		changed = true
	}
	if changed {
		s.markLocked()
	}
}

// Prune forgets dynamic devices whose lease expired and that have not been seen for maxAge.
func (s *Store) Prune(maxAge time.Duration) {
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	for mac, d := range s.devices {
		if d.Kind != KindDynamic {
			continue
		}
		if _, ok := s.reservedLocked(mac); ok {
			continue
		}
		if exp, err := time.Parse(time.RFC3339, d.LeaseExpires); err == nil && now.Before(exp) {
			continue
		}
		if seen, err := time.Parse(time.RFC3339, d.LastSeen); err == nil && now.Sub(seen) < maxAge {
			continue
		}
		delete(s.devices, mac)
		s.markLocked()
	}
}

// Snapshot returns the current document without changing the revision.
func (s *Store) Snapshot() Document {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.docLocked()
}

func (s *Store) docLocked() Document {
	d := Document{Version: Version, SegmentID: s.segmentID, Revision: s.revision, UpdatedAt: s.now().UTC().Format(time.RFC3339),
		DHCP: s.cfg.DHCP, DNS: DNS{Upstreams: append([]string{}, s.cfg.DNSUpstreams...)},
		Reservations: append([]Reservation{}, s.cfg.Reservations...), Devices: make([]Device, 0, len(s.devices))}
	for _, dev := range s.devices {
		d.Devices = append(d.Devices, *dev)
	}
	sort.Slice(d.Devices, func(i, j int) bool { return d.Devices[i].MAC < d.Devices[j].MAC })
	return d
}

// Flush publishes pending changes now: it assigns the next revision (unix ms, strictly above the
// previous one), persists atomically and notifies listeners. It reports whether anything changed.
func (s *Store) Flush() bool {
	s.mu.Lock()
	if !s.dirty {
		s.mu.Unlock()
		return false
	}
	s.dirty = false
	rev := s.now().UnixMilli()
	if rev <= s.revision {
		rev = s.revision + 1
	}
	s.revision = rev
	doc := s.docLocked()
	path := s.path
	listeners := append([]func(Document){}, s.changed...)
	s.mu.Unlock()
	if path != "" {
		if err := Save(path, doc); err != nil {
			s.mu.Lock()
			s.writeErrs++
			s.mu.Unlock()
		}
	}
	for _, f := range listeners {
		f(doc)
	}
	return true
}

// Run flushes pending changes, debounced, until ctx ends.
func (s *Store) Run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			s.Flush()
			return
		case <-s.kick:
		}
		s.mu.Lock()
		d := s.debounce
		s.mu.Unlock()
		select {
		case <-ctx.Done():
			s.Flush()
			return
		case <-time.After(d):
		}
		s.Flush()
	}
}

// Save writes the document atomically.
func Save(path string, d Document) error {
	data, err := json.MarshalIndent(d, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return atomicio.WriteFileAtomic(path, data, 0o600)
}

// Load reads a persisted document.
func Load(path string) (Document, error) {
	var d Document
	if err := atomicio.ReadJSONShared(path, 0, &d); err != nil {
		return d, err
	}
	if d.Version != Version {
		return d, errors.New("segstate: unsupported version")
	}
	return d, nil
}
