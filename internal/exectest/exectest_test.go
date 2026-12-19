package exectest_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"

	"github.com/firefly-engineering/quartermaster/internal/exectest"
)

// TestWriteThenRunUnderForks writes and runs fakes while other goroutines fork continuously,
// the situation that made a fresh fake fail to exec with "text file busy" on Linux.
func TestWriteThenRunUnderForks(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	stop := make(chan struct{})
	var forkers sync.WaitGroup
	for range 4 {
		forkers.Add(1)
		go func() {
			defer forkers.Done()
			for {
				select {
				case <-stop:
					return
				default:
					_ = exec.Command("true").Run()
				}
			}
		}()
	}
	defer func() { close(stop); forkers.Wait() }()
	for i := range 200 {
		p := filepath.Join(dir, "fake"+string(rune('a'+i%26))+string(rune('a'+i/26)))
		if err := exectest.WriteScript(p, "exit 0\n"); err != nil {
			t.Fatal(err)
		}
		if err := exec.Command(p).Run(); err != nil {
			t.Fatalf("run %d: %v", i, err)
		}
	}
	if fi, err := os.Stat(filepath.Join(dir, "fakeaa")); err != nil || fi.Mode().Perm() != 0o755 {
		t.Fatalf("mode = %v, %v", fi, err)
	}
}
