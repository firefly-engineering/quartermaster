package run

import (
	"context"
	"fmt"
	"path"
	"path/filepath"
	"strings"

	"github.com/firefly-engineering/quartermaster/worklog/internal/dispatch"
)

// maxLinks is how many symlinks in trunk's tree a design document is followed through.
const maxLinks = 5

// trunkDocs reads the files at paths, files or directories, as the commit base, trunk's head, has
// them in the git directory gitDir: never from the run's commits or its checkout. A path trunk
// lacks is left out; a symlink is read as the file or directory of the tree it names, and left
// out when it names none.
func (d under) trunkDocs(ctx context.Context, gitDir, base string, paths []string) ([]dispatch.Doc, error) {
	var docs []dispatch.Doc
	seen := map[string]bool{}
	// read adds what the tree has at `at`, under the name `as`, the path it was asked for.
	var read func(at, as string, links int) error
	read = func(at, as string, links int) error {
		b, err := d.Git(ctx, "--git-dir", gitDir, "ls-tree", "-r", "-z", "--full-tree", base, "--", at)
		if err != nil {
			return fmt.Errorf("listing trunk's design documents: %w", err)
		}
		for _, line := range strings.Split(string(b), "\x00") {
			meta, p, ok := strings.Cut(line, "\t")
			f := strings.Fields(meta)
			if !ok || len(f) != 3 || f[1] != "blob" {
				continue
			}
			name := as + strings.TrimPrefix(p, at)
			if seen[name] {
				continue // two configured paths hold it
			}
			data, err := d.Git(ctx, "--git-dir", gitDir, "cat-file", "blob", f[2])
			if err != nil {
				return fmt.Errorf("reading trunk's %s: %w", p, err)
			}
			if f[0] != "120000" {
				seen[name] = true
				docs = append(docs, dispatch.Doc{Path: name, Data: data})
				continue
			}
			target := path.Join(path.Dir(p), string(data))
			if links < maxLinks && !path.IsAbs(string(data)) && filepath.IsLocal(target) && target != "." {
				if err := read(target, name, links+1); err != nil {
					return err
				}
			}
		}
		return nil
	}
	for _, p := range paths {
		p = strings.TrimSuffix(p, "/")
		if err := read(p, p, 0); err != nil {
			return nil, err
		}
	}
	return docs, nil
}
