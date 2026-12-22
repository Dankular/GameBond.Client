package homenet

import (
	"context"
	"sync"
	"time"
)

// Proc is a started HomeNet process.
type Proc interface {
	Wait() error
	Kill() error
}

// Supervisor keeps HomeNet running exactly while the GameBond client runs. HomeNet depends on the client (its loopback
// forwards to the routers, the devolo unit and the dish are the client's), so it is started a little after the client
// is up, restarted with a growing delay when it dies, and stopped a little after the client stops. If something
// already answers on HomeNet's port (a manual start, an earlier run) it is left alone and used as it is.
type Supervisor struct {
	Running func() bool                // the client runtime is up
	Alive   func(context.Context) bool // something already serves HomeNet's port
	Start   func() (Proc, error)
	Log     func(format string, args ...any)
	Now     func() time.Time
	Tick    time.Duration
	Grace   time.Duration // client up this long before starting, down this long before stopping
	Backoff time.Duration // first delay before a restart (default 5 s); doubles to twelve times that

	mu    sync.Mutex
	state Status
}

// Status is for the GUI and the logs.
type Status struct {
	Managed  bool      `json:"managed"` // this supervisor started the running process
	Restarts int       `json:"restarts"`
	Since    time.Time `json:"since,omitempty"`
	LastExit string    `json:"last_exit,omitempty"`
}

func (s *Supervisor) Status() Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state
}

func (s *Supervisor) set(f func(*Status)) {
	s.mu.Lock()
	f(&s.state)
	s.mu.Unlock()
}

func (s *Supervisor) Run(ctx context.Context) {
	if s.Now == nil {
		s.Now = time.Now
	}
	if s.Tick <= 0 {
		s.Tick = 5 * time.Second
	}
	if s.Grace <= 0 {
		s.Grace = 20 * time.Second
	}
	if s.Backoff <= 0 {
		s.Backoff = 5 * time.Second
	}
	if s.Log == nil {
		s.Log = func(string, ...any) {}
	}
	var (
		proc               Proc
		exited             chan error
		upSince, downSince time.Time
		nextStart          time.Time
		backoff            = s.Backoff
		startedAt          time.Time
	)
	grow := func() {
		if backoff < 12*s.Backoff {
			backoff *= 2
		}
	}
	kill := func() {
		if proc != nil {
			_ = proc.Kill()
			select {
			case <-exited:
			case <-time.After(5 * time.Second):
			}
			proc, exited = nil, nil
			s.set(func(st *Status) { st.Managed = false })
		}
	}
	t := time.NewTicker(s.Tick)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			kill()
			return
		case <-t.C:
		}
		now := s.Now()
		if s.Running() {
			downSince = time.Time{}
			if upSince.IsZero() {
				upSince = now
			}
		} else {
			upSince = time.Time{}
			if downSince.IsZero() {
				downSince = now
			}
		}
		if proc != nil {
			select {
			case err := <-exited:
				msg := "exited"
				if err != nil {
					msg = err.Error()
				}
				if now.Sub(startedAt) > 5*time.Minute {
					backoff = s.Backoff // it ran for a while: a new failure, not a loop
				}
				s.Log("homenet: the process ended (%s); restarting in %s", msg, backoff)
				s.set(func(st *Status) { st.Managed, st.LastExit, st.Restarts = false, msg, st.Restarts+1 })
				nextStart = now.Add(backoff)
				grow()
				proc, exited = nil, nil
			default:
			}
		}
		switch {
		case !s.Running():
			if proc != nil && now.Sub(downSince) >= s.Grace {
				s.Log("homenet: the client has stopped; stopping HomeNet")
				kill()
			}
		case proc == nil && now.Sub(upSince) >= s.Grace && !now.Before(nextStart):
			if s.Alive(ctx) {
				continue // already serving: adopt it
			}
			p, err := s.Start()
			if err != nil {
				s.Log("homenet: could not start: %v; trying again in %s", err, backoff)
				nextStart = now.Add(backoff)
				grow()
				continue
			}
			proc, startedAt = p, now
			exited = make(chan error, 1)
			go func(p Proc, ch chan error) { ch <- p.Wait() }(p, exited)
			s.set(func(st *Status) { st.Managed, st.Since = true, now })
			s.Log("homenet: started with the client")
		}
	}
}
