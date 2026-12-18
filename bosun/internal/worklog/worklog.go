// Package worklog is bosun's client of the worklog's CLI: `worklog note [--config <file>]
// <verb> [<json>]`, JSON in and out (spec §6). bosun never reads a note file itself.
package worklog

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
)

// Runner runs the worklog executable with args and returns its standard output.
type Runner = func(ctx context.Context, args ...string) ([]byte, error)

// Client calls the worklog through run.
type Client struct {
	run    Runner
	config string // the worklog's --config file, "" for its own default
}

// New is a Client that runs the worklog through run, with its --config file when config is set.
func New(run Runner, config string) *Client { return &Client{run: run, config: config} }

// view is the part of day_read's output bosun uses.
type view struct {
	Note struct {
		Projects []section `json:"projects"`
	} `json:"note"`
}

type section struct {
	Repo  string `json:"repo"`
	Parts []struct {
		N int `json:"n"`
	} `json:"parts"`
	Remains *struct {
		Buckets []struct {
			Items []struct {
				Dispatch *struct {
					Ws string `json:"ws"`
				} `json:"dispatch"`
			} `json:"items"`
		} `json:"buckets"`
	} `json:"remains"`
}

// Project is what bosun reads of a project's section in today's note.
type Project struct {
	// Branches are the names of the checkouts the section's `fresh` dispatch markers record
	// (`ws=` paths' last element): `issue-<N>`, a Linear identifier or a batch's item id.
	// Each is the branch of a dispatch (spec §9.2).
	Branches map[string]bool
	// NextPart is the number a new Part takes: one after the highest.
	NextPart int
}

// Project reads repo's section of today's note. A note with no section for repo is an error.
func (c *Client) Project(ctx context.Context, repo string) (Project, error) {
	out, err := c.call(ctx, "read", map[string]any{})
	if err != nil {
		return Project{}, err
	}
	var v view
	if err := json.Unmarshal(out, &v); err != nil {
		return Project{}, fmt.Errorf("worklog note read: %w", err)
	}
	i := slices.IndexFunc(v.Note.Projects, func(p section) bool { return p.Repo == repo })
	if i < 0 {
		return Project{}, fmt.Errorf("today's note has no section for %s", repo)
	}
	sec := v.Note.Projects[i]
	p := Project{Branches: map[string]bool{}, NextPart: 1}
	for _, pt := range sec.Parts {
		p.NextPart = max(p.NextPart, pt.N+1)
	}
	if sec.Remains != nil {
		for _, b := range sec.Remains.Buckets {
			for _, it := range b.Items {
				if it.Dispatch != nil && it.Dispatch.Ws != "" {
					p.Branches[filepath.Base(it.Dispatch.Ws)] = true
				}
			}
		}
	}
	return p, nil
}

// Part is a Part to write whole (part_write).
type Part struct {
	Repo  string `json:"repo"`
	N     int    `json:"n"`
	Kind  string `json:"kind"`
	Title string `json:"title,omitempty"`
	Icon  string `json:"icon"`
	Body  string `json:"body,omitempty"`
}

// WritePart writes p into today's note.
func (c *Client) WritePart(ctx context.Context, p Part) error {
	_, err := c.call(ctx, "part", p)
	return err
}

func (c *Client) call(ctx context.Context, verb string, input any) ([]byte, error) {
	b, err := json.Marshal(input)
	if err != nil {
		return nil, err
	}
	args := []string{"note"}
	if c.config != "" {
		args = append(args, "--config", c.config)
	}
	out, err := c.run(ctx, append(args, verb, string(b))...)
	if err != nil {
		return nil, fmt.Errorf("worklog note %s: %w", verb, err)
	}
	return out, nil
}
