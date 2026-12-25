package refresh

import (
	"errors"

	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
)

// applyFollowups records what the retries did.
func (p Plan) applyFollowups(tx *record.Tx) (applied []Applied, skipped []Skipped, err error) {
	for _, op := range p.followed {
		r, err := op.Apply(tx)
		if errors.Is(err, record.ErrNotFound) {
			skipped = append(skipped, Skipped{Item: op.ID, Reason: "it is gone since refresh read it"})
			continue
		}
		if err != nil {
			return applied, skipped, err
		}
		applied = append(applied, Applied{Item: r.ID, From: r.State.String(), To: r.State.String(), Followups: op.Filed})
	}
	return applied, skipped, nil
}
