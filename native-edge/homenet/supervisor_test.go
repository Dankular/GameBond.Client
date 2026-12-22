package homenet

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type fakeProc struct {
	done chan error
	once sync.Once
	kill atomic.Bool
}

func newProc() *fakeProc        { return &fakeProc{done: make(chan error, 1)} }
func (p *fakeProc) Wait() error { return <-p.done }
func (p *fakeProc) Kill() error { p.kill.Store(true); p.once.Do(func() { p.done <- nil }); return nil }
func (p *fakeProc) die()        { p.once.Do(func() { p.done <- errors.New("exit status 1") }) }

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for i := 0; i < 600; i++ {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("timed out: " + what)
}

func TestStartsWithTheClientRestartsOnDeathAndStopsWithIt(t *testing.T) {
	var running atomic.Bool
	var starts atomic.Int32
	var cur atomic.Pointer[fakeProc]
	s := &Supervisor{Tick: 5 * time.Millisecond, Grace: 20 * time.Millisecond, Backoff: 10 * time.Millisecond,
		Running: running.Load, Alive: func(context.Context) bool { return false },
		Start: func() (Proc, error) { starts.Add(1); p := newProc(); cur.Store(p); return p, nil }}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { s.Run(ctx); close(done) }()

	time.Sleep(60 * time.Millisecond)
	if starts.Load() != 0 {
		t.Fatal("HomeNet must not start while the client is down")
	}
	running.Store(true)
	waitFor(t, "start after the grace period", func() bool { return starts.Load() == 1 })
	if !s.Status().Managed {
		t.Fatal("status says it is managed")
	}
	cur.Load().die()
	waitFor(t, "restart after a crash", func() bool { return starts.Load() == 2 })
	if s.Status().Restarts != 1 || s.Status().LastExit == "" {
		t.Fatal(s.Status())
	}
	running.Store(false)
	p := cur.Load()
	waitFor(t, "stop after the client stops", func() bool { return p.kill.Load() })
	cancel()
	<-done
}

func TestAdoptsARunningHomeNetAndNeverDoubleStarts(t *testing.T) {
	var starts atomic.Int32
	s := &Supervisor{Tick: 5 * time.Millisecond, Grace: 10 * time.Millisecond,
		Running: func() bool { return true }, Alive: func(context.Context) bool { return true },
		Start: func() (Proc, error) { starts.Add(1); return newProc(), nil }}
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	s.Run(ctx)
	if starts.Load() != 0 || s.Status().Managed {
		t.Fatal("something already serves the port: leave it alone", starts.Load())
	}
}

func TestStartFailureBacksOffAndTheProcessDiesWithTheSupervisor(t *testing.T) {
	var starts atomic.Int32
	s := &Supervisor{Tick: 5 * time.Millisecond, Grace: 5 * time.Millisecond,
		Running: func() bool { return true }, Alive: func(context.Context) bool { return false },
		Start: func() (Proc, error) { starts.Add(1); return nil, errors.New("python not found") }}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	s.Run(ctx)
	if n := starts.Load(); n < 1 || n > 2 {
		t.Fatal("failed starts are retried with a delay, not in a loop:", n)
	}
	var started atomic.Pointer[fakeProc]
	s2 := &Supervisor{Tick: 5 * time.Millisecond, Grace: 5 * time.Millisecond,
		Running: func() bool { return true }, Alive: func(context.Context) bool { return false },
		Start: func() (Proc, error) { p := newProc(); started.Store(p); return p, nil }}
	ctx2, cancel2 := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { s2.Run(ctx2); close(done) }()
	waitFor(t, "started", func() bool { return started.Load() != nil })
	cancel2()
	<-done
	if !started.Load().kill.Load() {
		t.Fatal("when the tray stops, HomeNet stops with it")
	}
}
