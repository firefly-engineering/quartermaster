package dispatch

import (
	"context"

	"github.com/firefly-engineering/quartermaster/internal/rex"
)

// agentNames are the names of the live agents of c's rex. An agent whose block has no label has none.
func agentNames(ctx context.Context, c rex.Client) ([]string, error) {
	agents, err := c.AgentList(ctx)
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
	c := d.Host.Rex
	if d.patience != 0 {
		c.Patience = d.patience
	}
	return c
}
