package quartermaster_test

import (
	"bytes"
	"embed"
	"fmt"
	"go/parser"
	"go/token"
	"io/fs"
	"path"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"unicode/utf8"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	east "github.com/yuin/goldmark/extension/ast"
	"github.com/yuin/goldmark/text"
)

const (
	layoutHeading    = "Layout"
	maxLayoutRowSize = 160
)

var packageRoots = []string{"bosun", "internal", "worklog"}

// Embedded, not read from disk: a file a test opens by a relative path keys Go's test cache by
// its path in the checkout, so every fresh jj workspace would re-run this package (#344).
//
//go:embed AGENTS.md
var agentsMD []byte

//go:embed bosun worklog internal skills readme.go docs/embed.go docs/examples nix .claude-plugin/plugin.json
var repoFS embed.FS

func TestAgentsLayout(t *testing.T) {
	t.Parallel()
	if errs := checkLayout(agentsMD, repoFS); len(errs) > 0 {
		for _, msg := range errs {
			t.Error(msg)
		}
	}
}

func TestCheckLayout(t *testing.T) {
	t.Parallel()

	baseFS := func() fstest.MapFS {
		return fstest.MapFS{
			"bosun/cmd/bosun/main.go":       {Data: []byte("// Command bosun runs passes.\npackage main\n")},
			"bosun/internal/tick/tick.go":   {Data: []byte("// Package tick runs one tick.\npackage tick\n")},
			"internal/glob/glob.go":         {Data: []byte("// Package glob matches paths.\npackage glob\n")},
			"worklog/cmd/worklog/main.go":   {Data: []byte("// Command worklog runs the worklog.\npackage main\n")},
			"worklog/internal/note/note.go": {Data: []byte("// Package note parses notes.\npackage note\n")},
			"nix/package.nix":               {Data: []byte("{}\n")},
		}
	}

	validMD := []byte(`# AGENTS.md

## Layout

Read the details with ` + "`go doc ./<path>`" + `.

| Path | Holds |
|---|---|
| ` + "`bosun/cmd/bosun/`" + ` | bosun binary entry point |
| ` + "`bosun/internal/tick/`" + ` | one full bosun tick |
| ` + "`internal/glob/`" + ` | path glob matching |
| ` + "`worklog/cmd/worklog/`" + ` | worklog binary entry point |
| ` + "`worklog/internal/note/`" + ` | daily note parser |
| ` + "`nix/`" + ` | nix packaging and modules |

## Development
`)

	t.Run("valid", func(t *testing.T) {
		t.Parallel()
		if errs := checkLayout(validMD, baseFS()); len(errs) > 0 {
			t.Fatalf("unexpected errors: %v", errs)
		}
	})

	t.Run("row_at_limit_passes_and_over_limit_fails", func(t *testing.T) {
		t.Parallel()
		prefix := "| `internal/glob/` | "
		suffix := " |"
		exactLen := maxLayoutRowSize - utf8.RuneCountInString(prefix) - utf8.RuneCountInString(suffix)
		atLimit := bytes.Replace(validMD,
			[]byte("| `internal/glob/` | path glob matching |"),
			[]byte(prefix+strings.Repeat("a", exactLen)+suffix), 1)
		if errs := checkLayout(atLimit, baseFS()); len(errs) > 0 {
			t.Fatalf("row at exact limit %d failed: %v", maxLayoutRowSize, errs)
		}

		overLimit := bytes.Replace(validMD,
			[]byte("| `internal/glob/` | path glob matching |"),
			[]byte(prefix+strings.Repeat("a", exactLen+1)+suffix), 1)
		assertHasError(t, checkLayout(overLimit, baseFS()), "internal/glob/", "exceeds")
	})

	t.Run("missing_path_fails", func(t *testing.T) {
		t.Parallel()
		md := bytes.Replace(validMD,
			[]byte("| `nix/` | nix packaging and modules |"),
			[]byte("| `nix/` | nix packaging and modules |\n| `ghost/pkg/` | does not exist |"), 1)
		assertHasError(t, checkLayout(md, baseFS()), "ghost/pkg/", "does not exist", "not embedded")
	})

	t.Run("duplicated_row_fails", func(t *testing.T) {
		t.Parallel()
		md := bytes.Replace(validMD,
			[]byte("| `nix/` | nix packaging and modules |"),
			[]byte("| `nix/` | nix packaging and modules |\n| `nix` | duplicate entry |"), 1)
		assertHasError(t, checkLayout(md, baseFS()), "nix", "duplicated")
	})

	t.Run("empty_holds_cell_fails", func(t *testing.T) {
		t.Parallel()
		md := bytes.Replace(validMD,
			[]byte("| `nix/` | nix packaging and modules |"),
			[]byte("| `nix/` |  |"), 1)
		assertHasError(t, checkLayout(md, baseFS()), "nix/", "empty Holds cell")
	})

	t.Run("trailing_slash_on_file_fails", func(t *testing.T) {
		t.Parallel()
		md := bytes.Replace(validMD,
			[]byte("| `nix/` | nix packaging and modules |"),
			[]byte("| `nix/` | nix packaging and modules |\n| `nix/package.nix/` | nix package file |"), 1)
		assertHasError(t, checkLayout(md, baseFS()), "nix/package.nix/", "not a directory")
	})

	t.Run("no_layout_table_fails", func(t *testing.T) {
		t.Parallel()
		md := []byte("# AGENTS.md\n\n## Layout\n\nNo table here.\n\n## Development\n")
		assertHasError(t, checkLayout(md, baseFS()), "no table under")
	})

	t.Run("missing_column_fails", func(t *testing.T) {
		t.Parallel()
		md := bytes.Replace(validMD, []byte("| Path | Holds |"), []byte("| Path | Description |"), 1)
		assertHasError(t, checkLayout(md, baseFS()), "Path and Holds columns")
	})

	t.Run("path_cell_not_one_code_span_fails", func(t *testing.T) {
		t.Parallel()
		plain := bytes.Replace(validMD, []byte("| `nix/` |"), []byte("| nix/ |"), 1)
		assertHasError(t, checkLayout(plain, baseFS()), "not one code span")

		two := bytes.Replace(validMD, []byte("| `nix/` |"), []byte("| `nix/` `extra` |"), 1)
		assertHasError(t, checkLayout(two, baseFS()), "not one code span")
	})

	t.Run("empty_table_fails", func(t *testing.T) {
		t.Parallel()
		md := []byte("# AGENTS.md\n\n## Layout\n\n| Path | Holds |\n|---|---|\n")
		assertHasError(t, checkLayout(md, baseFS()), "has no rows")
	})

	t.Run("new_package_without_row_fails", func(t *testing.T) {
		t.Parallel()
		fsys := baseFS()
		fsys["worklog/internal/fresh/fresh.go"] = &fstest.MapFile{
			Data: []byte("// Package fresh is a new package.\npackage fresh\n"),
		}
		assertHasError(t, checkLayout(validMD, fsys), "worklog/internal/fresh", "no row")
	})

	t.Run("package_without_doc_comment_fails", func(t *testing.T) {
		t.Parallel()
		fsys := baseFS()
		fsys["worklog/internal/note/note.go"] = &fstest.MapFile{
			Data: []byte("package note\n"),
		}
		assertHasError(t, checkLayout(validMD, fsys), "worklog/internal/note", "no package doc comment")
	})

	t.Run("new_package_without_row_and_without_doc_reports_both", func(t *testing.T) {
		t.Parallel()
		fsys := baseFS()
		fsys["bosun/internal/undoc/undoc.go"] = &fstest.MapFile{
			Data: []byte("package undoc\n"),
		}
		errs := checkLayout(validMD, fsys)
		assertHasError(t, errs, "bosun/internal/undoc", "no row")
		assertHasError(t, errs, "bosun/internal/undoc", "no package doc comment")
	})

	t.Run("missing_package_root_fails", func(t *testing.T) {
		t.Parallel()
		fsys := baseFS()
		delete(fsys, "bosun/cmd/bosun/main.go")
		delete(fsys, "bosun/internal/tick/tick.go")
		assertHasError(t, checkLayout(validMD, fsys), "bosun", "file does not exist")
	})
}

func assertHasError(t *testing.T, errs []string, parts ...string) {
	t.Helper()
	if !slices.ContainsFunc(errs, func(s string) bool {
		for _, p := range parts {
			if !strings.Contains(s, p) {
				return false
			}
		}
		return true
	}) {
		t.Fatalf("expected error containing %q, got %v", parts, errs)
	}
}

type layoutRow struct {
	rawPath string
	fsPath  string
	holds   string
	line    string
}

func checkLayout(src []byte, fsys fs.FS) []string {
	rows, err := parseLayoutTable(src)
	if err != nil {
		return []string{err.Error()}
	}
	var errs []string
	seen := make(map[string]bool, len(rows))
	for _, r := range rows {
		if n := utf8.RuneCountInString(r.line); n > maxLayoutRowSize {
			errs = append(errs, fmt.Sprintf("layout row %q is %d chars, exceeds limit %d", r.rawPath, n, maxLayoutRowSize))
		}
		if r.holds == "" {
			errs = append(errs, fmt.Sprintf("layout row %q has an empty Holds cell", r.rawPath))
		}
		if seen[r.fsPath] {
			errs = append(errs, fmt.Sprintf("layout row %q is duplicated", r.rawPath))
		}
		seen[r.fsPath] = true
		info, err := fs.Stat(fsys, r.fsPath)
		if err != nil {
			errs = append(errs, fmt.Sprintf("layout row %q does not exist (or is not embedded in layout_test.go)", r.rawPath))
			continue
		}
		if strings.HasSuffix(r.rawPath, "/") && !info.IsDir() {
			errs = append(errs, fmt.Sprintf("layout row %q ends with / but is not a directory", r.rawPath))
		}
	}

	pkgs, err := findPackages(fsys, packageRoots)
	if err != nil {
		return append(errs, err.Error())
	}
	for _, dir := range pkgs {
		if !seen[dir] {
			errs = append(errs, fmt.Sprintf("package %q has no row in AGENTS.md Layout table", dir))
		}
		hasDoc, err := hasPackageDoc(fsys, dir)
		if err != nil {
			errs = append(errs, fmt.Sprintf("package %q: %v", dir, err))
			continue
		}
		if !hasDoc {
			errs = append(errs, fmt.Sprintf("package %q has no package doc comment", dir))
		}
	}
	return errs
}

func parseLayoutTable(src []byte) ([]layoutRow, error) {
	doc := goldmark.New(goldmark.WithExtensions(extension.Table)).Parser().Parse(text.NewReader(src))
	in := false
	for n := doc.FirstChild(); n != nil; n = n.NextSibling() {
		if h, ok := n.(*ast.Heading); ok && h.Level <= 2 {
			if in {
				break
			}
			in = h.Level == 2 && nodeText(h, src) == layoutHeading
			continue
		}
		if tbl, ok := n.(*east.Table); ok && in {
			return tableRows(tbl, src)
		}
	}
	return nil, fmt.Errorf("no table under \"## %s\"", layoutHeading)
}

func tableRows(tbl *east.Table, src []byte) ([]layoutRow, error) {
	pathCol, holdsCol := -1, -1
	var rows []layoutRow
	for row := tbl.FirstChild(); row != nil; row = row.NextSibling() {
		switch row.Kind() {
		case east.KindTableHeader:
			i := 0
			for c := row.FirstChild(); c != nil; c, i = c.NextSibling(), i+1 {
				switch nodeText(c, src) {
				case "Path":
					pathCol = i
				case "Holds":
					holdsCol = i
				}
			}
			if pathCol < 0 || holdsCol < 0 {
				return nil, fmt.Errorf("layout table must have Path and Holds columns")
			}
		case east.KindTableRow:
			var rawPath, holds string
			i := 0
			for c := row.FirstChild(); c != nil; c, i = c.NextSibling(), i+1 {
				switch i {
				case pathCol:
					code, ok := c.FirstChild().(*ast.CodeSpan)
					if !ok || code.NextSibling() != nil || nodeText(code, src) == "" {
						return nil, fmt.Errorf("layout path cell %q is not one code span", nodeText(c, src))
					}
					rawPath = nodeText(code, src)
				case holdsCol:
					holds = nodeText(c, src)
				}
			}
			if rawPath == "" {
				return nil, fmt.Errorf("layout row is missing its Path cell")
			}
			line, ok := rowSourceLine(row, src)
			if !ok {
				return nil, fmt.Errorf("layout row %q has no source line", rawPath)
			}
			rows = append(rows, layoutRow{
				rawPath: rawPath,
				fsPath:  path.Clean(strings.TrimSuffix(rawPath, "/")),
				holds:   holds,
				line:    line,
			})
		}
	}
	if len(rows) == 0 {
		return nil, fmt.Errorf("layout table has no rows")
	}
	return rows, nil
}

func rowSourceLine(row ast.Node, src []byte) (string, bool) {
	offset := -1
	_ = ast.Walk(row, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if t, ok := n.(*ast.Text); ok && entering && offset < 0 {
			offset = t.Segment.Start
			return ast.WalkStop, nil
		}
		return ast.WalkContinue, nil
	})
	if offset < 0 || offset > len(src) {
		return "", false
	}
	start := bytes.LastIndexByte(src[:offset], '\n') + 1
	end := bytes.IndexByte(src[offset:], '\n')
	if end < 0 {
		end = len(src)
	} else {
		end += offset
	}
	return strings.TrimRight(string(src[start:end]), "\r"), true
}

func nodeText(n ast.Node, src []byte) string {
	var b strings.Builder
	_ = ast.Walk(n, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if t, ok := n.(*ast.Text); ok && entering {
			b.Write(t.Segment.Value(src))
		}
		return ast.WalkContinue, nil
	})
	return strings.TrimSpace(b.String())
}

func findPackages(fsys fs.FS, roots []string) ([]string, error) {
	pkgSet := make(map[string]bool)
	for _, root := range roots {
		err := fs.WalkDir(fsys, root, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				name := d.Name()
				if p != root && (name == "testdata" || strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_")) {
					return fs.SkipDir
				}
				return nil
			}
			if strings.HasSuffix(p, ".go") && !strings.HasSuffix(p, "_test.go") {
				pkgSet[path.Dir(p)] = true
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	pkgs := make([]string, 0, len(pkgSet))
	for dir := range pkgSet {
		pkgs = append(pkgs, dir)
	}
	slices.Sort(pkgs)
	return pkgs, nil
}

func hasPackageDoc(fsys fs.FS, dir string) (bool, error) {
	entries, err := fs.ReadDir(fsys, dir)
	if err != nil {
		return false, err
	}
	fset := token.NewFileSet()
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		full := path.Join(dir, name)
		data, err := fs.ReadFile(fsys, full)
		if err != nil {
			return false, err
		}
		file, err := parser.ParseFile(fset, full, data, parser.PackageClauseOnly|parser.ParseComments)
		if err != nil {
			return false, err
		}
		if file.Doc != nil && strings.TrimSpace(file.Doc.Text()) != "" {
			return true, nil
		}
	}
	return false, nil
}
