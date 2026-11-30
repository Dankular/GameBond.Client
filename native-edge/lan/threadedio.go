package lan

import (
	"sync"
	"sync/atomic"
	"time"
)

// ThreadedIO runs an adapter's driver calls on their own goroutines. The Windows Packet Filter driver moves one
// frame per ioctl, so the cost of each read and write lands on whichever goroutine called it; with the bridge's
// processing loop in that position, a burst in one direction stalls the other. ThreadedIO gives the reader and
// the writer a goroutine each, behind bounded queues, so the driver ioctls overlap with the bridge's forwarding.
// Order within each direction is unchanged. A full queue drops (and counts) like a full NIC ring, never blocks the
// caller, and a slow driver cannot stall the tunnel.
type ThreadedIO struct {
	inner FrameIO
	rx    chan []byte
	tx    chan []byte
	quit  chan struct{}
	wg    sync.WaitGroup
	once  sync.Once

	errMu sync.Mutex
	err   error

	RxDropped atomic.Uint64
	TxDropped atomic.Uint64
}

// NewThreadedIO wraps inner. queue is the depth of each direction's queue (default 4096).
func NewThreadedIO(inner FrameIO, queue int) *ThreadedIO {
	if queue <= 0 {
		queue = 4096
	}
	t := &ThreadedIO{inner: inner, rx: make(chan []byte, queue), tx: make(chan []byte, queue), quit: make(chan struct{})}
	t.wg.Add(2)
	go t.readLoop()
	go t.writeLoop()
	return t
}

func (t *ThreadedIO) setErr(err error) {
	t.errMu.Lock()
	if t.err == nil {
		t.err = err
	}
	t.errMu.Unlock()
}

func (t *ThreadedIO) failure() error {
	t.errMu.Lock()
	defer t.errMu.Unlock()
	return t.err
}

func (t *ThreadedIO) readLoop() {
	defer t.wg.Done()
	for {
		select {
		case <-t.quit:
			return
		default:
		}
		f, err := t.inner.Read(100 * time.Millisecond)
		if err != nil {
			t.setErr(err)
			close(t.rx)
			return
		}
		if f == nil {
			continue
		}
		select {
		case t.rx <- f:
		default:
			t.RxDropped.Add(1)
		}
	}
}

func (t *ThreadedIO) writeLoop() {
	defer t.wg.Done()
	for {
		select {
		case <-t.quit:
			return
		case f := <-t.tx:
			if err := t.inner.Write(f); err != nil {
				t.TxDropped.Add(1)
			}
		}
	}
}

func (t *ThreadedIO) MAC() [6]byte { return t.inner.MAC() }

// Write queues a frame for the writer goroutine. The frame is copied, so the caller may reuse its buffer.
func (t *ThreadedIO) Write(frame []byte) error {
	select {
	case <-t.quit:
		return ErrClosed
	default:
	}
	cp := append([]byte(nil), frame...)
	select {
	case t.tx <- cp:
	default:
		t.TxDropped.Add(1)
	}
	return nil
}

// Read returns the next received frame, (nil, nil) after the timeout, or the reader's failure once it has died.
func (t *ThreadedIO) Read(timeout time.Duration) ([]byte, error) {
	select {
	case f, ok := <-t.rx:
		if !ok {
			return nil, t.failure()
		}
		return f, nil
	default:
	}
	select {
	case f, ok := <-t.rx:
		if !ok {
			return nil, t.failure()
		}
		return f, nil
	case <-t.quit:
		return nil, ErrClosed
	case <-time.After(timeout):
		return nil, nil
	}
}

// Close stops both goroutines and closes the adapter.
func (t *ThreadedIO) Close() error {
	var err error
	t.once.Do(func() {
		close(t.quit)
		err = t.inner.Close()
		t.wg.Wait()
	})
	return err
}
