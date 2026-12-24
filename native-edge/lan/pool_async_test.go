package lan

import (
	"net/netip"
	"path/filepath"
	"testing"
	"time"
)

func poolRow(mac byte, ip string) PoolLease {
	return PoolLease{Network: "lan", IP: netip.MustParseAddr(ip), MAC: [6]byte{2, 0, 0, 0, 0, mac}, Granted: time.Unix(1000, 0), Expires: time.Now().Add(time.Hour)}
}

// Leases are written in the background; Flush is the point at which they are on disk.
func TestPoolLeasesPersistAfterFlush(t *testing.T) {
	path := filepath.Join(t.TempDir(), "leases.json")
	table := OpenPoolLeaseTable(path)
	table.Put(poolRow(1, "10.78.0.100"))
	table.Put(poolRow(2, "10.78.0.101"))
	table.Flush()
	reopened := OpenPoolLeaseTable(path)
	if _, ok := reopened.GetByIP("lan", netip.MustParseAddr("10.78.0.100")); !ok {
		t.Fatal("first lease not persisted")
	}
	if _, ok := reopened.GetByIP("lan", netip.MustParseAddr("10.78.0.101")); !ok {
		t.Fatal("second lease not persisted")
	}
	if table.WriteErrors != 0 {
		t.Fatalf("write errors: %d", table.WriteErrors)
	}
}

// A burst of renewals must end with the newest state on disk, however the writes were coalesced.
func TestPoolLeaseBurstEndsWithNewestState(t *testing.T) {
	path := filepath.Join(t.TempDir(), "leases.json")
	table := OpenPoolLeaseTable(path)
	for i := 0; i < 200; i++ {
		table.Put(poolRow(1, "10.78.0.100"))
	}
	table.Put(poolRow(9, "10.78.0.109"))
	table.Flush()
	if _, ok := OpenPoolLeaseTable(path).GetByIP("lan", netip.MustParseAddr("10.78.0.109")); !ok {
		t.Fatal("the last lease of the burst is missing from the file")
	}
}

// Put must not wait for the disk: it only hands the snapshot to the writer.
func TestPoolLeasePutDoesNotWriteInline(t *testing.T) {
	table := OpenPoolLeaseTable(filepath.Join(t.TempDir(), "leases.json"))
	table.mu.Lock()
	table.writing = true // a writer is already busy: Put must queue and return at once
	table.mu.Unlock()
	done := make(chan struct{})
	go func() { table.Put(poolRow(1, "10.78.0.100")); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Put blocked behind the writer")
	}
	table.mu.Lock()
	queued := table.pending != nil
	table.writing = false
	table.pending = nil
	table.mu.Unlock()
	if !queued {
		t.Fatal("Put did not queue a snapshot")
	}
}
