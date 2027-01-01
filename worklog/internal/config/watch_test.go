package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestFileWatchDetectsContentChanges(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	v1 := filepath.Join(dir, "v1.toml")
	v2 := filepath.Join(dir, "v2.toml")
	v2Same := filepath.Join(dir, "v2same.toml")
	link := filepath.Join(dir, "worklog.toml")

	// Equal byte length and identical mtime (epoch 1, like /nix/store) to prove content — not stat —
	// drives change detection.
	nixTime := time.Unix(1, 0)
	for path, body := range map[string]string{
		v1:     "[machine.aaa]\n",
		v2:     "[machine.bbb]\n",
		v2Same: "[machine.aaa]\n",
	} {
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, nixTime, nixTime); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(v1, link); err != nil {
		t.Fatal(err)
	}

	w := NewFileWatch(link)
	if w.Changed() {
		t.Fatal("unchanged link reported changed")
	}

	// Swapping symlink to another file with identical content is not a change.
	swapSymlink(t, v2Same, link)
	if w.Changed() {
		t.Fatal("identical content across symlink swap reported changed")
	}

	// Swapping symlink to different content of the same length and mtime IS a change, once.
	swapSymlink(t, v2, link)
	if !w.Changed() {
		t.Fatal("symlink swap to different content not detected")
	}
	if w.Changed() {
		t.Fatal("same changed content reported changed twice")
	}

	// Removing the file counts as a change, and recreating it counts again.
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if !w.Changed() {
		t.Fatal("removal not detected")
	}
	if w.Changed() {
		t.Fatal("missing file reported changed twice")
	}
	if err := os.WriteFile(link, []byte("[machine.ccc]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !w.Changed() {
		t.Fatal("recreation not detected")
	}

	// Empty path and nil watcher never report a change.
	if NewFileWatch("").Changed() {
		t.Error("empty path reported changed")
	}
	var nilWatch *FileWatch
	if nilWatch.Changed() {
		t.Error("nil watcher reported changed")
	}
}

func TestFileWatchStartsMissingThenAppears(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "worklog.toml")
	w := NewFileWatch(path)
	if w.Changed() {
		t.Fatal("still missing reported changed")
	}
	if err := os.WriteFile(path, []byte("[vault]\nrepo = \"/v\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !w.Changed() {
		t.Fatal("file creation not detected")
	}
	if w.Changed() {
		t.Fatal("unchanged after creation reported changed")
	}
}

func TestProgramWatchDetectsSymlinkAndReplacement(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	bin1 := filepath.Join(dir, "bin1")
	bin2 := filepath.Join(dir, "bin2")
	link := filepath.Join(dir, "worklog")

	if err := os.WriteFile(bin1, []byte("v1"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bin2, []byte("v2"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(bin1, link); err != nil {
		t.Fatal(err)
	}

	w := NewProgramWatch(link)
	if w.Changed() {
		t.Fatal("unchanged symlink reported changed")
	}

	// Swapping the symlink to a new target reports changed.
	swapSymlink(t, bin2, link)
	if !w.Changed() {
		t.Fatal("symlink swap not detected")
	}

	// Swapping back to the original target clears it.
	swapSymlink(t, bin1, link)
	if w.Changed() {
		t.Fatal("reverted symlink still reported changed")
	}

	// Transient removal does not falsely report a new version.
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if w.Changed() {
		t.Fatal("missing path reported changed")
	}

	// Regular file replaced atomically or overwritten in place.
	direct := filepath.Join(dir, "direct")
	if err := os.WriteFile(direct, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	dw := NewProgramWatch(direct)
	if dw.Changed() {
		t.Fatal("unchanged direct file reported changed")
	}
	// In-place overwrite with different size.
	if err := os.WriteFile(direct, []byte("newer"), 0o755); err != nil {
		t.Fatal(err)
	}
	if !dw.Changed() {
		t.Fatal("in-place overwrite not detected")
	}

	// Atomic rename replacement (new inode, same size & mtime).
	direct2 := filepath.Join(dir, "direct2")
	sameTime := time.Unix(100, 0)
	if err := os.WriteFile(direct2, []byte("aaa"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(direct2, sameTime, sameTime); err != nil {
		t.Fatal(err)
	}
	dw2 := NewProgramWatch(direct2)
	tmp := filepath.Join(dir, "direct2.new")
	if err := os.WriteFile(tmp, []byte("bbb"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(tmp, sameTime, sameTime); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, direct2); err != nil {
		t.Fatal(err)
	}
	if !dw2.Changed() {
		t.Fatal("atomic replace not detected")
	}

	// Empty, nil, or absent-at-startup watcher never reports changed.
	if NewProgramWatch("").Changed() {
		t.Error("empty path reported changed")
	}
	if NewProgramWatch(filepath.Join(dir, "absent")).Changed() {
		t.Error("absent-at-startup path reported changed")
	}
	var nilWatch *ProgramWatch
	if nilWatch.Changed() {
		t.Error("nil watcher reported changed")
	}
}

func swapSymlink(t *testing.T, target, link string) {
	t.Helper()
	tmp := link + ".tmp"
	_ = os.Remove(tmp)
	if err := os.Symlink(target, tmp); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, link); err != nil {
		t.Fatal(err)
	}
}

func TestConfigWatchUsesLoadDigestAndRequireFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "worklog.toml")

	// Missing default file: Load succeeds with FileLoaded() == false, RequireFile rejects it.
	absent, err := Load(Options{Home: dir, DefaultPath: path, NoCheckouts: true})
	if err != nil {
		t.Fatalf("missing default load: %v", err)
	}
	if absent.FileLoaded() {
		t.Fatal("FileLoaded() = true for absent default file")
	}
	if _, err := Load(Options{Home: dir, DefaultPath: path, RequireFile: true, NoCheckouts: true}); err == nil {
		t.Fatal("RequireFile allowed missing DefaultPath")
	}

	// Write v1, load it, then swap to v2 BEFORE calling cfg.Watch(): Watch must detect v2 on the
	// very first check because its baseline is the digest Load read.
	if err := os.WriteFile(path, []byte("[machine.one]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg1, err := Load(Options{Home: dir, DefaultPath: path, NoCheckouts: true})
	if err != nil {
		t.Fatal(err)
	}
	if !cfg1.FileLoaded() {
		t.Fatal("FileLoaded() = false for existing file")
	}
	if err := os.WriteFile(path, []byte("[machine.two]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	w := cfg1.Watch()
	if !w.Changed() {
		t.Fatal("Watch missed change that happened after Load")
	}

	// Sync to cfg2 (which read v2) after file moved to v3: next Changed() must catch v3.
	cfg2, err := Load(Options{Home: dir, DefaultPath: path, NoCheckouts: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("[machine.three]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	w.Sync(cfg2)
	if !w.Changed() {
		t.Fatal("Sync missed change that happened after cfg2 Load")
	}
}
