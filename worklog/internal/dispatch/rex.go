package dispatch

import (
	"context"

	"github.com/firefly-engineering/quartermaster/internal/rex"
)

// agentNames are the names of rex's live agents. An agent whose block has no label has none.
func (d Dispatcher) agentNames(ctx context.Context) ([]string, error) {
	agents, err := d.client().AgentList(ctx)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, a := range agents {
		if a.Name != "" {
			names = append(names, a.Name)
		}
	}
	return names, nil
}

// client is the client dispatch calls rex through. Its errors are rex.ExitError's, as send's
// and refresh's are.
func (d Dispatcher) client() rex.Client {
	c := rex.New(d.Rex, d.Env)
	c.Patience = d.patience
	return c
}
