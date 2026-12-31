package rex

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// serverFlag names the rex server a call goes to.
const serverFlag = "-S"

// closeWait bounds closing the pane of a RunWait that was given up on.
const closeWait = 10 * time.Second

// paneShare is how much of the pane it is beside RunWait's pane takes, in percent: little, as a pane that
// many commands run beside at once is split again for each. Eight leave it 43% of its size; rex's own
// half would leave 0.4%.
const paneShare = "10"

// ErrNoPane is a RunWait whose rex failed without naming a pane it made, for one because the pane to run
// beside is gone or its window is full. rex names it before it waits, so argv did not run, unless rex was
// cut off from its server in between.
var ErrNoPane = errors.New("rex made no pane")

// On is c with every call made on server, a host's label or a server's address, as `rex -S <server>`.
func (c Client) On(server string) Client {
	run := c.Run
	if run != nil {
		c.Run = func(ctx context.Context, args ...string) ([]byte, error) {
			return run(ctx, append([]string{serverFlag, server}, args...)...)
		}
	}
	return c
}

// Copy is `rex cp`, of one file, or of a directory with everything in it when recursive. The path
// on the server starts with a colon, and is relative to the home directory there unless it is
// absolute. Nothing is at dst until all of src has arrived.
func (c Client) Copy(ctx context.Context, recursive bool, src, dst string) error {
	args := []string{"cp"}
	if recursive {
		args = append(args, "-r")
	}
	_, err := c.run(ctx, append(args, src, dst)...)
	return err
}

// RunWait is `rex run --wait --split`: argv in a pane of its own beside pane, in the same tab and
// unfocused, until it ends, with the environment of the login shell there. An argv that exits non-zero
// is an *ExitError, and so is a rex that failed: the two are told apart only when rex made no pane, which is
// ErrNoPane too. When ctx ends first, argv's own pane is closed, which hangs up on it.
func (c Client) RunWait(ctx context.Context, pane string, argv []string) error {
	session, beside, err := split(pane)
	if err != nil {
		return err
	}
	out, err := c.run(ctx, append([]string{"run", "--wait", "--json", "--focus=false", "--split=below", "--ratio", paneShare, "-s", session, "-b", beside, "--"}, argv...)...)
	exit := (*ExitError)(nil)
	failed := errors.As(err, &exit)
	if ctx.Err() == nil {
		// Not by the status: rex's reference gives none for a missing pane, and argv may exit with any.
		if failed && len(exit.Stdout) == 0 {
			return fmt.Errorf("%w: %w", ErrNoPane, err)
		}
		return err
	}
	// rex writes the pane it made, then waits: a rex killed while it waits has written it.
	if failed {
		out = exit.Stdout
	}
	var made struct {
		Blocks []string `json:"block_ids"`
	}
	if json.NewDecoder(bytes.NewReader(out)).Decode(&made) != nil || len(made.Blocks) == 0 {
		return fmt.Errorf("%w: rex named no pane to close, so what it ran may still run", ctx.Err())
	}
	closing, cancel := context.WithTimeout(context.WithoutCancel(ctx), closeWait)
	defer cancel()
	if err := c.PaneClose(closing, join(session, made.Blocks[0])); err != nil && Code(err) != PaneNotFound {
		return errors.Join(ctx.Err(), fmt.Errorf("closing the pane it ran in: %w", err))
	}
	return ctx.Err()
}
