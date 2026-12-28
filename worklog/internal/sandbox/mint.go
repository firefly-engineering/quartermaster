package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/command"
)

// mintWait bounds a minter, as playpen does by default.
const mintWait = 30 * time.Second

// maxMinted is the most a minter may write.
const maxMinted = 64 << 10

// mint is the token that argv, the minter configured as key, gives for host, by playpen's minter contract
// (its spec, §7.2): the route as JSON on its standard input, the token and its expiry as JSON on its standard output. It runs
// on this machine, with env. What a minter writes is a secret, so no error quotes any of it.
func mint(ctx context.Context, key string, argv, env []string, host string) (string, error) {
	fail := func(why string) (string, error) {
		return "", fmt.Errorf("%s, %s: %s: run it by hand to see why", key, argv[0], why)
	}
	exe, err := resolve(argv[0], env)
	if err != nil {
		return "", fmt.Errorf("%s: %w", key, err)
	}
	asked, err := json.Marshal(map[string]any{
		"version": 1, "route": map[string]string{"host": host, "path_prefix": "/"}, "scope": nil})
	if err != nil {
		return "", err
	}
	asking, cancel := context.WithTimeout(ctx, mintWait)
	defer cancel()
	out, err := command.Call{Path: exe, Env: env, Args: argv[1:], Stdin: asked, MaxOutput: maxMinted, Group: true, WaitDelay: time.Second}.Run(asking)
	exit := (*command.ExitError)(nil)
	switch {
	case ctx.Err() != nil:
		return "", ctx.Err()
	case asking.Err() != nil:
		return fail(fmt.Sprintf("no token within %s", mintWait))
	case errors.As(err, &exit):
		return fail(fmt.Sprintf("it exited with status %d", exit.Code))
	case err != nil:
		return fail("it did not run, or wrote too much")
	}
	var minted struct {
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	switch err := json.Unmarshal(out, &minted); {
	case err != nil || minted.ExpiresAt.IsZero():
		return fail(`it wrote no {"token", "expires_at"}`)
	case minted.Token == "" || strings.ContainsFunc(minted.Token, func(r rune) bool { return r <= ' ' || r > '~' }):
		return fail("its token is empty, or holds what no token does")
	case !minted.ExpiresAt.After(time.Now()):
		return fail("its token has expired")
	}
	return minted.Token, nil
}
