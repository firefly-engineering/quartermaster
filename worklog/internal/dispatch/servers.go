package dispatch

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/rex"
	"github.com/firefly-engineering/quartermaster/worklog/internal/machine"
)

// Servers are the rex servers of the machines, for a caller that asks about the panes of many records: a
// pane's id says something on its own machine's server alone.
type Servers struct {
	here rex.Client
	away map[string]rex.Client
	wait time.Duration // what bounds a call to another machine; answerWait

	mu    sync.Mutex
	asked map[string]*Server
}

// NewServers is the servers of here, this machine, and of away, the others by their configured names.
func NewServers(here rex.Client, away map[string]rex.Client) *Servers {
	return &Servers{here: here, away: away, wait: answerWait, asked: map[string]*Server{}}
}

// Rexes is the rex clients of machines, by their names.
func Rexes(machines map[string]machine.Machine) map[string]rex.Client {
	out := make(map[string]rex.Client, len(machines))
	for name, m := range machines {
		out[name] = m.Rex()
	}
	return out
}

// On is the server of the other machine called name, "" for this one's. One that is not configured
// (Server.Unconfigured) answers nothing.
func (s *Servers) On(name string) *Server {
	s.mu.Lock()
	defer s.mu.Unlock()
	if at := s.asked[name]; at != nil {
		return at
	}
	at := &Server{Machine: name, Rex: s.here, wait: s.wait}
	if name != "" {
		c, ok := s.away[name]
		if !ok {
			at.Unconfigured, at.silent = true, fmt.Errorf("the configuration has no [machine.%s]", name)
		}
		if run := c.Run; run != nil || !ok {
			c.Run = func(ctx context.Context, args ...string) ([]byte, error) { return at.call(ctx, s.wait, run, args) }
		}
		at.Rex = c
	}
	s.asked[name] = at
	return at
}

// Ask asks every other machine that is configured whether it answers, all at once.
func (s *Servers) Ask(ctx context.Context) {
	var wg sync.WaitGroup
	for name := range s.away {
		wg.Go(func() { _, _ = s.On(name).Agents(ctx) })
	}
	wg.Wait()
}

// Silent is the other configured machines asked so far that do not answer, in the order of their names.
func (s *Servers) Silent() []*Server {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []*Server
	for _, name := range slices.Sorted(maps.Keys(s.asked)) {
		if at := s.asked[name]; at.Silent() {
			out = append(out, at)
		}
	}
	return out
}

// Server is one machine's rex server.
type Server struct {
	Machine string // its configured name; "" is this machine's
	// Rex calls it. On another machine each call is bounded, and once one has gone unanswered every later
	// one fails at once: a machine that is down is waited for once.
	Rex rex.Client
	// Unconfigured says the configuration has no such machine, which only the developer ends: it is not one
	// that is silent for a while.
	Unconfigured bool

	wait time.Duration // what bounds listing the agents of another machine

	listing sync.Mutex // held while the agents are listed, so they are once
	listed  bool
	agents  []rex.Agent
	err     error

	mu     sync.Mutex
	silent error
	heard  bool // a call has succeeded, so an error with a code is the server's own
}

// Agents lists its agents, once. The calls that takes on another machine are bounded together too: one that
// does not get through them in time is silent.
func (s *Server) Agents(ctx context.Context) ([]rex.Agent, error) {
	s.listing.Lock()
	defer s.listing.Unlock()
	if !s.listed {
		s.listed = true
		if s.Machine == "" {
			s.agents, s.err = s.Rex.AgentList(ctx)
			return s.agents, s.err
		}
		s.err = machine.Within(ctx, s.Machine, s.wait, func(ctx context.Context) (err error) {
			s.agents, err = s.Rex.AgentList(ctx)
			return err
		})
		if errors.Is(s.err, machine.ErrNotReachable) {
			s.hush(s.err)
		}
	}
	return s.agents, s.err
}

// Silent reports whether the server, a configured machine's, was found not to answer.
func (s *Server) Silent() bool { return s.Why() != nil && !s.Unconfigured }

// Why is why the server, another machine's, was found not to answer, nil when it was not. This machine's
// never is: its failure is the caller's to say.
func (s *Server) Why() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.silent
}

func (s *Server) hush(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.silent == nil {
		s.silent = err
	}
}

// hears notes that a call succeeded, when ok, and reports whether one has.
func (s *Server) hears(ok bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.heard = s.heard || ok
	return s.heard
}

// call is run, bounded by wait, on a server that has answered so far. What rex says of a host it cannot
// reach may have a code too, so an error with one is the server's answer only once a call has succeeded:
// before that, its sessions are listed to find out.
func (s *Server) call(ctx context.Context, wait time.Duration, run rex.Runner, args []string) (out []byte, err error) {
	if err := s.Why(); err != nil {
		return nil, fmt.Errorf("machine %s does not answer: %w", s.Machine, err)
	}
	bounded := func(ctx context.Context, args ...string) (out []byte, err error) {
		err = machine.Within(ctx, s.Machine, wait, func(ctx context.Context) (err error) {
			out, err = run(ctx, args...)
			return err
		})
		return out, err
	}
	if out, err = bounded(ctx, args...); err == nil {
		s.hears(true)
		return out, nil
	}
	if rex.Answered(err) && !errors.Is(err, machine.ErrNotReachable) {
		if s.hears(false) {
			return nil, err
		}
		_, asked := rex.Client{Run: bounded}.WorkspaceList(ctx)
		if s.hears(asked == nil) {
			return nil, err
		}
		err = asked
	}
	if rex.Answered(err) {
		err = errors.New(err.Error()) // without its code, which would be read as a pane's
	}
	if ctx.Err() == nil {
		s.hush(err)
	}
	return nil, err
}
