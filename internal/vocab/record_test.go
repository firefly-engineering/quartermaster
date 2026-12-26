package vocab

import (
	"embed"
	"go/parser"
	"go/token"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// Every (kind, state) pair: whether the record claims its issue, and who may reopen it.
func TestClaimedAndReopenable(t *testing.T) {
	t.Parallel()
	all := []Requester{ByDeveloper, ByBosun, ByClaim, ByRefresh, ByRituals}
	dev := []Requester{ByDeveloper}
	type pair struct {
		kind  Kind
		state string
	}
	reopens := map[pair][]Requester{
		{"", Done}:              {ByDeveloper, ByBosun}, // a record that says no kind is an issue's
		{"", Dropped}:           dev,
		{KindIssue, Done}:       {ByDeveloper, ByBosun},
		{KindIssue, Dropped}:    dev,
		{KindBatch, Done}:       dev,
		{KindBatch, Dropped}:    dev,
		{KindDecision, Done}:    dev,
		{KindDecision, Dropped}: dev,
		{KindTriage, Done}:      {ByDeveloper, ByBosun, ByClaim, ByRefresh},
		{KindTriage, Dropped}:   dev,
		{KindRitual, Done}:      {ByDeveloper, ByRituals},
		{KindRitual, Dropped}:   dev,
		{KindEvent, Done}:       dev,
		{KindEvent, Dropped}:    dev,
		{KindSend, Done}:        dev,
		{KindSend, Dropped}:     dev,
		// a manual action, and a kind nobody knows: none
	}
	claims := map[string]bool{Todo: false, InProgress: true, InReview: true, Waiting: true, Done: true, Dropped: true}
	for _, kind := range append(Kinds(), "", "bogus") {
		for state, claimed := range claims {
			r := Record{ID: "x", Kind: kind, State: state}
			if got := r.Claimed(); got != claimed {
				t.Errorf("%s %q: claimed %v, want %v", state, kind, got, claimed)
			}
			for _, by := range append(all, "nobody") {
				want := slices.Contains(reopens[pair{kind, state}], by)
				if got := r.Reopenable(by); got != want {
					t.Errorf("%s %q by %s: reopenable %v, want %v", state, kind, by, got, want)
				}
				ticked := r
				ticked.Done = true
				if ticked.Reopenable(by) {
					t.Errorf("%s %q with its box ticked, by %s: reopenable", state, kind, by)
				}
			}
		}
	}
	// A triage that waits because its agent is gone is the developer's to reopen.
	for _, phase := range append(Phases(), "") {
		gone := phase == PhaseStalled || phase == PhaseExited || phase == PhaseRefusedReport
		for _, by := range all {
			if got := (Record{Kind: KindTriage, State: Waiting, Phase: phase}).Reopenable(by); got != (gone && by == ByDeveloper) {
				t.Errorf("WAITING triage in phase %q by %s: reopenable %v", phase, by, got)
			}
			if (Record{Kind: KindIssue, State: Waiting, Phase: phase}).Reopenable(by) {
				t.Errorf("WAITING issue in phase %q by %s: reopenable", phase, by)
			}
		}
	}
}

// Embedded, so that the test cache is not keyed by the checkout.
//
//go:embed *.go
var sources embed.FS

func TestImportsNeitherTool(t *testing.T) {
	t.Parallel()
	const module = "github.com/firefly-engineering/quartermaster/"
	files, err := sources.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		src, err := sources.ReadFile(f.Name())
		if err != nil {
			t.Fatal(err)
		}
		parsed, err := parser.ParseFile(token.NewFileSet(), f.Name(), src, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		for _, im := range parsed.Imports {
			path, err := strconv.Unquote(im.Path.Value)
			if err != nil {
				t.Fatal(err)
			}
			if strings.HasPrefix(path, module+"worklog/") || strings.HasPrefix(path, module+"bosun/") {
				t.Errorf("%s imports %s", f.Name(), path)
			}
		}
	}
}
