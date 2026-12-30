package sandbox

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment"
	"github.com/firefly-engineering/quartermaster/worklog/internal/filelock"
	"github.com/firefly-engineering/quartermaster/worklog/internal/machine"
)

// The tokens of a playpen's run on another machine (ADR 0033). That machine has no login and no minter: each
// credential route's token is minted here, and written there in a file of the run's own directory, which no
// policy grants. The policy's minter there prints the file, so playpen, which asks it again before a token
// expires, picks up what was written since. This machine keeps when each expires, and never a token.
//
// playpen lets a credential go for the rest of the run once its minter fails or prints something malformed. So
// a file is replaced whole, and its minter prints an expired token too: playpen then asks again each second.

// tokensDir holds the token files, in a run's own directory.
const tokensDir = "tokens"

// printToken is the script of the sh that is a route's minter there, given its file. It is the shell's own
// builtins alone, so no token is an argument. It reads its input to the end first: playpen takes a minter that
// is gone before it was given its request for one that failed.
const printToken = `while IFS= read -r asked; do :; done; IFS= read -r minted <"$1" && printf '%s\n' "$minted"`

// credential is a route of a run's policy, and the minter of its account behind it.
type credential struct {
	route route
	key   string // the minter's, in the account's table
	argv  []string
	name  string // argv's program as an error names it, "" for its own
}

// file is the name of c's token file, and of its minter in a policy that has one. Each route has its own: a
// minter is told the route it mints for.
func (c credential) file() string {
	return c.route.Minter + "-" + strings.ReplaceAll(c.route.Host, ".", "-")
}

// credentials are those of r: the model's API, or agy's five routes (agyRoutes), and GitHub's for a worker.
func (r Run) credentials() []credential {
	var out []credential
	if r.agy() {
		for _, to := range agyRoutes {
			out = append(out, credential{route: to, key: "model_minter", argv: r.Account.ModelMinter})
		}
	} else {
		out = append(out, credential{route: route{Host: environment.ModelHost, PathPrefix: environment.CredentialPath, Minter: modelMinter,
			Delivery: delivery{Env: environment.ModelToken}}, key: "model_minter", argv: r.Account.ModelMinter})
	}
	if r.Review == "" {
		out = append(out, credential{route: route{Host: environment.GitHubHost, PathPrefix: environment.CredentialPath, Minter: githubMinter,
			Delivery: delivery{Env: environment.GitHubToken}}, key: githubMinterKey, argv: r.Account.GitHubMinter, name: r.GitHubMinter})
	}
	return out
}

// authenticated is the minters and the routes of r's policy: the account's own minters, or, with r.Tokens, one
// for each route that prints its file there.
func (r Run) authenticated() (map[string]minter, []route) {
	minters, routes := map[string]minter{}, []route(nil)
	for _, c := range r.credentials() {
		to, argv := c.route, c.argv
		if r.Tokens != "" {
			to.Minter, argv = c.file(), []string{"/bin/sh", "-c", printToken, "sh", path.Join(r.Tokens, c.file())}
		}
		minters[to.Minter] = minter{Command: argv}
		routes = append(routes, to)
	}
	return minters, routes
}

// expiry is when a token was minted, and when it expires.
type expiry struct {
	Minted  time.Time `json:"minted"`
	Expires time.Time `json:"expires"`
}

// leastLeft is the least time a token may have left between two renewals. A minter may give a token it keeps,
// near its end already, whose half life is then less than the time between two ticks: playpen-minter-agy takes a new one only once
// ten minutes remain.
const leastLeft = 15 * time.Minute

// due reports whether less than half of the token's life remains at now, or less than leastLeft.
func (e expiry) due(now time.Time) bool {
	return e.Expires.Sub(now) < max(e.Expires.Sub(e.Minted)/2, leastLeft)
}

// expiries is the file of this machine that keeps, by its token's file, each expiry of the run in c.
func (b boundary) expiries(c environment.Checkout) string {
	return filepath.Join(b.p.Local, "expiries", b.on, filepath.FromSlash(c.Repo), c.Name+".json")
}

// kept is what expiries keeps; one that is missing, or does not parse, keeps nothing, and every token is then due.
func (b boundary) kept(c environment.Checkout) map[string]expiry {
	out := map[string]expiry{}
	if data, err := os.ReadFile(b.expiries(c)); err != nil || json.Unmarshal(data, &out) != nil || out == nil {
		return map[string]expiry{}
	}
	return out
}

func (b boundary) keep(c environment.Checkout, kept map[string]expiry) error {
	data, err := json.Marshal(kept)
	if err != nil {
		return err
	}
	file := b.expiries(c)
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		return err
	}
	return machine.ReplaceFile(file, data, 0o600)
}

// forget drops what expiries keeps of the run in c. Its lock's file stays: another may be waiting for it.
func (b boundary) forget(c environment.Checkout) error {
	if err := os.Remove(b.expiries(c)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// lock holds what is written there and in expiries for the run in c, by a launch or a renewal.
func (b boundary) lock(ctx context.Context, c environment.Checkout) (release func(), err error) {
	return filelock.Lock(ctx, b.expiries(c)+".lock")
}

// mint is a token for cr, minted here.
func (b boundary) mint(ctx context.Context, cr credential) (token, error) {
	return mint(ctx, cr.key, cr.name, cr.argv, b.p.Host.Env, cr.route.Host, cr.route.PathPrefix)
}

// putToken writes minted at file on b's machine, in the place of the token there at once. The directory is there: one
// that is gone, as its run was removed meanwhile, is not made again.
func (b boundary) putToken(ctx context.Context, file string, minted token) error {
	data, err := json.Marshal(map[string]string{"token": minted.Token, "expires_at": minted.Expires.UTC().Format(time.RFC3339)})
	if err != nil {
		return err
	}
	// Its own name: a renewal and a launch may write at once.
	beside := file + "." + strings.ToLower(rand.Text())
	err = b.p.Machine.WriteFile(ctx, beside, append(data, '\n'), 0o600)
	if err == nil {
		err = machine.Replace(ctx, b.p.Machine, beside, file)
	}
	if err != nil && !errors.Is(err, machine.ErrNotReachable) && ctx.Err() == nil {
		err = errors.Join(err, machine.Undo(ctx, b.p.Machine, beside)) // else it goes with the run
	}
	return err
}

// handOver mints each token of r, the run in c, and writes them there, in a new directory. undo deletes them, and is to be
// called whatever the error is.
func (b boundary) handOver(ctx context.Context, c environment.Checkout, r Run) (undo func(context.Context) error, err error) {
	a := b.there()
	undo = func(ctx context.Context) error {
		if err := machine.Undo(ctx, b.p.Machine, r.Tokens); err != nil {
			return fmt.Errorf("its tokens may be left on machine %s, in %s: %w", b.on, r.Tokens, err)
		}
		return b.forget(c)
	}
	// All of them first: with one that cannot be minted, nothing is written.
	minted, kept := map[string]token{}, map[string]expiry{}
	for _, cr := range r.credentials() {
		t, err := b.mint(ctx, cr)
		if err != nil {
			return undo, fmt.Errorf("harness %s: %w", r.Harness, err)
		}
		minted[cr.file()], kept[cr.file()] = t, t.expiry
	}
	release, err := b.lock(ctx, c)
	if err != nil {
		return undo, err
	}
	defer release()
	if err := a.within(ctx, machine.StepWait, func(ctx context.Context) error {
		// An earlier launch's, on another harness maybe.
		if err := machine.Remove(ctx, b.p.Machine, r.Tokens); err != nil {
			return err
		}
		if err := machine.MkdirIn(ctx, b.p.Machine, path.Dir(r.Tokens), 0o700, tokensDir); err != nil {
			return err
		}
		for name, t := range minted {
			if err := b.putToken(ctx, path.Join(r.Tokens, name), t); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return undo, a.said(err)
	}
	return undo, b.keep(c, kept)
}

// githubMinterKey is the key of the credential that a GitHub identity has a part in.
const githubMinterKey = "github_minter"

var _ environment.TokenRenewer = boundary{}

// RenewTokens implements environment.TokenRenewer: each token of the run in c that has less than half its life left is
// minted again here and replaced there. One that cannot be leaves the old, which is due still. A machine is
// reached only for a token that was minted.
func (b boundary) RenewTokens(ctx context.Context, c environment.Checkout, harness string) (renewed bool, err error) {
	if b.p.Machine == nil { // playpen runs the account's minters itself
		return false, nil
	}
	a := b.there()
	if _, err := a.place(c); err != nil {
		return false, err
	}
	if b.p.Local == "" {
		return false, errNoState
	}
	if err := b.cfg.CanGoElsewhere(harness, config.KindPlaypen); err != nil {
		return false, err
	}
	r, kept := b.run(environment.Run{Checkout: c, Harness: harness}), b.kept(c)
	if len(kept) == 0 {
		// A launch that was given up on leaves neither them nor the files; else what was kept here is lost.
		there := false
		if err := a.within(ctx, machine.StepWait, func(ctx context.Context) (err error) {
			there, err = machine.Exists(ctx, b.p.Machine, r.Tokens)
			return err
		}); err != nil || !there {
			return false, a.said(err)
		}
	}
	var errs []error
	for _, cr := range r.credentials() {
		if e, ok := kept[cr.file()]; ok && !e.due(time.Now()) {
			continue
		}
		if cr.key == githubMinterKey {
			if err := b.p.Host.For(c.Repo).LoggedIn(ctx); err != nil {
				errs = append(errs, err) // it says why, as the minter's failure would not; the model's token is no part of it
				continue
			}
		}
		t, err := b.mint(ctx, cr)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		put, err := b.replaceToken(ctx, c, path.Join(r.Tokens, cr.file()), kept[cr.file()], t)
		renewed = renewed || put
		if err != nil {
			errs = append(errs, a.said(err))
			if errors.Is(err, machine.ErrNotReachable) {
				break // nor would it be for the next
			}
		}
	}
	return renewed, errors.Join(errs...)
}

// replaceToken puts t at file, for the run in c, in the place of one that ends as was says, and keeps when it expires. It does neither
// once that is another: a launch wrote its own meanwhile, for another account maybe, or the run was removed.
func (b boundary) replaceToken(ctx context.Context, c environment.Checkout, file string, was expiry, t token) (bool, error) {
	release, err := b.lock(ctx, c)
	if err != nil {
		return false, err
	}
	defer release()
	kept := b.kept(c)
	if now := kept[path.Base(file)]; !now.Expires.Equal(was.Expires) || !now.Minted.Equal(was.Minted) {
		return false, nil
	}
	if err := b.there().within(ctx, machine.StepWait, func(ctx context.Context) error { return b.putToken(ctx, file, t) }); err != nil {
		return false, err
	}
	kept[path.Base(file)] = t.expiry
	return true, b.keep(c, kept)
}
