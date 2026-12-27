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

// closeWait bounds closing the window of a RunWait that was given up on.
const closeWait = 10 * time.Second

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

// RunWait is `rex run --wait`: argv in a window of its own in session workspace, unfocused, until it
// ends, with the environment of the login shell there. An argv that exits non-zero is an *ExitError,
// and so is a rex that failed: the two cannot be told apart by it. When ctx ends first, the window
// is closed, which hangs up on argv.
func (c Client) RunWait(ctx context.Context, workspace string, argv []string) error {
	out, err := c.run(ctx, append([]string{"run", "--wait", "--json", "--focus=false", "-s", workspace, "--"}, argv...)...)
	if ctx.Err() == nil {
		return err
	}
	// rex writes the window it made, then waits: a rex killed while it waits has written it.
	if exit := (*ExitError)(nil); errors.As(err, &exit) {
		out = exit.Stdout
	}
	var made struct {
		Window string `json:"window_id"`
	}
	if json.NewDecoder(bytes.NewReader(out)).Decode(&made) != nil || made.Window == "" {
		return fmt.Errorf("%w: rex named no window to close, so what it ran may still run", ctx.Err())
	}
	closing, cancel := context.WithTimeout(context.WithoutCancel(ctx), closeWait)
	defer cancel()
	if err := c.TabClose(closing, join(workspace, made.Window)); err != nil && Code(err) != TabNotFound {
		return errors.Join(ctx.Err(), fmt.Errorf("closing the window it ran in: %w", err))
	}
	return ctx.Err()
}
