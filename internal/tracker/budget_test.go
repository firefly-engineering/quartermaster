package tracker

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

const rateLimitJSON = `{"resources":{
 "core":{"limit":5000,"remaining":499,"reset":1800000000},
 "graphql":{"limit":5000,"remaining":500,"reset":1800000100},
 "search":{"limit":30,"remaining":2,"reset":1800000200},
 "other":{"limit":1,"remaining":0,"reset":1}}}`

func TestReadBudgets(t *testing.T) {
	var got []string
	bs, err := ReadBudgets(t.Context(), func(_ context.Context, args ...string) ([]byte, error) {
		got = args
		return []byte(rateLimitJSON), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(got, " ") != "api rate_limit" {
		t.Errorf("gh ran %v, want api rate_limit", got)
	}
	if b := bs[Core]; b.Limit != 5000 || b.Remaining != 499 || !b.Reset.Equal(time.Unix(1800000000, 0)) {
		t.Errorf("core = %+v", b)
	}
	if _, ok := bs["other"]; ok {
		t.Error("an unmetered-by-us resource was kept")
	}
}

func TestReadBudgetsErrors(t *testing.T) {
	for name, run := range map[string]Runner{
		"nil":      nil,
		"fails":    func(context.Context, ...string) ([]byte, error) { return nil, errors.New("boom") },
		"not json": func(context.Context, ...string) ([]byte, error) { return []byte("x"), nil },
		"empty":    func(context.Context, ...string) ([]byte, error) { return []byte(`{"resources":{}}`), nil },
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := ReadBudgets(t.Context(), run); err == nil {
				t.Fatal("no error")
			}
		})
	}
}

func TestBudgetsLow(t *testing.T) {
	bs, _ := ReadBudgets(t.Context(), func(context.Context, ...string) ([]byte, error) { return []byte(rateLimitJSON), nil })
	for _, tc := range []struct {
		name    string
		percent int
		rs      []Resource
		want    []Resource
	}{
		{"under the floor", 10, []Resource{Core, GraphQL, Search}, []Resource{Core, Search}},
		{"exactly the floor is not low", 10, []Resource{GraphQL}, nil},
		{"floor off", 0, []Resource{Core, GraphQL, Search}, nil},
		{"unnamed resource", 10, []Resource{"nothing"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got []Resource
			for _, l := range bs.Low(tc.percent, tc.rs...) {
				got = append(got, l.Resource)
			}
			if strings.Join(resStrings(got), ",") != strings.Join(resStrings(tc.want), ",") {
				t.Errorf("low = %v, want %v", got, tc.want)
			}
		})
	}
	lows := bs.Low(10, Core, Search)
	if got := Reset(lows); !got.Equal(time.Unix(1800000200, 0)) {
		t.Errorf("Reset = %v, want the latest", got)
	}
	if d := Describe(lows); !strings.Contains(d, "core 499/5000 left") || !strings.Contains(d, "search 2/30 left") {
		t.Errorf("Describe = %q", d)
	}
}

func resStrings(rs []Resource) []string {
	out := make([]string, len(rs))
	for i, r := range rs {
		out[i] = string(r)
	}
	return out
}
