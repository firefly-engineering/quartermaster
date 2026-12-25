package engine

import (
	"os"
	"strconv"
	"testing"
)

// A commit whose signature lost the agent is tried once more, and no more than once.
func TestMutateRetriesALostSigningAgent(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		failures int
		fails    bool
	}{
		"then signs": {failures: 1},
		"twice":      {failures: 2, fails: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			// failingJJ fails whatever its body does not exit 0 for: each call leaves $0.<n>,
			// and the first c.failures lose the agent.
			v := failingJJ(t, `n=0
while [ -e "$0.$n" ]; do n=$((n+1)); done
: > "$0.$n"
[ $n -ge `+strconv.Itoa(c.failures)+` ] && exit 0
echo 'Signing error' >&2
echo "Couldn't sign message (signer): communication with agent failed" >&2`)
			res, err := v.Mutate(t.Context(), date, "item_transition", tick("renew"))
			if (err != nil) != c.fails || res.Committed == c.fails {
				t.Fatalf("committed %v, %v", res.Committed, err)
			}
			if _, err := os.Stat(v.jjBin + ".1"); err != nil {
				t.Error("no second try")
			}
			if _, err := os.Stat(v.jjBin + ".2"); err == nil {
				t.Error("a third try")
			}
		})
	}
}
