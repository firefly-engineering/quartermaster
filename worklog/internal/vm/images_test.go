package vm

import (
	"fmt"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/vm/vmtest"
)

// redefine has the guest's configuration be another, under a reference of its own.
func (f *fixture) redefine(name string) {
	f.vm.env.Base = "path:/guests?rev=" + name + "#agent"
	f.Edit(func(s *vmtest.State) { s.Definition = name })
}

func (f *fixture) installs() (n int) {
	for _, c := range f.Calls() {
		if strings.Contains(c, "tart run") && strings.Contains(c, "--disk") || strings.Contains(c, devbox.Installer) {
			n++
		}
	}
	return n
}

// current are the base and the template of o/r that a preparation has now.
func (f *fixture) current(t *testing.T) (base, tmpl vmtest.Machine) {
	t.Helper()
	name, err := f.vm.base()
	if err != nil {
		t.Fatal(err)
	}
	_, _, of, err := f.vm.trunk(t.Context(), "o/r")
	if err != nil {
		t.Fatal(err)
	}
	return f.Machine(name), f.Machine(of.name())
}

func (f *fixture) saidOf(part string) string {
	i := slices.IndexFunc(f.said, func(l string) bool { return strings.Contains(l, part) })
	if i < 0 {
		return ""
	}
	return f.said[i]
}

// tieRecordTimes gives every image record file the same modification time.
func (f *fixture) tieRecordTimes(t *testing.T) {
	t.Helper()
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	entries, err := os.ReadDir(f.vm.records())
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if err := os.Chtimes(f.vm.record(e.Name()), at, at); err != nil {
			t.Fatal(err)
		}
	}
}

// A changed definition makes the new base from the last, with no installer, and the new template from the
// project's last: both run the new system alone, and hold nothing of the older one. The images they were made
// from are never changed.
func TestBuildFromTheOnesBefore(t *testing.T) {
	t.Parallel()
	f := newFixture(t, nil)
	f.build(t, "o/r")
	oldBase, oldTemplate := f.current(t)
	oldSystem := f.System()
	f.Forget()
	f.redefine("two")
	f.said = nil
	if err := f.vm.Build(t.Context(), "o/r", func(l string) {
		f.said = append(f.said, l)
		if !reflect.DeepEqual(f.Machine(oldBase.Name), oldBase) || !reflect.DeepEqual(f.Machine(oldTemplate.Name), oldTemplate) {
			t.Errorf("an older image was changed by %q", l)
		}
	}); err != nil {
		t.Fatal(err)
	}
	if n := f.installs(); n != 0 {
		t.Errorf("the installer was used %d times: %q", n, f.Calls())
	}
	base, tmpl := f.current(t)
	system := f.System()
	if system == oldSystem || base.Name == oldBase.Name {
		t.Fatal("nothing changed")
	}
	if base.State != "stopped" || base.Bootstrap || base.System != system || base.MachineID != "" || base.Logs ||
		!slices.Equal(base.Systems, []string{system}) || !slices.Equal(base.Store, []string{system}) {
		t.Errorf("base %+v", base)
	}
	if want := []string{vmtest.Shell("lock 1"), system, vmtest.Inputs("lock 1")}; tmpl.State != "stopped" || tmpl.System != system || tmpl.MachineID != "" || tmpl.Logs ||
		!slices.Equal(tmpl.Systems, []string{system}) || !sameSet(tmpl.Store, want) {
		t.Errorf("template %+v, want %q in its store", tmpl, want)
	}
	for name, from := range map[string]string{base.Name: oldBase.Name, tmpl.Name: oldTemplate.Name} {
		if l := f.saidOf(name + ": made"); !strings.Contains(l, ": made from "+from+" (step 1 of 10") {
			t.Errorf("said %q of %s", l, name)
		}
	}
	f.untouched(t)
}

func sameSet(a, b []string) bool {
	return slices.Equal(slices.Sorted(slices.Values(a)), slices.Sorted(slices.Values(b)))
}

// A changed flake.lock makes the new template from the last, which then holds one devshell, what it is
// evaluated from, and no path of the old one alone; the base is not used.
func TestTemplateFromTheOneBefore(t *testing.T) {
	t.Parallel()
	f := newFixture(t, nil)
	f.build(t, "o/r")
	_, old := f.current(t)
	f.Forget()
	f.Edit(func(s *vmtest.State) { s.Lock = "lock 2" })
	f.build(t, "o/r")
	_, tmpl := f.current(t)
	if want := []string{f.System(), vmtest.Shell("lock 2"), vmtest.Inputs("lock 2")}; !slices.Equal(tmpl.Shells, []string{vmtest.Shell("lock 2")}) || !sameSet(tmpl.Store, want) || tmpl.MachineID != "" {
		t.Errorf("template %+v, want %q in its store", tmpl, want)
	}
	calls := strings.Join(f.Calls(), "\n")
	if gone, sent := strings.Index(calls, "sudo -n rm -rf project"), strings.Index(calls, " push "); gone < 0 || gone > sent {
		t.Errorf("the older clone is not removed before trunk is sent:\n%s", calls)
	}
	if f.saidOf("entering it again: took ") == "" || !strings.HasSuffix(f.saidOf("entering it again: took "), ", 0.2 MB downloaded") {
		t.Errorf("said %q", f.said)
	}
	if !strings.Contains(calls, "tart clone "+old.Name+" ") || strings.Contains(calls, "tart clone "+basePrefix) || strings.Contains(calls, "nix copy") {
		t.Errorf("calls:\n%s", calls)
	}
	if got := f.ours(templatePrefix); !slices.Equal(got, []string{tmpl.Name}) {
		t.Errorf("templates %q", got)
	}
}

// The template a changed flake.lock left stays while there is no newer one, whatever guest ends, as the next
// is made from it.
func TestOldTemplateKeptForTheNext(t *testing.T) {
	t.Parallel()
	f := newFixture(t, nil)
	f.build(t, "o/r")
	_, old := f.current(t)
	if _, err := f.vm.StartGuest(t.Context(), "o/r", "issue-1"); err != nil {
		t.Fatal(err)
	}
	f.Edit(func(s *vmtest.State) { s.Lock = "lock 2" })
	if warnings, err := f.vm.StopGuest(t.Context(), "o/r", "issue-1"); err != nil || len(warnings) != 0 {
		t.Fatal(warnings, err)
	}
	if got := f.ours(templatePrefix); !slices.Equal(got, []string{old.Name}) {
		t.Errorf("templates %q, want %s", got, old.Name)
	}
	f.build(t, "o/r")
	if _, tmpl := f.current(t); !slices.Equal(f.ours(templatePrefix), []string{tmpl.Name}) || !strings.Contains(f.saidOf(tmpl.Name+": made"), "from "+old.Name) {
		t.Errorf("templates %q, said %q", f.ours(templatePrefix), f.said)
	}
}

// An image made from another passes the checks a fresh one does: one that fails them is not kept, and the
// one before it is as it was.
func TestBuildFromTheOneBeforeFails(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		fail func(*vmtest.State)
		boot time.Duration
		want string
	}{
		"no ssh":                     {fail: func(s *vmtest.State) { s.LockedOut = true }, boot: time.Second, want: "ssh: permission denied"},
		"a switch that did not take": {fail: func(s *vmtest.State) { s.OldBoot = true }, want: "it booted another system"},
		"a sudo that asks":           {fail: func(s *vmtest.State) { s.SudoAsks = true }, want: "lacks a signature by a trusted key"},
		"passwords":                  {fail: func(s *vmtest.State) { s.Passwords = "root" }, want: "sshd must refuse passwords for root"},
		"the copy":                   {fail: func(s *vmtest.State) { s.Fail["nix copy"] = "boom" }, want: "nix copy: boom"},
		"the older systems":          {fail: func(s *vmtest.State) { s.Fail["--delete-generations"] = "boom" }, want: "removing the systems before it"},
		"the collection":             {fail: func(s *vmtest.State) { s.Fail["nix-store --gc"] = "boom" }, want: "no longer uses: ssh: boom"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, nil)
			f.build(t, "o/r")
			oldBase, oldTemplate := f.current(t)
			f.redefine("two")
			if tc.boot != 0 {
				f.vm.at.Bounds.Boot = tc.boot
			}
			f.Edit(tc.fail)
			err := f.vm.Build(t.Context(), "o/r", func(string) {})
			if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "made from "+oldBase.Name) || !strings.Contains(err.Error(), "--from-scratch") {
				t.Errorf("err %v, want %q", err, tc.want)
			}
			if got := f.ours(prefix); !sameSet(got, []string{oldBase.Name, oldTemplate.Name}) ||
				!reflect.DeepEqual(f.Machine(oldBase.Name), oldBase) || !reflect.DeepEqual(f.Machine(oldTemplate.Name), oldTemplate) {
				t.Errorf("machines %q, the base before is %+v", got, f.Machine(oldBase.Name))
			}
		})
	}
}

// A template made from another that fails says the way round by --from-scratch only for what rests on that
// other: trunk and its devshell are the project's, which no base from scratch mends.
func TestTemplateFromTheOneBeforeFails(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		part string
		way  bool
	}{
		"the clone":       {"tart clone", true},
		"the older clone": {"rm -rf project", true},
		"the collection":  {"nix-store --gc", true},
		"trunk":           {" push ", false},
		"the devshell":    {"nix develop --profile", false},
		"the machine id":  {"/etc/machine-id", false},
		"what it can run": {"for d in $PATH", false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, nil)
			f.build(t, "o/r")
			_, old := f.current(t)
			f.Edit(func(s *vmtest.State) { s.Lock, s.Fail[tc.part] = "lock 2", "boom" })
			err := f.vm.Build(t.Context(), "o/r", func(string) {})
			if err == nil || !strings.Contains(err.Error(), "boom") {
				t.Fatalf("err %v", err)
			}
			for _, part := range []string{"made from " + old.Name, "--from-scratch, which makes the base and its templates"} {
				if strings.Contains(err.Error(), part) != tc.way {
					t.Errorf("err %v, says %q: want %v", err, part, tc.way)
				}
			}
			if got := f.ours(templatePrefix); !slices.Equal(got, []string{old.Name}) || !reflect.DeepEqual(f.Machine(old.Name), old) {
				t.Errorf("templates %q, the one before is %+v", got, f.Machine(old.Name))
			}
		})
	}
}

// A clean-up or a trim that fails loses no image, and is told of.
func TestResetFailureIsTold(t *testing.T) {
	t.Parallel()
	for part, what := range map[string]string{
		"find /var/log/journal": "removing its logs and temporary files failed, ",
		"fstrim":                "trimming its disk failed, ",
	} {
		f := newFixture(t, nil)
		f.Edit(func(s *vmtest.State) { s.Fail[part] = "boom" })
		f.build(t, "o/r")
		told := 0
		for _, l := range f.said {
			if strings.HasPrefix(l, what) && strings.HasSuffix(l, "boom") {
				told++
			}
		}
		if base, tmpl := f.current(t); told != 2 || base.State != "stopped" || tmpl.State != "stopped" {
			t.Errorf("%s: told %d times, want one for the base and one for the template: %q", part, told, f.said)
		}
	}
}

// An older template of another base stays when that base's next template cannot be made from the new one, as
// their disks differ, and goes when it can.
func TestOldTemplateOfAnotherKin(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		change func(*config.Environment)
		kept   bool
	}{
		"another disk": {func(e *config.Environment) { e.DiskGB = 120 }, true},
		"another base": {func(e *config.Environment) { e.Base = "path:/guests?rev=two#agent" }, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, nil)
			f.build(t, "o/r")
			_, old := f.current(t)
			first := f.vm
			tc.change(&f.vm.env)
			f.Edit(func(s *vmtest.State) { s.Lock = "lock 2" })
			f.build(t, "o/r")
			if kept := slices.Contains(f.ours(templatePrefix), old.Name); kept != tc.kept {
				t.Fatalf("templates %q, kept %v, want %v", f.ours(templatePrefix), kept, tc.kept)
			}
			if !tc.kept {
				return
			}
			if f.saidOf("tart delete "+old.Name) == "" {
				t.Errorf("said %q", f.said)
			}
			f.vm = first
			f.build(t, "o/r")
			if _, tmpl := f.current(t); !strings.Contains(f.saidOf(tmpl.Name+": made"), "from "+old.Name) || slices.Contains(f.ours(templatePrefix), old.Name) {
				t.Errorf("templates %q, said %q", f.ours(templatePrefix), f.said)
			}
		})
	}
}

// What a preparation killed as it made an image from another left is deleted by the next, which makes it from
// that other one again.
func TestKilledFromTheOneBefore(t *testing.T) {
	t.Parallel()
	f := newFixture(t, nil)
	f.build(t, "o/r")
	oldBase, _ := f.current(t)
	f.redefine("two")
	base, err := f.vm.base()
	if err != nil {
		t.Fatal(err)
	}
	half := oldBase
	half.Name, half.Systems = unfinished(base), []string{"half"}
	f.Edit(func(s *vmtest.State) { s.Machines = append(s.Machines, half) })
	f.build(t, "o/r")
	now, _ := f.current(t)
	if len(f.ours(newPrefix)) != 0 || !slices.Equal(now.Systems, []string{f.System()}) || !strings.Contains(f.saidOf(base+": made"), "from "+oldBase.Name) {
		t.Errorf("machines %q, base %+v, said %q", f.Machines(), now, f.said)
	}
}

// From scratch, the base is installed and the template made from it, though both are there, and one that
// fails leaves those as they were.
func TestFromScratch(t *testing.T) {
	t.Parallel()
	f := newFixture(t, nil)
	f.build(t, "o/r")
	base, tmpl := f.current(t)
	machines := f.ours(prefix)
	f.Forget()
	f.vm = f.vm.FromScratch()
	f.Edit(func(s *vmtest.State) { s.Passwords = "root" })
	if err := f.vm.Build(t.Context(), "o/r", func(string) {}); err == nil {
		t.Error("a base that takes passwords was kept")
	}
	if b, tm := f.current(t); !reflect.DeepEqual(b, base) || !reflect.DeepEqual(tm, tmpl) {
		t.Errorf("a failure left %+v and %+v", b, tm)
	}
	// The template alone, late: what the one there can run is still what its list says.
	f.Edit(func(s *vmtest.State) { s.Passwords, s.Programs, s.Fail["/etc/machine-id"] = "", []string{"sh"}, "boom" })
	if err := f.vm.Template(t.Context(), "o/r", func(string) {}); err == nil {
		t.Error("a template that was not reset was kept")
	}
	if has, err := f.vm.runs(tmpl.Name, vmtest.Harness); err != nil || !has {
		t.Errorf("the list of the template kept was changed: %v", err)
	}
	f.Edit(func(s *vmtest.State) { delete(s.Fail, "/etc/machine-id") })
	f.Forget()
	f.build(t, "o/r")
	b, tm := f.current(t)
	if f.installs() != 2 || b.MACAddress == base.MACAddress || tm.MACAddress == tmpl.MACAddress || !sameSet(f.ours(prefix), machines) {
		t.Errorf("base %+v, template %+v, calls %q", b, tm, f.Calls())
	}
	if !slices.ContainsFunc(f.Calls(), func(c string) bool { return strings.HasPrefix(c, "tart clone "+base.Name+" "+newPrefix) }) || strings.Contains(strings.Join(f.said, "\n"), "made from") {
		t.Errorf("the template is not from the base: said %q", f.said)
	}
}

// After maxSteps in a row, one is made from scratch, and the count starts again, even when every record
// file has the same modification time.
func TestStepsAreCounted(t *testing.T) {
	t.Parallel()
	f := newFixture(t, nil)
	f.build(t, "")
	f.tieRecordTimes(t)
	f.Forget()
	for i := range maxSteps + 2 {
		f.redefine(strings.Repeat("x", i+1))
		f.build(t, "")
		f.tieRecordTimes(t)
		want := 0
		if i >= maxSteps {
			want = 2 // the installer, built and run once
		}
		if got := f.installs(); got != want {
			t.Errorf("after %d changes: %d uses of the installer, want %d", i+1, got, want)
		}
	}
}

// So are a template's steps, after which it is made from its base, even when an older template stays and
// every record file has the same modification time.
func TestTemplateStepsAreCounted(t *testing.T) {
	t.Parallel()
	f := newFixture(t, nil)
	f.build(t, "o/r")
	if _, err := f.vm.StartGuest(t.Context(), "o/r", "issue-1"); err != nil {
		t.Fatal(err)
	}
	f.tieRecordTimes(t)
	for i := range maxSteps + 2 {
		f.Edit(func(s *vmtest.State) { s.Lock = strings.Repeat("x", i+1) })
		f.build(t, "o/r")
		f.tieRecordTimes(t)
		if from := f.saidOf(": made from ") != ""; from != (i != maxSteps) {
			t.Errorf("after %d changes: said %q", i+1, f.said)
		}
	}
}

// With all record times forced equal, the newest image is still chosen as the start for the next.
func TestBeforeWithEqualRecordTimes(t *testing.T) {
	t.Parallel()
	f := newFixture(t, nil)
	f.build(t, "o/r")
	if _, err := f.vm.StartGuest(t.Context(), "o/r", "issue-1"); err != nil {
		t.Fatal(err)
	}
	f.redefine("two")
	f.Edit(func(s *vmtest.State) { s.Lock = "lock 2" })
	f.build(t, "o/r")
	wantBase, wantTemplate := f.current(t)
	f.tieRecordTimes(t)

	s, err := Look(t.Context(), f.vm.at)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := f.vm.Before(s, ""); err != nil || got != wantBase.Name {
		t.Errorf("Before base = %q, %v; want %q", got, err, wantBase.Name)
	}
	if got, err := f.vm.Before(s, "o/r"); err != nil || got != wantTemplate.Name {
		t.Errorf("Before template = %q, %v; want %q", got, err, wantTemplate.Name)
	}

	f.redefine("three")
	f.Edit(func(s *vmtest.State) { s.Lock = "lock 3" })
	f.build(t, "o/r")
	base, tmpl := f.current(t)
	if l := f.saidOf(base.Name + ": made"); !strings.Contains(l, "from "+wantBase.Name) {
		t.Errorf("base said %q, want from %s", l, wantBase.Name)
	}
	if l := f.saidOf(tmpl.Name + ": made"); !strings.Contains(l, "from "+wantTemplate.Name) {
		t.Errorf("template said %q, want from %s", l, wantTemplate.Name)
	}
}

// Records without a sequence number (written by an earlier worklog, or adopted) still read and can be a
// start; they are ordered among themselves by modification time and rank below numbered records.
func TestUnnumberedImageRecords(t *testing.T) {
	t.Parallel()
	f := newFixture(t, nil)
	f.build(t, "")
	first, _ := f.current(t)
	f.redefine("two")
	f.build(t, "")
	second, _ := f.current(t)

	kin, err := f.vm.kin()
	if err != nil {
		t.Fatal(err)
	}
	legacy := fmt.Sprintf(`{"Kin":%q,"System":%q,"Steps":1}`, kin, f.System())
	for _, name := range []string{first.Name, second.Name} {
		if err := os.WriteFile(f.vm.record(name), []byte(legacy), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	early := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	late := early.Add(time.Hour)
	for _, tc := range []struct {
		firstAt, secondAt time.Time
		want              string
	}{
		{early, late, second.Name},
		{late, early, first.Name},
	} {
		if err := os.Chtimes(f.vm.record(first.Name), tc.firstAt, tc.firstAt); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(f.vm.record(second.Name), tc.secondAt, tc.secondAt); err != nil {
			t.Fatal(err)
		}
		s, err := Look(t.Context(), f.vm.at)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := f.vm.Before(s, ""); err != nil || got != tc.want {
			t.Fatalf("Before = %q, %v; want %q", got, err, tc.want)
		}
	}

	f.redefine("three")
	f.build(t, "")
	third, _ := f.current(t)
	if l := f.saidOf(third.Name + ": made"); !strings.Contains(l, "from "+first.Name) {
		t.Fatalf("said %q, want from %s", l, first.Name)
	}
	later := late.Add(time.Hour)
	if err := os.Chtimes(f.vm.record(third.Name), early, early); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(f.vm.record(first.Name), later, later); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(f.vm.record(second.Name)); err != nil {
		t.Fatal(err)
	}
	f.redefine("two")
	f.build(t, "")
	if err := os.Chtimes(f.vm.record(second.Name), later.Add(time.Hour), later.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}

	s, err := Look(t.Context(), f.vm.at)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := f.vm.Before(s, ""); err != nil || got != third.Name {
		t.Errorf("Before = %q, %v; want numbered %q", got, err, third.Name)
	}
}

// Only a base of the same disk, key and user is a start for another.
func TestNoKin(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(*config.Environment){
		"disk": func(e *config.Environment) { e.DiskGB = 120 },
		"user": func(e *config.Environment) { e.SSHUser = "other"; e.Base = "path:/guests#other" },
		"key": func(e *config.Environment) {
			e.SSHKey += "2"
			if err := os.WriteFile(e.SSHKey+".pub", []byte("ssh-ed25519 BBBB\n"), 0o644); err != nil {
				t.Error(err)
			}
		},
	} {
		f := newFixture(t, nil)
		f.build(t, "o/r")
		f.Forget()
		change(&f.vm.env)
		f.build(t, "o/r")
		if f.installs() != 2 || strings.Contains(strings.Join(f.said, "\n"), "made from") {
			t.Errorf("another %s: said %q", name, f.said)
		}
	}
}

// The images an earlier worklog made, of which nothing was kept, are a start too once one preparation has
// found the base current. While its system is not known, no template of another base is switched to it.
func TestImagesFromBeforeTheirRecord(t *testing.T) {
	t.Parallel()
	f := newFixture(t, nil)
	f.build(t, "o/r")
	base, old := f.current(t)
	forget := func(names ...string) {
		for _, name := range names {
			if err := os.Remove(f.vm.record(name)); err != nil {
				t.Fatal(err)
			}
		}
	}
	forget(base.Name, old.Name)
	f.Edit(func(s *vmtest.State) { s.Lock = "lock 2" })
	f.build(t, "o/r")
	_, tmpl := f.current(t)
	if !strings.Contains(f.saidOf(tmpl.Name+": made"), "from "+old.Name) {
		t.Errorf("said %q", f.said)
	}
	f.redefine("two")
	f.build(t, "o/r")
	base, two := f.current(t)
	if !strings.Contains(f.saidOf(two.Name+": made"), "from "+tmpl.Name) || two.System != f.System() {
		t.Errorf("template %+v, said %q", two, f.said)
	}
	forget(base.Name)
	if err := f.vm.discard(t.Context(), two.Name); err != nil {
		t.Fatal(err)
	}
	f.build(t, "o/r")
	if _, again := f.current(t); again.System != f.System() || strings.Contains(f.saidOf(again.Name+": made"), "made from") {
		t.Errorf("template %+v, said %q", again, f.said)
	}
}

// When the reference names another system than the base has, a template of another base is no start: the new
// one is made from the base.
func TestSystemThatMoved(t *testing.T) {
	t.Parallel()
	f := newFixture(t, nil)
	f.build(t, "o/r")
	f.redefine("two")
	f.build(t, "")
	base, _ := f.current(t)
	f.Edit(func(s *vmtest.State) { s.Definition = "moved" })
	f.build(t, "o/r")
	if _, tmpl := f.current(t); tmpl.System != base.System || f.saidOf("but from the base: ") == "" || strings.Contains(f.saidOf(tmpl.Name+": made"), "made from") {
		t.Errorf("template %+v, said %q", tmpl, f.said)
	}
}

// A preparation says how long each phase took, and what entering the devshell downloaded.
func TestPhasesAreTimed(t *testing.T) {
	t.Parallel()
	f := newFixture(t, nil)
	f.build(t, "")
	f.Edit(func(s *vmtest.State) { s.Machines[len(s.Machines)-1].Size = 5 })
	said := strings.Join(f.said, "\n")
	f.build(t, "o/r")
	said += "\n" + strings.Join(f.said, "\n")
	if l := f.saidOf(f.ours(templatePrefix)[0] + ": made in "); !strings.HasSuffix(l, ", 5 GB on disk") {
		t.Errorf("said %q of the template", l)
	}
	for _, phase := range []string{"asking the builder", "building the installer of path:/guests#agent", "building the system of path:/guests#agent",
		"installing path:/guests#agent", "copying the system", "booting", "cloning " + f.ours(basePrefix)[0], "sending trunk"} {
		if !regexp.MustCompile(`(?m)^` + regexp.QuoteMeta(phase) + `: took [0-9.]+m?s$`).MatchString(said) {
			t.Errorf("no time for %q in:\n%s", phase, said)
		}
	}
	if !regexp.MustCompile(`(?m)^entering the devshell at trunk 0123456789ab: took [0-9.]+m?s, 1\.5 MB downloaded$`).MatchString(said) {
		t.Errorf("said:\n%s", said)
	}
}
