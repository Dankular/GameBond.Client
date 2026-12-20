package stackio

import (
	"bytes"
	"testing"
	"time"
)

func TestRoundTripAndRejections(t *testing.T) {
	var b bytes.Buffer
	w := NewWriter(&b)
	pkt := bytes.Repeat([]byte{1}, 1280)
	big := bytes.Repeat([]byte{2}, 3000)
	if err := w.Write(KindPacket, pkt); err != nil {
		t.Fatal(err)
	}
	if err := w.Write(KindStackEvent, big); err != nil { // control JSON may exceed the MTU
		t.Fatal(err)
	}
	if w.Write(KindPacket, make([]byte, 1281)) == nil || w.Write(KindPacket, nil) == nil {
		t.Fatal("invalid frame written")
	}
	for _, want := range [][]byte{pkt, big} {
		f, err := Read(&b)
		if err != nil || !bytes.Equal(f.Payload, want) {
			t.Fatalf("frame mismatch %v", err)
		}
	}
	// Wire bytes must equal Python's struct.pack('!BH').
	b.Reset()
	NewWriter(&b).Write(3, []byte("x"))
	if !bytes.Equal(b.Bytes(), []byte{3, 0, 1, 'x'}) {
		t.Fatalf("wire %x", b.Bytes())
	}
	for _, bad := range [][]byte{{0, 0, 0}, {0, 5, 0, 1}, {2}} {
		if _, err := Read(bytes.NewReader(bad)); err == nil {
			t.Fatalf("accepted %x", bad)
		}
	}
}

type stuckWriter struct{ block chan struct{} }

func (s stuckWriter) Write(p []byte) (int, error) { <-s.block; return len(p), nil }

func TestTryWriteNeverBlocksOnStuckPipe(t *testing.T) {
	sw := stuckWriter{block: make(chan struct{})}
	defer close(sw.block)
	w := NewWriter(sw)
	done := make(chan struct{})
	go func() {
		for i := 0; i < 10000; i++ {
			w.TryWrite(KindPacket, []byte{1, 2, 3})
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("TryWrite blocked on a stuck pipe")
	}
	if w.Dropped.Load() == 0 {
		t.Fatal("expected drops once the queue filled")
	}
}

func TestRespondDoesNotBlockWhenPipeIsStuck(t *testing.T) {
	sw := stuckWriter{block: make(chan struct{})}
	defer close(sw.block)
	b := &Bridge{Out: NewWriter(sw)}
	done := make(chan struct{})
	go func() {
		for i := 0; i < 5000; i++ {
			b.Deliver([]byte{0x45, 0, 0, 20, 0, 0, 0, 0, 64, 17, 0, 0, 1, 1, 1, 1, 2, 2, 2, 2})
			_ = b.Respond(map[string]any{"ok": true})
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Respond or Deliver blocked on a stuck pipe")
	}
}

func TestWriteBeatShowsAStuckWrite(t *testing.T) {
	sw := stuckWriter{block: make(chan struct{})}
	w := NewWriter(sw)
	if !w.WriteBeat().IsZero() {
		t.Fatal("no write in flight yet")
	}
	go w.Write(KindPacket, []byte{1, 2, 3})
	deadline := time.Now().Add(2 * time.Second)
	for w.WriteBeat().IsZero() && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if w.WriteBeat().IsZero() {
		t.Fatal("a blocked write did not show as in flight")
	}
	close(sw.block)
	for !w.WriteBeat().IsZero() && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if !w.WriteBeat().IsZero() {
		t.Fatal("beat did not clear after the write finished")
	}
}
