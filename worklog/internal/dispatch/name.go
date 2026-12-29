package dispatch

import (
	"path/filepath"
	"strings"

	"github.com/firefly-engineering/quartermaster/internal/vocab"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
	"github.com/firefly-engineering/quartermaster/worklog/internal/send"
)

// wsPrefix starts the name of a fresh dispatch's workspace for issue N: issue-<N>. A batch's
// workspace is named after its item id, which never starts with it.
const wsPrefix = vocab.IssueBranchPrefix

// reworkSuffix ends the name of the second checkout of a record, a rework's (ADR 0029).
const reworkSuffix = vocab.ReworkCheckoutSuffix

// agentSuffix ends the agent names of the checkout called wsName, a rework's as the first's.
func agentSuffix(wsName string) string {
	return strings.TrimPrefix(strings.TrimSuffix(wsName, reworkSuffix), wsPrefix)
}

// IsFreshAgent reports whether name is one a fresh dispatch gives the agent it starts in
// workspace ws, whatever its counter: `<repo>-<N>` in `<workspace_root>/<owner>/<repo>/issue-<N>`,
// or a batch's `<repo>-<item-id>` in `<workspace_root>/<owner>/<repo>/<item-id>`. An agent
// renamed since, or a session's, is not.
func IsFreshAgent(name, ws string) bool {
	_, repo, wsName := SplitCheckout(ws)
	return send.IsAgentName(name, repo, agentSuffix(wsName))
}

// checkoutPath is the path of a fresh dispatch's checkout named name, of repo, owner/repo:
// `<root>/<owner>/<repo>/<name>`. SplitCheckout takes it apart.
func checkoutPath(root, repo, name string) string {
	owner, repo, _ := strings.Cut(repo, "/")
	return filepath.Join(root, owner, repo, name)
}

// SplitCheckout is the owner, repo and name of ws, a fresh dispatch's checkout,
// `<workspace_root>/<owner>/<repo>/<name>`.
func SplitCheckout(ws string) (owner, repo, name string) {
	dir := filepath.Dir(ws)
	return filepath.Base(filepath.Dir(dir)), filepath.Base(dir), filepath.Base(ws)
}

// PlacedOf is ws, the checkout of r's run or its spare one, with the environment and the machine r records for it.
func PlacedOf(r *record.Record, ws string) environment.Placed {
	return environment.Placed{Checkout: CheckoutAt(ws), Claimed: r.EnvironmentOf(ws), Machine: r.Machine}
}

// CheckoutsOf are the checkouts that r accounts for: its run's, its spare one, and the one that a rework
// of its run makes, which r names only once the rework's agent has started.
func CheckoutsOf(r *record.Record) []environment.Checkout {
	var out []environment.Checkout
	for _, ws := range []string{r.WS, r.SpareWS} {
		if ws == "" {
			continue
		}
		out = append(out, CheckoutAt(ws))
		if !strings.HasSuffix(ws, reworkSuffix) {
			out = append(out, CheckoutAt(ws+reworkSuffix))
		}
	}
	return out
}

// CheckoutAt is ws, a fresh dispatch's checkout, as its environment knows it.
func CheckoutAt(ws string) environment.Checkout {
	owner, repo, name := SplitCheckout(ws)
	return environment.Checkout{Repo: owner + "/" + repo, Name: name, Path: ws}
}
