package sandbox

import (
	"cmp"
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

// token is what a minter gives. Its Token is a secret; its expiry is not.
type token struct {
	Token string
	expiry
}

// mint is the token that argv, the minter configured as key, gives for the route of host and prefix, by playpen's minter contract
// (its spec, §7.2): the route as JSON on its standard input, the token and its expiry as JSON on its standard output. It runs
// on this machine, with env. name is the minter as an error names it, "" for argv's own. What a minter writes is a secret, so no error quotes any of it.
func mint(ctx context.Context, key, name string, argv, env []string, host, prefix string) (token, error) {
	fail := func(why string) (token, error) {
		return token{}, fmt.Errorf("%s, %s: %s: run it by hand to see why", key, cmp.Or(name, argv[0]), why)
	}
	exe, err := resolve(argv[0], env)
	if err != nil {
		return token{}, fmt.Errorf("%s: %w", key, err)
	}
	asked, err := json.Marshal(map[string]any{
		"version": 1, "route": map[string]string{"host": host, "path_prefix": prefix}, "scope": nil})
	if err != nil {
		return token{}, err
	}
	at := time.Now()
	asking, cancel := context.WithTimeout(ctx, mintWait)
	defer cancel()
	out, err := command.Call{Path: exe, Env: env, Args: argv[1:], Stdin: asked, MaxOutput: maxMinted, Group: true, WaitDelay: time.Second}.Run(asking)
	exit := (*command.ExitError)(nil)
	switch {
	case ctx.Err() != nil:
		return token{}, ctx.Err()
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
	case !minted.ExpiresAt.After(at):
		return fail("its token has expired")
	}
	return token{minted.Token, expiry{Minted: at, Expires: minted.ExpiresAt}}, nil
}
