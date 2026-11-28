package appconfig

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/netip"
	"strings"
)

// ParseConfig decodes JSON keeping integers distinguishable from floats, as
// Python's `type(x) is int` checks require.
func ParseConfig(raw []byte) (map[string]any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		return nil, err
	}
	return m, nil
}

// IPv4 mirrors ipaddress.IPv4Address(x): dotted quad without leading zeros,
// or an integer 0..2^32-1 (bools count as ints in Python).
func IPv4(v any) (netip.Addr, error) {
	switch x := v.(type) {
	case string:
		a, err := netip.ParseAddr(x)
		if err != nil || !a.Is4() || strings.Contains(x, "%") {
			return netip.Addr{}, fmt.Errorf("invalid IPv4 address %q", x)
		}
		return a, nil
	case bool:
		n := uint32(0)
		if x {
			n = 1
		}
		return netip.AddrFrom4([4]byte{byte(n >> 24), byte(n >> 16), byte(n >> 8), byte(n)}), nil
	case json.Number:
		i, ok := isInt(x)
		if !ok || i < 0 || i > math.MaxUint32 {
			return netip.Addr{}, errors.New("invalid IPv4 address")
		}
		n := uint32(i)
		return netip.AddrFrom4([4]byte{byte(n >> 24), byte(n >> 16), byte(n >> 8), byte(n)}), nil
	}
	return netip.Addr{}, errors.New("invalid IPv4 address")
}
