package lan

import (
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

type slowIO struct {
	rx     chan []byte
	wrote  atomic.Int64
	delay  time.Duration
	failRd atomic.Bool
}

func (s *slowIO) MAC() [6]byte { return [6]byte{2} }
func (s *slowIO) Write(f []byte) error {
	time.Sleep(s.delay)
	s.wrote.Add(1)
	return nil
}
func (s *slowIO) Read(d time.Duration) ([]byte, error) {
	if s.failRd.Load() {
		return nil, errors.New("adapter removed")
	}
	select {
	case f := <-s.rx:
		return f, nil
	case <-time.After(d):
		return nil, nil
	}
}
func (s *slowIO) Close() error { return nil }

func TestThreadedIOWriteDoesNotBlockCallerAndKeepsOrderOfReads(t *testing.T) {
	in := &slowIO{rx: make(chan []byte, 64), delay: 2 * time.Millisecond}
	th := NewThreadedIO(in, 256)
	defer th.Close()
	start := time.Now()
	for i := 0; i < 100; i++ {
		th.Write(make([]byte, 60))
	}
	if el := time.Since(start); el > 50*time.Millisecond {
		t.Fatalf("100 writes against a 2ms driver blocked the caller for %v", el)
	}
	deadline := time.Now().Add(2 * time.Second)
	for in.wrote.Load() < 100 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if in.wrote.Load() != 100 {
		t.Fatalf("driver saw %d of 100 writes", in.wrote.Load())
	}
	for i := 0; i < 10; i++ {
		in.rx <- []byte{byte(i), 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}
	}
	for i := 0; i < 10; i++ {
		f, err := th.Read(time.Second)
		if err != nil || f == nil || f[0] != byte(i) {
			t.Fatalf("read %d: frame %v err %v", i, f, err)
		}
	}
}

func TestThreadedIOSurfacesReaderFailureAndDropsInsteadOfBlocking(t *testing.T) {
	in := &slowIO{rx: make(chan []byte, 1), delay: 50 * time.Millisecond}
	th := NewThreadedIO(in, 4)
	for i := 0; i < 50; i++ { // far more than the queue plus the slow driver can take
		th.Write(make([]byte, 60))
	}
	if th.TxDropped.Load() == 0 {
		t.Fatal("a full queue must drop and count, not block")
	}
	in.failRd.Store(true)
	if _, err := th.Read(time.Second); err == nil {
		t.Fatal("reader failure must reach Read")
	}
	th.Close()
}
