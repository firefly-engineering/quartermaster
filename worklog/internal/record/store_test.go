package record

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/exectest"
	"github.com/firefly-engineering/quartermaster/worklog/internal/engine"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
)

const day = "2026-12-19"

const journal = `# Worklog — 2026-12-19

**08:00 UTC:** testing.
`

// newStore is a store over a temp vault holding the day's journal, in a jj repo when jj is set.
func newStore(t *testing.T, withJJ bool) (*Store, string) {
	t.Helper()
	repo := t.TempDir()
	e := &engine.Engine{Repo: repo, Dir: "vault", LockTimeout: 5 * time.Second}
	if err := os.MkdirAll(filepath.Join(repo, "vault"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "vault", day+".md"), []byte(journal), 0o644); err != nil {
		t.Fatal(err)
	}
	if withJJ {
		bin, err := exec.LookPath("jj")
		if err != nil {
			t.Fatal("jj not found: run the tests in the dev shell")
		}
		home := t.TempDir()
		cfg := filepath.Join(home, "jj.toml")
		if err := os.WriteFile(cfg, []byte("[user]\nname = \"Test\"\nemail = \"test@example.com\"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		e.JJ, e.Env = bin, []string{"HOME=" + home, "JJ_CONFIG=" + cfg}
		for _, args := range [][]string{{"git", "init", repo}, {"-R", repo, "commit", "-m", "init"}} {
			cmd := exec.Command(bin, args...)
			cmd.Env = e.Env
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("jj %v: %v\n%s", args, err, out)
			}
		}
	}
	return &Store{Engine: e}, repo
}

func TestCreateGetByRefAndList(t *testing.T) {
	t.Parallel()
	s, _ := newStore(t, false)
	ctx := context.Background()
	a, err := s.Create(ctx, day, "t", &Record{Title: "A", Repo: "a/web", Ref: ref(t, "a/web#12")})
	if err != nil {
		t.Fatal(err)
	}
	if a.ID != "web-12" || a.State != note.Todo {
		t.Fatalf("%+v", a)
	}
	// Another owner's repo of the same name takes the qualified id.
	b, err := s.Create(ctx, day, "t", &Record{Title: "B", Repo: "b/web", Ref: ref(t, "b/web#12"), State: note.InProgress})
	if err != nil {
		t.Fatal(err)
	}
	if b.ID != "b-web-12" {
		t.Fatalf("collision id %q", b.ID)
	}
	// A third owner's collides with both.
	if _, err := s.Create(ctx, day, "t", &Record{Ref: ref(t, "c/web#12")}); err != nil {
		t.Fatalf("c/web#12 takes its qualified id: %v", err)
	}
	// The same ref twice is refused.
	if _, err := s.Create(ctx, day, "t", &Record{Ref: ref(t, "b/web#12")}); !errors.Is(err, ErrExists) {
		t.Errorf("got %v, want ErrExists", err)
	}
	// A record with a ref is an issue unless it says otherwise; one without a ref needs a kind.
	if got, err := s.Get("web-12"); err != nil || got.Kind != KindIssue {
		t.Errorf("default kind: %+v, %v", got, err)
	}
	if _, err := s.Create(ctx, day, "t", &Record{ID: "no-kind"}); !errors.Is(err, ErrNoKind) {
		t.Errorf("got %v, want ErrNoKind", err)
	}
	if _, err := s.Create(ctx, day, "t", &Record{ID: "bad-kind", Kind: "chore"}); err == nil {
		t.Error("an unknown kind was created")
	}
	// A ref-less record names its own id.
	if _, err := s.Create(ctx, day, "t", &Record{ID: "ritual-weekly", Kind: KindRitual, Title: "Weekly"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Create(ctx, day, "t", &Record{ID: "Bad Id", Kind: KindEvent}); !errors.Is(err, ErrBadID) {
		t.Errorf("got %v, want ErrBadID", err)
	}
	if _, err := s.Create(ctx, day, "t", &Record{ID: "ritual-weekly", Kind: KindRitual}); !errors.Is(err, ErrExists) {
		t.Errorf("got %v, want ErrExists", err)
	}
	if _, err := s.Create(ctx, day, "t", &Record{ID: "wrong-1", Ref: ref(t, "a/web#13")}); err == nil {
		t.Error("an id not derived from the ref was accepted")
	}

	for _, r := range []string{"a/web#12", "b/web#12", "c/web#12"} {
		got, err := s.ByRef(ref(t, r))
		if err != nil || got.Ref != ref(t, r) {
			t.Errorf("ByRef(%s) = %+v, %v", r, got, err)
		}
	}
	if _, err := s.ByRef(ref(t, "d/web#12")); !errors.Is(err, ErrNotFound) {
		t.Errorf("got %v, want ErrNotFound", err)
	}
	if _, err := s.Get("nothing-1"); !errors.Is(err, ErrNotFound) {
		t.Errorf("got %v, want ErrNotFound", err)
	}
	got, err := s.Get("b-web-12")
	if err != nil || got.Title != "B" || got.State != note.InProgress {
		t.Errorf("%+v %v", got, err)
	}

	all, err := s.List(nil)
	if err != nil || len(all) != 4 {
		t.Fatalf("%d records, %v", len(all), err)
	}
	ids := func(rs []*Record) []string {
		var out []string
		for _, r := range rs {
			out = append(out, r.ID)
		}
		return out
	}
	if want := []string{"b-web-12", "c-web-12", "ritual-weekly", "web-12"}; !slices.Equal(ids(all), want) {
		t.Errorf("ids %v, want %v", ids(all), want)
	}
	claimed, _ := s.List(And(OpenOnly(), InState(note.InProgress, note.InReview)))
	if !slices.Equal(ids(claimed), []string{"b-web-12"}) {
		t.Errorf("claimed %v", ids(claimed))
	}
	web, _ := s.List(ForRepo("A/WEB"))
	if !slices.Equal(ids(web), []string{"web-12"}) {
		t.Errorf("repo %v", ids(web))
	}
}

func TestListSkipsABadFileAndReportsIt(t *testing.T) {
	t.Parallel()
	s, repo := newStore(t, false)
	if _, err := s.Create(t.Context(), day, "t", &Record{ID: "ok", Kind: KindEvent}); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(repo, "vault", Dir)
	_ = os.WriteFile(filepath.Join(dir, "broken.md"), []byte("no frontmatter"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "Not An Id.md"), []byte("x"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "readme.txt"), []byte("x"), 0o644)
	got, err := s.List(nil)
	if len(got) != 1 || got[0].ID != "ok" || !errors.Is(err, ErrNoFrontmatter) || !errors.Is(err, ErrBadID) {
		t.Errorf("%v %v", got, err)
	}
}

func TestUpdateKeepsDeveloperEdits(t *testing.T) {
	t.Parallel()
	s, repo := newStore(t, false)
	p := filepath.Join(repo, "vault", Dir, "r-7.md")
	_ = os.MkdirAll(filepath.Dir(p), 0o755)
	_ = os.WriteFile(p, []byte(obsidian), 0o644)
	got, err := s.Update(t.Context(), day, "t", "r-7", func(r *Record) error {
		r.State = note.Done
		return nil
	})
	if err != nil || got.State != note.Done {
		t.Fatal(got, err)
	}
	b, _ := os.ReadFile(p)
	for _, keep := range []string{"cssclasses:\n  - wide", "rating: 4.50", "summary: 'it''s quoted'", "Notes the developer wrote.", "state: DONE"} {
		if !bytes.Contains(b, []byte(keep)) {
			t.Errorf("lost %q:\n%s", keep, b)
		}
	}
	if _, err := s.Update(t.Context(), day, "t", "missing", func(*Record) error { return nil }); !errors.Is(err, ErrNotFound) {
		t.Errorf("got %v", err)
	}
}

func TestUpdateWithNoChangeWritesNothing(t *testing.T) {
	t.Parallel()
	s, repo := newStore(t, true)
	p := filepath.Join(repo, "vault", Dir, "r-7.md")
	_ = os.MkdirAll(filepath.Dir(p), 0o755)
	_ = os.WriteFile(p, []byte(obsidian), 0o644)
	var res engine.FilesResult
	res, err := s.Mutate(t.Context(), day, "t", func(tx *Tx) (string, error) {
		r, err := tx.Get("r-7")
		if err != nil {
			return "", err
		}
		return "noop", tx.Update(r)
	})
	if err != nil || res.Changed || res.Committed {
		t.Errorf("%+v %v", res, err)
	}
}

// TestRecordAndJournalInOneCommit: a mutation that creates a record and edits the day's journal
// writes both and commits once.
func TestRecordAndJournalInOneCommit(t *testing.T) {
	t.Parallel()
	s, repo := newStore(t, true)
	res, err := s.Mutate(t.Context(), day, "task_dispatch", func(tx *Tx) (string, error) {
		r := &Record{Title: "T", Ref: ref(t, "o/r#1")}
		if err := tx.Create(r); err != nil {
			return "", err
		}
		// The tx sees its own write.
		if got, err := tx.ByRef(r.Ref); err != nil || got.ID != "r-1" {
			t.Errorf("read your write: %+v %v", got, err)
		}
		return "create " + r.ID, tx.Journal(func(n *note.Note, src []byte) ([]byte, error) {
			return bytes.Replace(src, []byte("testing."), []byte("created r-1."), 1), nil
		})
	})
	if err != nil || !res.Committed || len(res.Files) != 2 {
		t.Fatalf("%+v %v", res, err)
	}
	cmd := exec.Command(s.Engine.JJ, "-R", repo, "log", "--no-graph", "-r", "::@- ~ root()", "-T", `description.first_line() ++ "\n"`)
	cmd.Env = s.Engine.Env
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	if lines := strings.Split(strings.TrimSpace(string(out)), "\n"); lines[0] != "worklog(2026-12-19): task_dispatch: create r-1" {
		t.Errorf("log %q", lines)
	}
	cmd = exec.Command(s.Engine.JJ, "-R", repo, "diff", "-r", "@-", "--name-only")
	cmd.Env, cmd.Dir = s.Engine.Env, repo
	out, _ = cmd.Output()
	files := strings.Fields(string(out))
	slices.Sort(files)
	if !slices.Equal(files, []string{"vault/2026-12-19.md", "vault/items/r-1.md"}) {
		t.Errorf("commit holds %q", files)
	}
	j, _ := os.ReadFile(filepath.Join(repo, "vault", day+".md"))
	if !bytes.Contains(j, []byte("created r-1.")) {
		t.Errorf("journal:\n%s", j)
	}
}

// TestFailedCommitRestoresRecordAndJournal: with a jj that cannot commit, neither file stays.
func TestFailedCommitRestoresRecordAndJournal(t *testing.T) {
	t.Parallel()
	s, repo := newStore(t, false)
	if err := os.Mkdir(filepath.Join(repo, ".jj"), 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(repo, ".gitignore"), []byte(".quartermaster/\n"), 0o644)
	s.Engine.JJ = filepath.Join(t.TempDir(), "jj")
	_ = exectest.WriteScript(s.Engine.JJ, "echo 'signing failed' >&2\nexit 1\n")
	_, err := s.Mutate(t.Context(), day, "t", func(tx *Tx) (string, error) {
		if err := tx.Create(&Record{ID: "x", Kind: KindEvent}); err != nil {
			return "", err
		}
		return "h", tx.Journal(func(_ *note.Note, src []byte) ([]byte, error) {
			return bytes.Replace(src, []byte("testing."), []byte("changed."), 1), nil
		})
	})
	if err == nil || !strings.Contains(err.Error(), "signing failed") {
		t.Fatalf("got %v", err)
	}
	if j, _ := os.ReadFile(filepath.Join(repo, "vault", day+".md")); string(j) != journal {
		t.Errorf("journal not restored:\n%s", j)
	}
	if _, err := os.Stat(s.Path("x")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("record stayed: %v", err)
	}
}
