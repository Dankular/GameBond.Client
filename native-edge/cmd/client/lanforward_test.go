package main

import "testing"

func TestParseForwardTarget(t *testing.T) {
	for _, tc := range []struct {
		in     string
		direct bool
		bad    bool
	}{
		{"10.78.0.11:80", false, false},
		{"host:192.168.0.1:80", true, false},
		{"host:8.8.8.8:80", false, true},   // host targets must be private
		{"host:10.78.0.11", false, true},   // no port
		{"[::1]:80", false, true},          // IPv4 only
		{"nonsense", false, true},
	} {
		to, direct, err := parseForwardTarget(tc.in)
		if tc.bad != (err != nil) || (!tc.bad && direct != tc.direct) {
			t.Errorf("%q: got %v direct=%v err=%v", tc.in, to, direct, err)
		}
	}
}
