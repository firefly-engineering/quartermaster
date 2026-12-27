package run

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/firefly-engineering/quartermaster/worklog/internal/dispatch"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/publish"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
)

// A run whose first publish would conflict with trunk goes back to its worker, before a review and
// before a PR (spec §9.2): the publisher finds the conflict, and never resolves one. How often is
// publish.Next's rule.

// probeMark starts the description of a copy made to look for conflicts.
const probeMark = "quartermaster conflict probe "

// conflicts is what of p's run, the line fork..top, would conflict on trunk's head: none for a line
// that sits on it. It is asked of jj, whose rebase the publish does (rebase), on copies of the commits,
// so that the run's own, which a review names, stay as they are. The copies are abandoned, those a
// killed look left too, and none is signed.
func (d Deps) conflicts(p *project, fork, top string) (found []publish.Conflict, err error) {
	if fork == p.base {
		return nil, nil
	}
	mark := probeMark + p.run + " "
	copies := `mutable() & description(glob:"` + mark + `*")`
	jj := func(args ...string) (string, error) {
		return p.jj(append([]string{"--config", "signing.behavior=drop"}, args...)...)
	}
	abandon := func() error {
		_, err := jj("abandon", "-r", copies)
		return err
	}
	if err := abandon(); err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, abandon()) }()
	// Each copy's description names the commit it is of: nothing of the worker's text is in it.
	if _, err := jj("--config", `templates.duplicate_description='"`+mark+`" ++ commit_id ++ "\n"'`,
		"duplicate", "-r", fork+".."+top, "-o", p.base); err != nil {
		return nil, fmt.Errorf("looking for conflicts with %s: %w", p.trunk, err)
	}
	// NUL ends each token, which no path holds: "c" and a copy's description, then "f" and a path for
	// each file of it that conflicts.
	out, err := jj("log", "--no-graph", "--reversed", "-r", copies, "-T",
		`"c" ++ description.first_line() ++ "\0" ++ conflicted_files.map(|f| "f" ++ f.path() ++ "\0").join("")`)
	if err != nil {
		return nil, fmt.Errorf("looking for conflicts with %s: %w", p.trunk, err)
	}
	seen := map[string]bool{}
	commit := ""
	for _, token := range strings.Split(out, "\x00") {
		if name, ok := strings.CutPrefix(token, "c"); ok {
			commit = strings.TrimPrefix(name, mark)
			continue
		}
		file, ok := strings.CutPrefix(token, "f")
		if !ok || seen[file] {
			continue
		}
		seen[file] = true
		if n := len(found); n == 0 || found[n-1].Commit != commit {
			found = append(found, publish.Conflict{Commit: commit})
		}
		c := &found[len(found)-1]
		c.Files = append(c.Files, file)
	}
	if commit == "" {
		return nil, fmt.Errorf("looking for conflicts with %s: jj made no copy of the run's commits", p.trunk)
	}
	return found, nil
}

// sendBack sends o's run, of record id, back to its worker, with what conflicts on p's trunk. What o
// proved so far goes on the record in the claim's own write, by the check and the apply every write of a
// run makes, so o has nothing left to write: the two apart would leave a run refused in between.
func (d Deps) sendBack(ctx context.Context, o *outcome, p *project, id string, conflicts []publish.Conflict) error {
	if d.SendBack == nil {
		return errors.New("no agent can be dispatched to rebase it here")
	}
	files := 0
	for _, c := range conflicts {
		files += len(c.Files)
	}
	why := fmt.Sprintf("sent back to be rebased: it conflicts with %s in %d file(s)", p.trunk, files)
	sent, err := d.SendBack(ctx, d.Date, dispatch.ConflictRun{
		ID: id, Summary: why, Trunk: p.trunk, Head: p.base, Conflicts: conflicts,
		Refresh: func(r *record.Record) error {
			if gone := changed(o.was, r); gone != "" {
				return &notWrittenError{gone + " since it was read"}
			}
			return o.apply(r, d.Date)
		},
	})
	if err != nil {
		var kept *dispatch.Kept
		if !errors.As(err, &kept) || !kept.Running() {
			// It may be the developer's to settle, and no PR is opened meanwhile, however often it fails: a
			// warning tells them, with the way out, as bosun prints those, and not why a refresh skipped a
			// record. It is the one warning of this failure (publish).
			o.warnings = append(o.warnings, fmt.Sprintf("%s: it conflicts with %s and is not sent back yet: %s; it is tried again at each refresh, "+
				"and `worklog publish --force %s` opens its PR conflicted instead, past any review", id, p.trunk, firstLine(err.Error()), id))
		}
		return err
	}
	o.sent, o.to, o.summary = &sent, note.InProgress, why
	o.warnings = append(o.warnings, sent.Warnings...)
	return nil
}
