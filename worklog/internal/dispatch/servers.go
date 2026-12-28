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

// On is the server of the other machine called name, "" for this one's. A machine that is not configured
// never answers.
func (s *Servers) On(name string) *Server {
	s.mu.Lock()
	defer s.mu.Unlock()
	if at := s.asked[name]; at != nil {
		return at
	}
	at := &Server{Machine: name, Rex: s.here}
	if name != "" {
		c, ok := s.away[name]
		if !ok {
			at.silent = fmt.Errorf("the configuration has no [machine.%s]", name)
		}
		if run := c.Run; run != nil {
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

// Silent is the other machines asked so far that do not answer, in the order of their names.
func (s *Servers) Silent() []*Server {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []*Server
	for _, name := range slices.Sorted(maps.Keys(s.asked)) {
		if at := s.asked[name]; at.Why() != nil {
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

	listing sync.Mutex // held while the agents are listed, so they are once
	listed  bool
	agents  []rex.Agent
	err     error

	mu     sync.Mutex
	silent error
}

// Agents lists its agents, once.
func (s *Server) Agents(ctx context.Context) ([]rex.Agent, error) {
	s.listing.Lock()
	defer s.listing.Unlock()
	if !s.listed {
		s.agents, s.err = s.Rex.AgentList(ctx)
		s.listed = true
	}
	return s.agents, s.err
}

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

// call is run, bounded by wait, on a server that has answered so far.
func (s *Server) call(ctx context.Context, wait time.Duration, run rex.Runner, args []string) (out []byte, err error) {
	if err := s.Why(); err != nil {
		return nil, fmt.Errorf("machine %s does not answer: %w", s.Machine, err)
	}
	err = machine.Within(ctx, s.Machine, wait, func(ctx context.Context) (err error) {
		out, err = run(ctx, args...)
		return err
	})
	if errors.Is(err, machine.ErrNotReachable) || err != nil && ctx.Err() == nil && !rex.Answered(err) {
		s.hush(err)
	}
	return out, err
}
