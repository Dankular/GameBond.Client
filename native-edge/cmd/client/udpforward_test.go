package main

import "testing"

func TestParseUDPForward(t *testing.T) {
	l, tgt, reply, err := parseUDPForward("127.0.0.1:14003=10.78.0.13:4003 reply=4002")
	if err != nil || l != "127.0.0.1:14003" || tgt.String() != "10.78.0.13:4003" || reply != 4002 {
		t.Fatalf("got %v %v %v %v", l, tgt, reply, err)
	}
	if _, _, reply, _ = parseUDPForward("127.0.0.1:1=10.78.0.13:4003"); reply != 4003 {
		t.Fatalf("reply should default to the target port, got %d", reply)
	}
	for _, bad := range []string{"0.0.0.0:1=10.78.0.13:4003", "127.0.0.1:1=8.8.8.8:53", "127.0.0.1:1", "127.0.0.1:1=10.0.0.1:1 reply=0"} {
		if _, _, _, err := parseUDPForward(bad); err == nil {
			t.Fatalf("%q should be rejected", bad)
		}
	}
}
