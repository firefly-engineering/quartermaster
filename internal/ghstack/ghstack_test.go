package ghstack

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
)

// Stack on a 422 adds to the open stack holding the bottom PR only what lies above it, and
// refuses a stack that is not a prefix of the chain.
func TestStackAlreadyStacked(t *testing.T) {
	t.Parallel()
	const list = `[{"number":5,"open":false,"pull_requests":[{"number":1},{"number":9}]},` +
		`{"number":6,"open":true,"pull_requests":[{"number":1},{"number":2}]}]`
	for _, tc := range []struct {
		name    string
		numbers []int
		add     string // the add call's arguments, "" for none
		err     string
	}{
		{"grows", []int{1, 2, 3, 4}, "api --method POST repos/o/r/stacks/6/add -F pull_requests[]=3 -F pull_requests[]=4", ""},
		{"unchanged", []int{1, 2}, "", ""},
		{"shrinks", []int{1}, "", "not a prefix"},
		{"diverges", []int{1, 3, 2}, "", "not a prefix"},
		{"bottom unstacked", []int{7, 2}, "", "no open stack holds #7"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var adds []string
			g := New(func(_ context.Context, args ...string) ([]byte, error) {
				switch call := strings.Join(args, " "); {
				case strings.HasPrefix(call, "api --method POST repos/o/r/stacks -F"):
					return nil, errors.New("Pull requests are already part of a stack (HTTP 422)")
				case call == "api --paginate repos/o/r/stacks?per_page=100":
					return []byte(list), nil
				default:
					adds = append(adds, call)
					return []byte(`{}`), nil
				}
			})
			err := g.Stack(t.Context(), "o/r", tc.numbers)
			if tc.err == "" && err != nil || tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err)) {
				t.Errorf("err %v, want %q", err, tc.err)
			}
			var want []string
			if tc.add != "" {
				want = []string{tc.add}
			}
			if !slices.Equal(adds, want) {
				t.Errorf("calls %q, want %q", adds, want)
			}
		})
	}
}
