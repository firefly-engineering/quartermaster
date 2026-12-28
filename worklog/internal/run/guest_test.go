package run

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/command"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/dispatch"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment"
	"github.com/firefly-engineering/quartermaster/worklog/internal/hosttools"
	"github.com/firefly-engineering/quartermaster/worklog/internal/publish"
	"github.com/firefly-engineering/quartermaster/worklog/internal/vm"
	"github.com/firefly-engineering/quartermaster/worklog/internal/vm/vmtest"
)

// inGuest prepares e's run in a guest, and has every run of e's work in its environment, a vm on fake
// programs whose guests run for real what they are told. at is the run's checkout in its guest.
func (e *pubEnv) inGuest() (tart *vmtest.Fake, v vm.VM, at string) {
	e.t.Helper()
	if dispatch.IsJJ(e.project) {
		e.do(e.jj, "", "-R", e.project, "git", "fetch")
	} else {
		e.do(e.git, e.project, "fetch", "origin")
	}
	tart = vmtest.New(e.t)
	tart.Real(e.t, e.env)
	key := filepath.Join(e.t.TempDir(), "key")
	e.write(key+".pub", "ssh-ed25519 AAAA\n")
	cfg := config.Config{Projects: e.rec.Projects, Harness: map[string]config.Harness{"box": {Kind: "claude"}},
		Account:     map[string]config.Account{"claude": {ModelMinter: []string{vmtest.Mint}, GitHubMinter: []string{vmtest.Mint}}},
		Environment: map[string]config.Environment{"box": {Kind: config.KindVM, Base: "path:/guests#agent", SSHKey: key, SSHUser: "devbox", MemoryGB: 8}}}
	v, err := vm.New(cfg, "box", vm.Paths{Tart: vmtest.Tart, SSH: vmtest.SSH, Nix: vmtest.Nix, Git: vmtest.Git, Dir: e.t.TempDir(), Home: e.t.TempDir(),
		Host: hosttools.Tools{Git: hosttools.Program(e.git, e.env), JJ: hosttools.Program(e.jj, e.env), Env: e.env},
		Run:  tart.Run, Start: tart.Start, Bounds: vm.Bounds{Boot: 5 * time.Second, Look: time.Second, Poll: time.Millisecond}})
	if err != nil {
		e.t.Fatal(err)
	}
	if err := v.Build(e.t.Context(), "o/r", func(string) {}); err != nil {
		e.t.Fatal(err)
	}
	launch, err := v.Prepare(e.t.Context(), environment.Run{Checkout: dispatch.CheckoutAt(e.ws), Harness: "box"})
	if err != nil {
		e.t.Fatal(err)
	}
	launch.Started() // else the guest is held for its start, and never rested, until the lock's file is collected
	e.rec.Environment = environment.Set{Default: v}
	return tart, v, filepath.Join(tart.Machine(guestsOf(tart)[0]).Home, "project")
}

func guestsOf(tart *vmtest.Fake) []string {
	return slices.DeleteFunc(tart.Machines(), func(m string) bool { return !strings.HasPrefix(m, "qm-vm-run-") })
}

// A run in a guest publishes the pull request that a playpen run of the same commits does, though none of
// them is in its checkout on the host, and its guest was found stopped. Once it is settled its guest,
// stopped again meanwhile, is deleted, and its checkout.
func TestPublishFromAGuest(t *testing.T) {
	t.Parallel()
	for name, jjProject := range map[string]bool{"jj": true, "git": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			type published struct {
				prs []ghPR
				log string
			}
			run := func(guest bool) published {
				e := newPubEnvOf(t, jjProject)
				var tart *vmtest.Fake
				var v vm.VM
				host := e.ws
				if guest {
					tart, v, e.ws = e.inGuest()
				}
				commit := e.gitCommit
				if jjProject {
					commit = e.commit
				}
				commit("main", "feat", map[string]string{"a.txt": "a\n"})
				commit("feat", "more", map[string]string{"b.txt": "b\n"})
				e.report(publish.Change{Bookmark: "feat", Title: "a", Body: "b"}, publish.Change{Bookmark: "more", Title: "c", Body: "d"})
				e.ws = host
				stop := func() {
					t.Helper()
					if !guest {
						return
					}
					name := guestsOf(tart)[0]
					if _, err := tart.Run(t.Context(), command.Call{Path: vmtest.Tart, Args: []string{"stop", name}}); err != nil {
						t.Fatal(err)
					}
				}
				stop()
				applied, skipped := e.v.run(e.rec)
				if len(applied) != 1 || applied[0].To != "IN_REVIEW" {
					t.Fatalf("guest %v: applied %+v\nskipped %+v", guest, applied, skipped)
				}
				if c := e.originHas("more"); c == "" || !e.signed(c) {
					t.Errorf("guest %v: origin's %q is missing or unsigned", guest, c)
				}
				got := published{prs: e.gh.prs, log: e.do(e.git, "", "--git-dir", e.origin, "log", "--format=%T %an %ae %s", "more")}
				stop()
				e.close(jjProject)
				if guest {
					if left := v.Remove(dispatch.CheckoutAt(host)); len(left) != 0 || len(guestsOf(tart)) != 0 {
						t.Errorf("left %q, guests %q", left, guestsOf(tart))
					}
				}
				if _, err := os.Stat(host); !errors.Is(err, fs.ErrNotExist) {
					t.Errorf("guest %v: the checkout is left: %v", guest, err)
				}
				return got
			}
			playpen, guest := run(false), run(true)
			if !slices.Equal(guest.prs, playpen.prs) || guest.log != playpen.log || len(guest.prs) != 2 {
				t.Errorf("a guest published %+v\nplaypen %+v", guest, playpen)
			}
		})
	}
}

// Every branch of a guest comes out in one bundle git can read, those older than the run's fork point too,
// whether or not the run has any other.
func TestFetchOldBranchesFromAGuest(t *testing.T) {
	t.Parallel()
	e := newPubEnvOf(t, false)
	_, v, at := e.inGuest()
	git := func(args ...string) string {
		return strings.TrimSpace(e.do(e.git, "", append([]string{"-C", at, "-c", "user.name=w", "-c", "user.email=w@example.com"}, args...)...))
	}
	// The fork point of the run is moved up, to have history before it.
	old := git("rev-parse", "HEAD")
	git("commit", "-q", "--allow-empty", "-m", "one")
	git("commit", "-q", "--allow-empty", "-m", "fork")
	fork := git("rev-parse", "HEAD")
	git("update-ref", "refs/quartermaster/fork", fork)
	git("checkout", "-q", "--detach")
	for _, b := range strings.Fields(git("for-each-ref", "--format=%(refname)", "refs/heads/")) {
		git("update-ref", "-d", b)
	}
	fetched := func() string {
		t.Helper()
		into := t.TempDir()
		e.do(e.git, "", "init", "-q", "--bare", into)
		if err := v.Collect(dispatch.CheckoutAt(e.ws)).Fetch(t.Context(), into, "+refs/heads/*:refs/heads/*"); err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(e.do(e.git, "", "--git-dir", into, "for-each-ref", "--format=%(refname:short) %(objectname)"))
	}
	git("branch", "old", old)
	if got := fetched(); got != "old "+old {
		t.Errorf("only an old branch: fetched %q", got)
	}
	git("branch", "new", fork)
	if got := fetched(); got != "new "+fork+"\nold "+old {
		t.Errorf("an old branch and another: fetched %q", got)
	}
}

// Work in a guest that is stopped is not read by a probe, which starts nothing, and is by a refresh. A
// guest that does not answer holds neither for as long as an agent's start waits.
func TestReportInAStoppedGuest(t *testing.T) {
	t.Parallel()
	e := newPubEnv(t)
	tart, v, at := e.inGuest()
	host := e.ws
	e.ws = at
	e.commit("main", "feat", map[string]string{"a.txt": "a\n"})
	e.report(publish.Change{Bookmark: "feat", Title: "a", Body: "b"})
	e.ws = host
	guest := guestsOf(tart)[0]
	stop := func() {
		t.Helper()
		if _, err := tart.Run(t.Context(), command.Call{Path: vmtest.Tart, Args: []string{"stop", guest}}); err != nil {
			t.Fatal(err)
		}
	}
	stop()
	work := v.Collect(dispatch.CheckoutAt(host))
	if awake, err := work.Awake(t.Context()); awake || err != nil {
		t.Errorf("awake %v, %v", awake, err)
	}
	if got := e.v.reports(e.rec, "r-7"); len(got) != 0 || tart.Machine(guest).State != "stopped" {
		t.Errorf("a probe found %v, and the guest is %s", got, tart.Machine(guest).State)
	}
	if _, err := work.File(t.Context(), environment.Report, publish.MaxReportSize); err != nil {
		t.Errorf("a refresh: %v", err)
	}
	if got := e.v.reports(e.rec, "r-7"); got["r-7"] == "" {
		t.Error("a probe finds no report in a guest that runs")
	}
	stop()
	tart.Edit(func(s *vmtest.State) { s.Silent = true })
	start := time.Now()
	if _, err := work.File(t.Context(), environment.Report, publish.MaxReportSize); err == nil || !strings.Contains(err.Error(), "within 1s") || time.Since(start) > 4*time.Second {
		t.Errorf("a guest that does not answer, after %s: %v", time.Since(start), err)
	}
}

// The checkout on the host of a run whose guest somebody deleted is removed all the same.
func TestRemoveCheckoutOfAGoneGuest(t *testing.T) {
	t.Parallel()
	for name, jjProject := range map[string]bool{"jj": true, "git": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newPubEnvOf(t, jjProject)
			_, v, _ := e.inGuest()
			if left := v.Remove(dispatch.CheckoutAt(e.ws)); len(left) != 0 {
				t.Fatal(left)
			}
			e.close(jjProject)
			if _, err := os.Stat(e.ws); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("it is left: %v", err)
			}
		})
	}
}

// What a guest hands over is nobody's but its worker's: a report that is no plain small file is refused by
// what it is, commits that are no bundle are not taken in, and nothing it says is repeated.
func TestAHostileGuest(t *testing.T) {
	t.Parallel()
	e := newPubEnv(t)
	tart, v, at := e.inGuest()
	c := dispatch.CheckoutAt(e.ws)
	file := filepath.Join(at, publish.ReportFile)
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(publish.Report{State: publish.ReportInReview})
	if err != nil {
		t.Fatal(err)
	}
	secret := filepath.Join(t.TempDir(), "secret")
	e.write(secret, string(b))
	for name, tc := range map[string]struct {
		make func() error
		want error
	}{
		"none":        {func() error { return nil }, fs.ErrNotExist},
		"a symlink":   {func() error { return os.Symlink(secret, file) }, environment.Symlink},
		"a directory": {func() error { return os.Mkdir(file, 0o755) }, environment.NotRegular},
		"a FIFO":      {func() error { return syscall.Mkfifo(file, 0o644) }, environment.NotRegular},
		"too large":   {func() error { return os.WriteFile(file, make([]byte, len(b)+1), 0o644) }, environment.TooLarge},
		"a report":    {func() error { return os.WriteFile(file, b, 0o644) }, nil},
	} {
		if err := errors.Join(os.RemoveAll(file), tc.make()); err != nil {
			t.Fatal(err)
		}
		if got, err := v.Collect(c).File(t.Context(), environment.Report, len(b)); !errors.Is(err, tc.want) || (err == nil) != (string(got) == string(b)) {
			t.Errorf("%s: %q, %v, want %v", name, got, err, tc.want)
		}
	}
	if _, err := v.Collect(c).File(t.Context(), environment.Recommendations, 1); !errors.Is(err, environment.ErrNoReviewer) {
		t.Errorf("recommendations from a guest: %v", err)
	}

	into := t.TempDir()
	e.do(e.git, "", "init", "-q", "--bare", into)
	fetch := func() error { return v.Collect(c).Fetch(t.Context(), into, "+refs/heads/*:refs/heads/*") }
	tart.Edit(func(s *vmtest.State) { s.Says = map[string]string{"git bundle create": "no bundle"} })
	if err := fetch(); err == nil {
		t.Error("what is no bundle was fetched")
	}
	tart.Edit(func(s *vmtest.State) { s.Says, s.Exits = nil, map[string]int{"git bundle create": 128} })
	if err := fetch(); err == nil || strings.ContainsAny(err.Error(), "\x1b") || strings.Contains(err.Error(), "words") {
		t.Errorf("a guest's words are repeated: %v", err)
	}
	if got := e.do(e.git, "", "--git-dir", into, "for-each-ref"); got != "" {
		t.Errorf("fetched %q", got)
	}
	// One that says nothing at all does not hold the publisher.
	tart.Edit(func(s *vmtest.State) { s.Exits = map[string]int{"cat": 255} })
	if _, err := v.Collect(c).File(t.Context(), environment.Report, len(b)); err == nil || errors.As(err, new(*command.ExitError)) {
		t.Errorf("err %v", err)
	}
}

// A run that waits in a guest put to rest goes on in the same checkout once it is unblocked, and its next
// report is read. One settled as it rests has its commits collected and its guest deleted.
func TestRestedRunGoesOnOrIsSettled(t *testing.T) {
	t.Parallel()
	for _, unblock := range []bool{true, false} {
		t.Run(map[bool]string{true: "unblocked", false: "settled"}[unblock], func(t *testing.T) {
			t.Parallel()
			e := newPubEnv(t)
			tart, v, at := e.inGuest()
			host, guest := e.ws, guestsOf(tart)[0]
			e.ws = at
			e.commit("main", "feat", map[string]string{"a.txt": "a\n"})
			feat := strings.TrimSpace(e.do(e.git, "", "-C", at, "rev-parse", "feat"))
			e.reportOf(publish.Report{State: publish.ReportWaiting, Summary: "question: which db?"})
			tokens := filepath.Join(filepath.Dir(at), "run", "tokens")
			if err := os.Remove(tokens); err != nil { // its agent took them, and is gone
				t.Fatal(err)
			}
			settle := func() Result {
				t.Helper()
				res, err := e.rec.Settle(t.Context(), e.v.get("r-7"), nil, Ask{})
				if err != nil {
					t.Fatal(err)
				}
				return res
			}
			if res := settle(); res.Applied == nil || res.Applied.To != "WAITING" || res.Read == environment.AllRead {
				t.Fatalf("settled %+v", res)
			}
			// The record names no environment, as only a run in a named one is rested by Deps.
			if res := settle(); res.Read != environment.AllRead {
				t.Fatalf("its report was not read: %+v", res)
			}
			// An agent that outlived its tab may write after the read, and end before the rest.
			pid := filepath.Join(filepath.Dir(tokens), "pid")
			e.write(pid, strconv.Itoa(os.Getpid())+"\n")
			res := settle()
			if err := os.Remove(pid); err != nil {
				t.Fatal(err)
			}
			// Another's look, once it ended, says nothing of what this read found.
			if _, err := e.rec.Settle(t.Context(), e.v.get("r-7"), nil, Ask{Probe: true}); err != nil {
				t.Fatal(err)
			}
			named := e.v.get("r-7").Clone()
			named.Environment = "box"
			if why := e.rec.Rest(t.Context(), named, res.Read); res.Read == environment.AllRead || why != "" || tart.Machine(guest).State != "running" {
				t.Fatalf("read %v, %q, and the guest is %s", res.Read, why, tart.Machine(guest).State)
			}
			if res = settle(); res.Read != environment.AllRead {
				t.Fatalf("its report was not read: %+v", res)
			}
			if err := v.Rest(t.Context(), dispatch.CheckoutAt(host), res.Read); err != nil {
				t.Fatal(err)
			}
			if m := tart.Machine(guest); m.State != "stopped" {
				t.Fatalf("the guest is %s", m.State)
			}
			if res := settle(); res.Read == environment.AllRead || res.Settled || tart.Machine(guest).State != "stopped" {
				t.Fatalf("settled %+v, and the guest is %s", res, tart.Machine(guest).State)
			}

			if !unblock {
				e.ws = host
				e.close(true)
				if left := v.Remove(dispatch.CheckoutAt(host)); len(left) != 0 || len(guestsOf(tart)) != 0 {
					t.Errorf("left %q, guests %q", left, guestsOf(tart))
				}
				if got := strings.TrimSpace(e.do(e.git, "", "--git-dir", filepath.Join(e.project, ".git"), "cat-file", "-t", feat)); got != "commit" {
					t.Errorf("its commit is a %q in the project", got)
				}
				return
			}
			launch, err := v.Prepare(t.Context(), environment.Run{Checkout: dispatch.CheckoutAt(host), Harness: "box", Past: environment.PastNeeded})
			if err != nil {
				t.Fatal(err)
			}
			launch.Started()
			if m := tart.Machine(guest); m.State != "running" || filepath.Join(m.Home, "project") != at {
				t.Fatalf("its next agent is in %+v", m)
			}
			e.reportOf(publish.Report{State: publish.ReportWaiting, Summary: "stuck: no db"})
			if res := settle(); res.Applied == nil || res.Applied.Summary != "stuck: no db" {
				t.Errorf("its next report was not read: %+v", res)
			}
		})
	}
}
