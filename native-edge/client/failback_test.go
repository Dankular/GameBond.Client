package client

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/Dankular/GameBond.Core/bond"
)

func roleProvisioning(exit string, mode bond.GatewayMode, authority string) *bond.GatewayProvisioning {
	return &bond.GatewayProvisioning{Revision: 1, TopologyID: "t", SegmentID: "s", ExitID: exit, Mode: mode, DHCPAuthorityID: authority,
		Link: bond.GatewayLinkProvisioning{ClientAddress: "10.78.0.2/24", ExitAddress: "10.78.0.1", MTU: 1400}}
}

// failbackRun connects to exits a (the configured first exit) and b with the given roles and returns the
// exit status after the client has had time to act on them.
func failbackRun(t *testing.T, a, b *bond.GatewayProvisioning) (ExitStatus, string, string) {
	t.Helper()
	probeFirst, probeEvery, probeTimeout = 200*time.Millisecond, time.Hour, 2*time.Second
	roleFailbackAfter = 800 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	t.Cleanup(cancel)
	key, session := bytes.Repeat([]byte{9}, 32), bytes.Repeat([]byte{8}, 16)
	var gotA, gotB counted
	addrA := loopbackServerRole(t, ctx, key, session, gotA.add, a)
	addrB := loopbackServerRole(t, ctx, key, session, gotB.add, b)
	switched := make(chan string, 4)
	c := failoverClient(t, ctx, key, session, addrA, addrB, switched)
	waitReady(t, c, 2, 8*time.Second)
	select {
	case <-switched:
	case <-time.After(6 * time.Second):
	}
	time.Sleep(500 * time.Millisecond)
	return c.Snapshot().Exit, addrA.String(), addrB.String()
}

func TestFailbackFollowsThePrimaryRole(t *testing.T) {
	// the configured first exit is passthrough, the standby is the primary gateway: the client follows the role
	ex, _, b := failbackRun(t, roleProvisioning("a", bond.GatewayPassthrough, "b"), roleProvisioning("b", bond.GatewayPrimary, "b"))
	if ex.Active.String() != b || ex.Switches != 1 {
		t.Fatalf("client stayed on the passthrough exit: %+v", ex)
	}
}

func TestFailbackLeavesAPrimaryActiveExitAlone(t *testing.T) {
	ex, a, _ := failbackRun(t, roleProvisioning("a", bond.GatewayPrimary, "a"), roleProvisioning("b", bond.GatewayPassthrough, "a"))
	if ex.Active.String() != a || ex.Switches != 0 {
		t.Fatalf("client left the primary exit: %+v", ex)
	}
}

func TestFailbackIgnoresExitsWithoutRoles(t *testing.T) {
	ex, a, _ := failbackRun(t, nil, nil)
	if ex.Active.String() != a || ex.Switches != 0 {
		t.Fatalf("client switched with no role information: %+v", ex)
	}
}

func TestFailbackNeverMovesToAnotherTopology(t *testing.T) {
	other := roleProvisioning("b", bond.GatewayPrimary, "b")
	other.TopologyID = "other"
	ex, a, _ := failbackRun(t, roleProvisioning("a", bond.GatewayPassthrough, "b"), other)
	if ex.Active.String() != a || ex.Switches != 0 {
		t.Fatalf("client followed a primary from a different topology: %+v", ex)
	}
}
