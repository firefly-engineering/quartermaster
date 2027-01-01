package machinetest

import (
	"context"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/command"
	"github.com/firefly-engineering/quartermaster/worklog/internal/machine"
)

// Script is the program Contract runs, for a machine that has a shell: its body after the `#!` line.
const Script = `verb=$1
[ -n "$2" ] && printf '%s' "$2"
case "$verb" in
cat) PATH=/usr/bin:/bin:$PATH; exec cat ;;
fail) printf 'why\n' >&2; exit 3 ;;
where) pwd -P; printf '%s,%s' "${QM-unset}" "${HOME-unset}" ;;
sleep) : >"$3"; PATH=/usr/bin:/bin:$PATH; exec sleep 20 ;;
hold) : >"$3"; PATH=/usr/bin:/bin:$PATH; sleep 20 & wait ;;
mode) PATH=/usr/bin:/bin:$PATH; ls -ld "$3" | cut -c1-10 ;;
beat) PATH=/usr/bin:/bin:$PATH
	i=0; while [ $i -lt 200 ]; do i=$((i+1)); echo >>"$3"; sleep 0.05; done >/dev/null 2>&1 &
	wait ;;
unlock) PATH=/usr/bin:/bin:$PATH; exec chmod -R u+w "$3" ;;
esac
`

// Act is Script as a program of the fake f.
func (f *Fake) Act(ctx context.Context, c machine.Command) (stdout, stderr []byte, code int) {
	args := append(append([]string{}, c.Args...), "", "")
	stdout = []byte(args[1])
	switch args[0] {
	case "cat":
		stdout = append(stdout, c.Stdin...)
	case "fail":
		return stdout, []byte("why\n"), 3
	case "where":
		env := map[string]string{"QM": "unset", "HOME": "unset"}
		for _, kv := range c.Env {
			k, v, _ := strings.Cut(kv, "=")
			env[k] = v
		}
		stdout = append(stdout, c.Dir+"\n"+env["QM"]+","+env["HOME"]...)
	case "sleep", "hold", "beat":
		if err := f.WriteFile(ctx, args[2], nil, 0o644); err != nil {
			return nil, []byte(err.Error()), 1
		}
		<-ctx.Done()
	case "mode":
		f.mu.Lock()
		defer f.mu.Unlock()
		stdout = append(stdout, f.files[args[2]].mode.String()+"\n"...)
	case "unlock": // rm heeds no mode here
	}
	return stdout, nil, 0
}

// Contract checks m as every machine.Machine is: program is Script there, and dir an empty directory,
// by its real path. Its parts run at once, and Contract returns when all have ended.
func Contract(t *testing.T, m machine.Machine, program, dir string) {
	t.Helper()
	t.Run("contract", func(t *testing.T) { contract(t, m, program, dir) })
}

func contract(t *testing.T, m machine.Machine, program, dir string) {
	part := func(name string, check func(*testing.T)) {
		t.Run(name, func(t *testing.T) { t.Parallel(); check(t) })
	}
	var binary []byte
	for i := range 1 << 17 { // more than a pipe holds
		binary = append(binary, byte(i), byte(i>>8))
	}
	run := func(t *testing.T, c machine.Command) ([]byte, error) {
		c.Program = program
		return m.Run(t.Context(), c)
	}

	for _, c := range []struct {
		name string
		cmd  machine.Command
		want string
	}{
		{"no output", machine.Command{Args: []string{"none"}}, ""},
		{"no newline added, none removed", machine.Command{Args: []string{"none", "a\r\n\n b\n\n"}}, "a\r\n\n b\n\n"},
		{"arguments no shell reads", machine.Command{Args: []string{"none", `it's $HOME "*" \n; exit 4`}}, `it's $HOME "*" \n; exit 4`},
		{"an empty input", machine.Command{Args: []string{"cat"}}, ""},
		{"an input, binary", machine.Command{Args: []string{"cat"}, Stdin: binary}, string(binary)},
		{"an input it does not read", machine.Command{Args: []string{"none", "x"}, Stdin: binary}, "x"},
		{"its directory and whole environment", machine.Command{Args: []string{"where"}, Dir: dir, Env: []string{"QM=it's\nset"}}, dir + "\nit's\nset,unset"},
		{"an output at its bound", machine.Command{Args: []string{"none", "12345"}, MaxOutput: 5}, "12345"},
	} {
		part(c.name, func(t *testing.T) {
			if out, err := run(t, c.cmd); err != nil || string(out) != c.want {
				t.Errorf("%d bytes %.80q, %v; want %d", len(out), out, err, len(c.want))
			}
		})
	}

	for _, c := range []struct {
		name           string
		cmd            machine.Command
		stdout, stderr string
	}{
		{"a failing command", machine.Command{Args: []string{"fail", "out"}}, "out", "why\n"},
		{"a failing command over its bound", machine.Command{Args: []string{"fail", "output"}, MaxOutput: 2}, "ou", "wh"},
	} {
		part(c.name, func(t *testing.T) {
			_, err := run(t, c.cmd)
			if exit := (*command.ExitError)(nil); !errors.As(err, &exit) || exit.Code != 3 || string(exit.Stdout) != c.stdout || string(exit.Stderr) != c.stderr {
				t.Errorf("%#v", err)
			}
		})
	}
	part("over its bound", func(t *testing.T) {
		out, err := run(t, machine.Command{Args: []string{"cat"}, Stdin: binary, MaxOutput: len(binary) - 1})
		if !errors.Is(err, command.ErrOutput) || out != nil {
			t.Errorf("%d bytes, %v", len(out), err)
		}
	})
	part("no such program", func(t *testing.T) {
		for _, env := range [][]string{nil, {"PATH=relative:/none"}} {
			if _, err := m.Run(t.Context(), machine.Command{Program: "qm-no-such-program", Env: env}); !errors.Is(err, command.NotFound("qm-no-such-program")) {
				t.Error(err)
			}
		}
	})
	part("a program by its name, with no PATH", func(t *testing.T) {
		named := machine.Command{Program: "test", Args: []string{"-e", dir}, Env: []string{"path=x", "IFS=y"}}
		if _, err := command.LookPath("test", []string{"PATH=/usr/bin:/bin"}); err != nil { // as on NixOS, where a machine given no PATH finds sh and env alone
			named.Program, named.Args = "sh", []string{"-c", ":"}
		}
		if _, err := m.Run(t.Context(), named); err != nil {
			t.Error(err)
		}
	})
	part("no such directory", func(t *testing.T) {
		_, err := run(t, machine.Command{Dir: dir + "/none"})
		if exit := (*command.ExitError)(nil); err == nil || errors.As(err, &exit) {
			t.Errorf("%v, want one that never ran", err)
		}
	})
	// Given up on as soon as it has started: "hold" leaves a child that keeps its output open, and
	// "beat" one that does not, and writes to the file for 10 seconds.
	for _, verb := range []string{"sleep", "hold", "beat"} {
		part("given up on, "+verb, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			started := dir + "/started-" + verb
			done := make(chan error, 1)
			go func() {
				_, err := m.Run(ctx, machine.Command{Program: program, Args: []string{verb, "", started}})
				done <- err
			}()
			for {
				there, err := machine.Exists(t.Context(), m, started)
				if err != nil {
					t.Fatal(err)
				}
				if there {
					break
				}
				select {
				case err := <-done:
					t.Fatalf("ended before it was given up on: %v", err)
				case <-time.After(5 * time.Millisecond):
				}
			}
			cancel()
			start := time.Now()
			if err := <-done; !errors.Is(err, context.Canceled) {
				t.Error(err)
			}
			if d := time.Since(start); d > 10*time.Second { // both run for 20
				t.Errorf("returned after %v", d)
			}
			// Nothing it started is left writing.
			var size [2]int
			for i := range size {
				b, err := m.CopyOut(t.Context(), started, 1<<10)
				if err != nil {
					t.Fatal(err)
				}
				size[i] = len(b)
				time.Sleep(300 * time.Millisecond)
			}
			if size[0] != size[1] {
				t.Errorf("still writing: %d bytes, then %d", size[0], size[1])
			}
		})
	}
	part("paths", func(t *testing.T) { paths(t, m, dir) })
	part("files", func(t *testing.T) { files(t, m, program, dir, binary) })
}

// paths checks what package machine's functions find and make on m, in dir.
func paths(t *testing.T, m machine.Machine, dir string) {
	t.Helper()
	ctx := t.Context()
	fatal := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	// Links are what a copy of a directory brings.
	src := t.TempDir()
	fatal(errors.Join(os.MkdirAll(filepath.Join(src, "bin", "tool"), 0o755), os.MkdirAll(filepath.Join(src, ".hidden dir"), 0o755), os.MkdirAll(filepath.Join(src, "bin2"), 0o755),
		os.WriteFile(filepath.Join(src, "file"), []byte("kept"), 0o644), os.WriteFile(filepath.Join(src, "bin2", "tool"), nil, 0o755),
		os.WriteFile(filepath.Join(src, "bin2", "plain"), nil, 0o644)))
	for at, target := range map[string]string{"to-file": "file", "to-dir": "bin", "to-none": "none", "round": "round", "bin2/linked": "tool"} {
		fatal(os.Symlink(target, filepath.Join(src, at)))
	}
	in := dir + "/pa'ths *"
	fatal(m.CopyIn(ctx, src, in))

	want := map[string]machine.Found{
		"file": {File: true}, "bin": {Dir: true}, "none": {}, "to-file": {Link: true, File: true}, "to-dir": {Link: true, Dir: true},
		"to-none": {Link: true}, "round": {Link: true}, "to-dir/tool": {Dir: true}, "file/x": {},
	}
	var at []string
	for name := range want {
		at = append(at, in+"/"+name)
	}
	found, err := machine.Look(ctx, m, at...)
	fatal(err)
	for i, f := range found {
		if w := want[strings.TrimPrefix(at[i], in+"/")]; f != w || f.Exists() != (w != machine.Found{}) {
			t.Errorf("%s: %+v, want %+v", at[i], f, w)
		}
	}
	for path, want := range map[string][]string{in: {".hidden dir", "bin", "bin2"}, in + "/to-dir": {"tool"}, in + "/bin2": nil, in + "/none": nil, in + "/file": nil} {
		if got, err := machine.Dirs(ctx, m, path); err != nil || !slices.Equal(got, want) {
			t.Errorf("directories in %s: %q, %v; want %q", path, got, err, want)
		}
	}
	for path, want := range map[string]string{in + "/to-dir/tool": in + "/bin/tool", in: in, in + "/file": in + "/file", in + "/to-file": in + "/file",
		in + "/bin2/linked": in + "/bin2/tool"} {
		if got, err := machine.RealPath(ctx, m, path); err != nil || got != want {
			t.Errorf("%s is really %q, %v; want %q", path, got, err, want)
		}
	}
	for _, name := range []string{"none", "to-none", "file/x"} {
		if got, err := machine.RealPath(ctx, m, in+"/"+name); !errors.Is(err, fs.ErrNotExist) || got != "" {
			t.Errorf("%s, where nothing is, is really %q, %v", name, got, err)
		}
	}

	// Neither a directory of the name, nor a file that is not executable, nor a relative directory.
	env := []string{"PATH=bin2:" + in + "/bin:" + in + "/none:" + in + "/bin2"}
	for name, want := range map[string]string{"tool": in + "/bin2/tool", "linked": in + "/bin2/linked", "bin/x": "bin/x"} {
		if got, err := machine.LookPath(ctx, m, name, env); err != nil || got != want {
			t.Errorf("%s is %q, %v; want %q", name, got, err, want)
		}
	}
	for _, name := range []string{"plain", "sh", "qm-no-such-program"} { // sh is not on this PATH
		if got, err := machine.LookPath(ctx, m, name, env); !errors.Is(err, command.NotFound(name)) || got != "" {
			t.Errorf("%s is %q, %v; want none", name, got, err)
		}
	}
	if _, err := machine.LookPath(ctx, m, "qm-no-such-program", nil); !errors.Is(err, command.NotFound("qm-no-such-program")) {
		t.Errorf("on the machine's own PATH: %v", err)
	}

	// A program is one only when it can be executed, by name or by path.
	tool, plain := in+"/bin2/tool", in+"/bin2/plain"
	located, missing, err := machine.Locate(ctx, m, tool, plain, in+"/bin", "qm-no-such-program", "bin2/tool", tool)
	if err != nil || !maps.Equal(located, map[string]string{tool: tool}) {
		t.Errorf("located %q, %v", located, err)
	}
	if want := map[string]string{plain: plain + " is not an executable file there", in + "/bin": in + "/bin is not an executable file there",
		"qm-no-such-program": "qm-no-such-program not found on PATH there", "bin2/tool": "bin2/tool is not an absolute path"}; !maps.Equal(missing, want) {
		t.Errorf("missing %q, want %q", missing, want)
	}

	for range 2 { // ones that are there already are no error
		fatal(machine.MkdirIn(ctx, m, in, 0o700, "bin", "a b", "c"))
	}
	if found, err := machine.Look(ctx, m, in+"/bin/a b/c"); err != nil || !found[0].Dir {
		t.Errorf("made %+v, %v", found, err)
	}
	for _, name := range []string{"to-dir", "to-none", "file"} {
		if err := machine.MkdirIn(ctx, m, in, 0o700, name, "made"); err == nil || !strings.Contains(err.Error(), name+" is not a directory") {
			t.Errorf("made in %s: %v", name, err)
		}
	}
	if found, err := machine.Look(ctx, m, in+"/bin/made", in+"/none"); err != nil || found[0].Exists() || found[1].Exists() {
		t.Errorf("made through a link: %+v, %v", found, err)
	}

	// What an agent could have put in a file's place is told from the file.
	fatal(m.CopyIn(ctx, src, in+"/taken"))
	for at, want := range map[string]error{
		"bin2/tool": nil, "bin2/linked": machine.ErrLink, "to-dir/tool": machine.ErrLink, "to-none/x": machine.ErrLink,
		"bin/tool": machine.ErrNotRegular, "bin2/none": fs.ErrNotExist, "none/x": fs.ErrNotExist, "file/x": fs.ErrNotExist,
	} {
		name, file, _ := strings.Cut(at, "/")
		if b, err := machine.Take(ctx, m, in+"/taken", name, file, in+"/private", 10); !errors.Is(err, want) || len(b) != 0 {
			t.Errorf("took %s: %q, %v; want %v", at, b, err, want)
		}
	}
	for limit, want := range map[int]error{4: nil, 3: machine.ErrTooLarge} {
		if b, err := machine.Take(ctx, m, in, "taken", "file", in+"/private", limit); !errors.Is(err, want) || want == nil && string(b) != "kept" {
			t.Errorf("took at most %d bytes: %q, %v; want %v", limit, b, err, want)
		}
	}
	if b, err := machine.Take(ctx, m, in+"/none", "taken", "file", in+"/private", 10); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("took from nowhere: %q, %v", b, err)
	}

	// A link is replaced by what is written there, and what it names is left alone.
	one := filepath.Join(src, "one")
	fatal(os.WriteFile(one, []byte("new"), 0o644))
	fatal(m.WriteFile(ctx, in+"/to-file", []byte("new"), 0o644))
	fatal(m.CopyIn(ctx, one, in+"/to-none"))
	for path, want := range map[string]string{"/to-file": "new", "/file": "kept", "/to-none": "new"} {
		if b, err := m.CopyOut(ctx, in+path, 10); err != nil || string(b) != want {
			t.Errorf("%s: %q, %v; want %q", path, b, err, want)
		}
	}
	if found, err := machine.Look(ctx, m, in+"/none"); err != nil || found[0].Exists() {
		t.Errorf("written through a link: %+v, %v", found, err)
	}
	fatal(machine.Rename(ctx, m, in+"/bin/a b", in+"/moved"))
	if found, err := machine.Look(ctx, m, in+"/moved/c", in+"/bin/a b"); err != nil || !found[0].Dir || found[1].Exists() {
		t.Errorf("moved %+v, %v", found, err)
	}
	for _, name := range []string{"bin", "file", "to-dir"} { // never into what is there
		if err := machine.Rename(ctx, m, in+"/moved", in+"/"+name); err == nil || !strings.Contains(err.Error(), "is there already") {
			t.Errorf("moved to %s: %v", name, err)
		}
	}
	if err := machine.Rename(ctx, m, in+"/none", in+"/new"); err == nil {
		t.Error("moved nothing")
	}

	// One file takes another's place, a read-only one's and a link's, and never a directory's.
	for at, data := range map[string]string{"file": "newer", "to-file": "first", "fresh": "only"} {
		fatal(m.WriteFile(ctx, in+"/"+at+".new", []byte(data), 0o600))
		fatal(machine.Replace(ctx, m, in+"/"+at+".new", in+"/"+at))
		if b, err := m.CopyOut(ctx, in+"/"+at, 10); err != nil || string(b) != data {
			t.Errorf("replaced %s: %q, %v; want %q", at, b, err, data)
		}
		if there, err := machine.Exists(ctx, m, in+"/"+at+".new"); err != nil || there {
			t.Errorf("%s.new is still there: %v, %v", at, there, err)
		}
	}
	for _, c := range [][2]string{{"file", "bin"}, {"none", "file"}} {
		if err := machine.Replace(ctx, m, in+"/"+c[0], in+"/"+c[1]); err == nil {
			t.Errorf("%s took the place of %s", c[0], c[1])
		}
	}
	if b, err := m.CopyOut(ctx, in+"/file", 10); err != nil || string(b) != "newer" {
		t.Errorf("kept %q, %v", b, err)
	}
	fatal(machine.Remove(ctx, m, in))
}

// files checks what m does with files, in dir.
func files(t *testing.T, m machine.Machine, program, dir string, binary []byte) {
	t.Helper()
	ctx := t.Context()
	reads := func(path, want string) {
		t.Helper()
		if b, err := m.CopyOut(ctx, path, len(want)); err != nil || string(b) != want {
			t.Errorf("%s: %d bytes, %v; want %d", path, len(b), err, len(want))
		}
	}
	exists := func(path string, want bool) {
		t.Helper()
		if got, err := machine.Exists(ctx, m, path); err != nil || got != want {
			t.Errorf("%s exists %v, %v; want %v", path, got, err, want)
		}
	}
	src := t.TempDir()
	for path, data := range map[string]string{"one": "1", "tree/a": "a", "tree/sub/b": string(binary)} {
		if err := errors.Join(os.MkdirAll(filepath.Dir(filepath.Join(src, path)), 0o755), os.WriteFile(filepath.Join(src, path), []byte(data), 0o644)); err != nil {
			t.Fatal(err)
		}
	}
	if err := errors.Join(os.Symlink("a", filepath.Join(src, "tree", "link")), os.Symlink("sub", filepath.Join(src, "tree", "to-sub")), os.Symlink("one", filepath.Join(src, "to-one")), os.Symlink("tree", filepath.Join(src, "to-tree"))); err != nil {
		t.Fatal(err)
	}

	// As a nix store has them: nothing in it can be written, its directories included.
	locked := map[string]fs.FileMode{"locked/sub/f": 0o444, "locked/sub": 0o555, "locked": 0o555}
	if err := errors.Join(os.MkdirAll(filepath.Join(src, "locked/sub"), 0o755), os.WriteFile(filepath.Join(src, "locked/sub/f"), []byte("f"), 0o644)); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"locked/sub/f", "locked/sub", "locked"} {
		if err := os.Chmod(filepath.Join(src, path), locked[path]); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { // so src can be removed
		if err := errors.Join(os.Chmod(filepath.Join(src, "locked"), 0o755), os.Chmod(filepath.Join(src, "locked/sub"), 0o755)); err != nil {
			t.Error(err)
		}
	})

	in := dir + "/made/it's here"
	exists(in, false)
	for range 2 { // one that is there already is no error
		if err := machine.MkdirAll(ctx, m, in); err != nil {
			t.Fatal(err)
		}
	}
	exists(in, true)
	for _, c := range []struct{ src, dst string }{{"one", "file"}, {"to-one", "followed"}, {"tree", "tree"}, {"to-tree", "tree2"}, {"locked", "locked"}} {
		if err := m.CopyIn(ctx, filepath.Join(src, c.src), in+"/"+c.dst); err != nil {
			t.Errorf("%s in: %v", c.src, err)
		}
	}
	for path, mode := range locked {
		want := mode.String()
		if path != "locked/sub/f" {
			want = (fs.ModeDir | mode).String()
		}
		out, err := m.Run(ctx, machine.Command{Program: program, Args: []string{"mode", "", in + "/" + path}})
		if err != nil || strings.TrimSpace(string(out)) != want {
			t.Errorf("%s has mode %q, %v; want %s", path, out, err, want)
		}
	}
	var together sync.WaitGroup
	for path, want := range map[string]string{"/file": "1", "/followed": "1", "/tree/a": "a", "/tree2/a": "a", "/tree/sub/b": string(binary), "/locked/sub/f": "f"} {
		together.Go(func() { reads(in+path, want) })
	}
	together.Wait()
	for _, data := range []string{"first", ""} { // the second replaces a read-only one
		if err := m.WriteFile(ctx, in+"/file", []byte(data), 0o444); err != nil {
			t.Errorf("written: %v", err)
		}
		reads(in+"/file", data)
	}

	for name, c := range map[string]struct {
		path  string
		limit int
		want  error
	}{
		"over its cap": {in + "/tree/sub/b", len(binary) - 1, machine.ErrTooLarge},
		"missing":      {in + "/none", 10, fs.ErrNotExist},
		"a directory":  {in + "/tree", 10, machine.ErrNotRegular},
		"a link":       {in + "/tree/link", 10, machine.ErrNotRegular},
	} {
		together.Go(func() {
			if b, err := m.CopyOut(ctx, c.path, c.limit); !errors.Is(err, c.want) || b != nil {
				t.Errorf("%s: %d bytes, %v; want %v", name, len(b), err, c.want)
			}
		})
	}
	together.Wait()
	// Nothing goes in a directory that is there, empty or not, nor in one a link names.
	if err := machine.MkdirAll(ctx, m, in+"/empty"); err != nil {
		t.Fatal(err)
	}
	for _, dst := range []string{in + "/empty", in + "/tree", in + "/tree/to-sub"} {
		together.Go(func() {
			for _, name := range []string{"one", "tree"} {
				if err := m.CopyIn(ctx, filepath.Join(src, name), dst); !errors.Is(err, machine.ErrDirectory) {
					t.Errorf("%s in over %s: %v", name, dst, err)
				}
				exists(dst+"/"+name, false)
			}
			if err := m.WriteFile(ctx, dst, nil, 0o644); !errors.Is(err, machine.ErrDirectory) {
				t.Errorf("written over %s: %v", dst, err)
			}
			exists(dst+"/file", false)
		})
	}
	together.Wait()
	if err := m.CopyIn(ctx, filepath.Join(src, "none"), in+"/x"); err == nil {
		t.Error("a missing file was copied in")
	}
	if err := m.WriteFile(ctx, in+"/none/x", nil, 0o644); err == nil {
		t.Error("written in a directory that is not there")
	}
	if _, err := m.Run(ctx, machine.Command{Program: program, Args: []string{"unlock", "", in + "/locked"}}); err != nil {
		t.Error(err)
	}
	for range 2 {
		if err := machine.Remove(ctx, m, dir+"/made"); err != nil {
			t.Errorf("removing: %v", err)
		}
	}
	exists(in, false)
}
