package config

import (
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
	"github.com/firefly-engineering/quartermaster/docs"
	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/text"
)

// TestRitualExamplesLoad loads every TOML block of docs/rituals.md through Load, one at a time
// and all together, so the curated examples stay valid config and can be pasted side by side.
func TestRitualExamplesLoad(t *testing.T) {
	t.Parallel()
	src, err := docs.Rituals.ReadFile("rituals.md")
	if err != nil {
		t.Fatal(err)
	}
	blocks := tomlBlocks(src)
	if len(blocks) == 0 {
		t.Fatal("docs/rituals.md has no toml block")
	}
	for i, block := range blocks {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			t.Parallel()
			if _, err := Load(Options{Home: home, Config: write(t, harnessesFor(t, block)+block)}); err != nil {
				t.Errorf("block %d: %v\n%s", i, err, block)
			}
		})
	}
	all := strings.Join(blocks, "\n")
	cfg, err := Load(Options{Home: home, Config: write(t, harnessesFor(t, all)+all)})
	if err != nil {
		t.Fatalf("all blocks together: %v", err)
	}
	var names []string
	for _, r := range cfg.Rituals {
		names = append(names, r.Name)
	}
	if want := []string{"claude-login", "antigravity-login", "gcloud", "gcloud-adc"}; !reflect.DeepEqual(names, want) {
		t.Errorf("rituals = %v, want %v", names, want)
	}
}

// tomlBlocks returns the content of every fenced code block whose info string is toml.
func tomlBlocks(src []byte) []string {
	doc := goldmark.New().Parser().Parse(text.NewReader(src))
	var blocks []string
	_ = ast.Walk(doc, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if b, ok := n.(*ast.FencedCodeBlock); ok && entering && string(b.Language(src)) == "toml" {
			var sb strings.Builder
			lines := b.Lines()
			for i := range lines.Len() {
				seg := lines.At(i)
				sb.Write(seg.Value(src))
			}
			blocks = append(blocks, sb.String())
		}
		return ast.WalkContinue, nil
	})
	return blocks
}

// harnessesFor declares the default harness, which the built-in model's channel names, and every harness a
// ritual's harness: scope in body names, each of the kind of its name: a file's [harness]
// replaces the built-in table whole.
func harnessesFor(t *testing.T, body string) string {
	t.Helper()
	var file struct {
		Rituals []Ritual `toml:"rituals"`
	}
	if _, err := toml.Decode(body, &file); err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{Defaults().Models[0].Channels[0].Harness: true}
	for _, r := range file.Rituals {
		if kind, target := r.ScopeParts(); kind == ScopeHarness {
			names[target] = true
		}
	}
	var sb strings.Builder
	for _, name := range slices.Sorted(maps.Keys(names)) {
		fmt.Fprintf(&sb, "[harness.%s]\nkind = %q\n\n", name, name)
	}
	return sb.String()
}
