package trust

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
)

func settings(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "settings.json")
	if err := os.WriteFile(path, []byte(body), 0o640); err != nil {
		t.Fatal(err)
	}
	// The umask may have stripped the group bit TestAddRemove expects to be kept.
	if err := os.Chmod(path, 0o640); err != nil {
		t.Fatal(err)
	}
	return path
}

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// equal compares two JSON documents by value.
func equal(t *testing.T, got, want string) {
	t.Helper()
	var g, w any
	if err := json.Unmarshal([]byte(got), &g); err != nil {
		t.Fatalf("%v in %s", err, got)
	}
	if err := json.Unmarshal([]byte(want), &w); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(g, w) {
		t.Errorf("got %s\nwant %s", got, want)
	}
}

func TestAddRemove(t *testing.T) {
	t.Parallel()
	const before = `{"model": "x", "n": 12345678901234567890, "permissions": {"allow": ["a && b > c"]}, "trustedWorkspaces": ["/home", "/ws/issue-10"]}`
	path := settings(t, before)
	if err := Add(path, "/ws/issue-1"); err != nil {
		t.Fatal(err)
	}
	added := read(t, path)
	equal(t, added, strings.Replace(before, `issue-10"`, `issue-10", "/ws/issue-1"`, 1))
	for _, want := range []string{"12345678901234567890", "a && b > c"} {
		if !strings.Contains(added, want) {
			t.Errorf("%q is not kept as written in %s", want, added)
		}
	}
	if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o640 {
		t.Errorf("mode %v, %v: want it kept", fi.Mode(), err)
	}
	if err := Add(path, "/ws/issue-1"); err != nil {
		t.Fatal(err)
	}
	if got := read(t, path); got != added {
		t.Errorf("a second Add wrote %s", got)
	}
	if err := Remove(path, "/ws/issue-1"); err != nil {
		t.Fatal(err)
	}
	equal(t, read(t, path), before)
	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(path), "*")); len(left) != 1 {
		t.Errorf("files left: %q", left)
	}
}

func TestMissingFile(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "agy", "settings.json")
	if err := Remove(path, "/ws/1"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err == nil {
		t.Error("Remove made the file")
	}
	if err := Add(path, "/ws/1"); err != nil {
		t.Fatal(err)
	}
	equal(t, read(t, path), `{"trustedWorkspaces": ["/ws/1"]}`)
}

func TestUnparsable(t *testing.T) {
	t.Parallel()
	for _, body := range []string{"", "{", "null", "[]", `{"trustedWorkspaces": "/a"}`} {
		path := settings(t, body)
		for name, f := range map[string]func(string, string) error{"Add": Add, "Remove": Remove} {
			if err := f(path, "/ws/1"); err == nil || !strings.Contains(err.Error(), "settings.json") {
				t.Errorf("%s of %q: err %v, want one naming the file", name, body, err)
			}
		}
		if got := read(t, path); got != body {
			t.Errorf("%q became %q", body, got)
		}
	}
}

// A settings file kept elsewhere, as by a dotfiles repo, stays a symlink.
func TestSymlink(t *testing.T) {
	t.Parallel()
	path := settings(t, "{}")
	link := filepath.Join(t.TempDir(), "link.json")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	if err := Add(link, "/ws/1"); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Lstat(link); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Errorf("the link was replaced: %v, %v", fi, err)
	}
	equal(t, read(t, path), `{"trustedWorkspaces": ["/ws/1"]}`)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := Add(link, "/ws/1"); err == nil {
		t.Error("Add through a dangling link: no error")
	}
	if fi, err := os.Lstat(link); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Errorf("the dangling link was replaced: %v, %v", fi, err)
	}
}

func TestConcurrentAdds(t *testing.T) {
	t.Parallel()
	path := settings(t, "{}")
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Go(func() {
			if err := Add(path, "/ws/"+strconv.Itoa(i)); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	var got struct{ TrustedWorkspaces []string }
	if err := json.Unmarshal([]byte(read(t, path)), &got); err != nil || len(got.TrustedWorkspaces) != 20 {
		t.Errorf("%d folders, %v: want 20", len(got.TrustedWorkspaces), err)
	}
}
