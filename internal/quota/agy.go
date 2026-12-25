package quota

import (
	"encoding/json"
	"fmt"
	"time"
)

type parseError struct {
	detail error
	safe   string
}

func (e *parseError) Error() string     { return e.detail.Error() }
func (e *parseError) Unwrap() error     { return e.detail }
func (e *parseError) safeError() string { return e.safe }

// ParseAgy is the windows of `agy usage --json`'s output (`command.data.groups[].buckets[]`). With
// pool set only the group of that name counts, and a pool the output lacks is an error; with it
// empty every group's buckets count. A bucket of a window this package does not know is skipped.
func ParseAgy(out []byte, pool string) ([]Window, error) {
	var v struct {
		Command struct {
			Data struct {
				Groups []struct {
					Name    string `json:"name"`
					Buckets []struct {
						Window    string   `json:"window"`
						Remaining *float64 `json:"remaining_fraction"`
						Reset     string   `json:"reset_time"`
					} `json:"buckets"`
				} `json:"groups"`
			} `json:"data"`
		} `json:"command"`
	}
	if err := json.Unmarshal(out, &v); err != nil {
		return nil, &parseError{detail: fmt.Errorf("agy usage: %w", err), safe: "agy usage: output could not be parsed"}
	}
	var ws []Window
	found := false
	for _, g := range v.Command.Data.Groups {
		if pool != "" && g.Name != pool {
			continue
		}
		found = true
		for _, b := range g.Buckets {
			length, ok := Length(b.Window)
			if !ok || b.Remaining == nil {
				continue
			}
			w := Window{Name: b.Window, Used: 1 - *b.Remaining, Len: length}
			if b.Reset != "" {
				t, err := time.Parse(time.RFC3339, b.Reset)
				if err != nil {
					return nil, &parseError{detail: fmt.Errorf("agy usage: %s reset_time: %w", g.Name, err), safe: "agy usage: output could not be parsed"}
				}
				w.Reset = t
			}
			ws = append(ws, w)
		}
	}
	if !found {
		return nil, fmt.Errorf("agy usage: no pool %q", pool)
	}
	return ws, nil
}
