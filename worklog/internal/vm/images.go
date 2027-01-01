package vm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// maxSteps is how many times in a row a base, or a template, is made from the one before it: the next base is
// installed, and the next template made from its base. The guest's file system uses again what a collection freed, but whether the Mac gets
// it back is not known, nor all that a home and /var gather, so neither is left to grow for ever.
const maxSteps = 10

// recordedVersion is what a harness program's version command answered when a base was built.
type recordedVersion struct {
	Output string `json:"output,omitempty"`
	Err    string `json:"err,omitempty"`
}

// image is what the state directory keeps of a base or a template, beside what its name says.
type image struct {
	Kin      string                     // VM.kin as it was made
	System   string                     // the NixOS system it runs, "" when it was made before this was kept
	Steps    int                        // how many times in a row one was made from the one before it, this one included
	Seq      int                        // order in which it was made, 0 when it was adopted or made before this was kept
	Versions map[string]recordedVersion `json:",omitempty"` // harness program -> version output recorded when the base was made
}

// kin is what an image must share with one made from it, as nothing changes it later: the disk's size, the
// key and the user the worklog comes in with, and the way the first of them was installed.
func (v VM) kin() (string, error) {
	key, err := v.key()
	return digest(key, strconv.Itoa(v.env.Disk()), v.env.SSHUser, recipe), err
}

// records is the directory that keeps each image's record.
func (v VM) records() string { return filepath.Join(v.at.Dir, "images") }

// record is the file that keeps the image of the machine called name.
func (v VM) record(name string) string { return filepath.Join(v.records(), name) }

// recall is the image of the machine called name; an os.ErrNotExist when none was kept.
func (v VM) recall(name string) (i image, err error) {
	b, err := os.ReadFile(v.record(name))
	if err != nil {
		return i, err
	}
	if err := json.Unmarshal(b, &i); err != nil {
		return image{}, fmt.Errorf("%s: %w", v.record(name), err)
	}
	return i, nil
}

func (v VM) remember(name string, i image) error {
	b, err := json.Marshal(i)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(v.records(), 0o755); err != nil {
		return err
	}
	return os.WriteFile(v.record(name), b, 0o644)
}

// rememberMade writes i as the record of the image called name, with a sequence number greater than that of
// every record already kept.
func (v VM) rememberMade(ctx context.Context, name string, i image) error {
	release, err := v.lock(ctx, "images")
	if err != nil {
		return err
	}
	defer release()
	if i.Seq, err = v.nextSeq(); err != nil {
		return err
	}
	return v.remember(name, i)
}

// nextSeq is a sequence number greater than that of every image record kept.
func (v VM) nextSeq() (int, error) {
	entries, err := os.ReadDir(v.records())
	if errors.Is(err, os.ErrNotExist) {
		return 1, nil
	}
	if err != nil {
		return 0, err
	}
	best := 0
	for _, e := range entries {
		if of, err := v.recall(e.Name()); err == nil && of.Seq > best {
			best = of.Seq
		}
	}
	return best + 1, nil
}

// newer reports whether a, whose record file was modified at aTime, ranks ahead of b at bTime. Numbered
// records are ordered by their sequence number and rank above unnumbered ones, which are ordered by
// modification time.
func newer(a image, aTime time.Time, b image, bTime time.Time) bool {
	if a.Seq != b.Seq {
		return a.Seq > b.Seq
	}
	return aTime.After(bTime)
}

// adopt remembers the image of the machine called name, which is the current base or a template of it, when an
// earlier worklog made it. Its record is deliberately left unnumbered (Seq 0), so it ranks below every numbered
// image and among unnumbered ones by modification time: its order relative to numbered images is not known
// (this also holds if a --from-scratch replacement was killed after clone and before rememberMade).
func (v VM) adopt(name string) error {
	if _, err := v.recall(name); !errors.Is(err, os.ErrNotExist) {
		return err
	}
	kin, err := v.kin()
	if err != nil {
		return err
	}
	return v.remember(name, image{Kin: kin})
}

// before is the image to make a new one from: the last remembered of the machines in all that fits
// takes, "" when it is to be made from scratch.
func (v VM) before(all []machine, fits func(name string, i image) bool) (name string, i image, err error) {
	if v.scratch {
		return "", image{}, nil
	}
	kin, err := v.kin()
	if err != nil {
		return "", image{}, err
	}
	var last time.Time
	for _, m := range all {
		file, err := os.Stat(v.record(m.Name))
		if err != nil || m.State != stopped {
			continue
		}
		// One that does not read is no start, and is no reason to make nothing.
		if of, err := v.recall(m.Name); err == nil && of.Kin == kin && fits(m.Name, of) && (name == "" || newer(of, file.ModTime(), i, last)) {
			name, i, last = m.Name, of, file.ModTime()
		}
	}
	if i.Steps >= maxSteps {
		return "", image{}, nil
	}
	return name, i, nil
}

// templateBefore is the template to make t from, "" for none, whose base has the image given. system is
// what it must first be switched to, "" when it runs that already.
func (v VM) templateBefore(ctx context.Context, all []machine, t template, base image, as string, say func(string)) (from string, i image, system string, err error) {
	runsIt := func(old template, i image) bool {
		return i.System == base.System && (i.System != "" || old.base == t.base)
	}
	for _, m := range all {
		if old, ok := parseTemplate(m.Name); ok && old.project == t.project && old.base == t.base {
			if err := v.adopt(m.Name); err != nil { // of the base there is, so its kin is known
				return "", image{}, "", err
			}
		}
	}
	from, i, err = v.before(all, func(name string, i image) bool {
		old, ok := parseTemplate(name)
		return ok && old.project == t.project && (runsIt(old, i) || base.System != "")
	})
	if err != nil || from == "" {
		return "", image{}, "", err
	}
	if old, _ := parseTemplate(from); runsIt(old, i) {
		return from, i, "", nil
	}
	// The host's store may have lost the system since the base was made of it.
	err = timed(say, "building the system of "+v.env.Base, func() (err error) {
		if err := v.probe(ctx); err != nil { // nix would wait on a stopped builder for minutes
			return err
		}
		system, err = v.system(ctx, as)
		return err
	})
	if err == nil && system != base.System {
		err = fmt.Errorf("%s is another system now than when the base was made", v.env.Base)
	}
	if ctx.Err() != nil {
		return "", image{}, "", ctx.Err()
	}
	if err != nil {
		say(fmt.Sprintf("not made from %s, but from the base: %v", from, err))
		return "", image{}, "", nil
	}
	return from, i, system, nil
}

// system builds the whole configuration for the machine called name, and gives its path in the host's
// store, which a link keeps from nix's garbage collector until unlink.
func (v VM) system(ctx context.Context, name string) (string, error) {
	link := v.link(systemLink, name)
	if err := v.realise(ctx, toplevel, link); err != nil {
		return "", err
	}
	return os.Readlink(link)
}

// unlink removes the links to what nix built for the machine called name.
func (v VM) unlink(name string) error {
	var errs []error
	for _, kind := range links {
		errs = append(errs, removeFile(v.link(kind, name)))
	}
	return errors.Join(errs...)
}

// collect deletes from the guest's store at address all that nothing in it uses any more.
func (v VM) collect(ctx context.Context, address string) error {
	return v.ssh(ctx, address, "sudo -n nix-store --gc --quiet >/dev/null")
}

// reset has the guest at address forget what is its own, as the last thing done in an image: its logs and
// temporary files, and its machine id, so that each clone makes its own as it boots: a DHCP client named
// after a shared one may be given another guest's address.
func (v VM) reset(ctx context.Context, address string, say func(string)) error {
	// Neither is worth failing for, but each is told of: the size printed next may be larger for it.
	for _, step := range []struct{ what, line string }{
		// A file that goes by itself meanwhile is no failure.
		{"removing its logs and temporary files", "sudo -n find /var/log/journal /tmp /var/tmp -ignore_readdir_race -xdev -mindepth 1 -delete"},
		{"trimming its disk", "sync && sudo -n fstrim /"},
	} {
		if err := v.ssh(ctx, address, step.line); ctx.Err() != nil {
			return ctx.Err()
		} else if err != nil {
			say(fmt.Sprintf("%s failed, and the image is kept all the same: %v", step.what, err))
		}
	}
	// Emptied, not removed: systemd takes a missing one for a machine's first boot.
	if err := v.ssh(ctx, address, "sudo -n truncate -s 0 /etc/machine-id && sync"); err != nil {
		return fmt.Errorf("resetting the machine id: %w", err)
	}
	return nil
}

// received is how many bytes the guest at address received since it booted, over its network cards.
// known is false when it does not say.
func (v VM) received(ctx context.Context, address string) (bytes int64, known bool) {
	out, err := v.call(ctx, "ssh", v.at.SSH, nil, append(v.sshArgs(), v.login(address),
		`for d in /sys/class/net/*/device; do cat "${d%/device}/statistics/rx_bytes"; done`)...)
	if err != nil {
		return 0, false
	}
	for _, n := range strings.Fields(out) {
		card, err := strconv.ParseInt(n, 10, 64)
		if err != nil {
			return 0, false
		}
		bytes, known = bytes+card, true
	}
	return bytes, known
}

// metered is timed, for a phase in which the guest at address may download: it says how much that was.
func (v VM) metered(ctx context.Context, address string, say func(string), what string, by func() error) error {
	before, known := v.received(ctx, address)
	return timed(func(line string) {
		if after, still := v.received(ctx, address); known && still {
			line += fmt.Sprintf(", %.1f MB downloaded", float64(after-before)/1e6)
		}
		say(line)
	}, what, by)
}

// timed says how long by, the phase called what, took. One that fails says so by its error.
func timed(say func(string), what string, by func() error) error {
	start := time.Now()
	if err := by(); err != nil {
		return err
	}
	say(what + ": took " + since(start))
	return nil
}

func since(start time.Time) string { return time.Since(start).Round(100 * time.Millisecond).String() }
