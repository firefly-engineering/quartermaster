package dispatch

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"uuid"

	"github.com/firefly-engineering/quartermaster/internal/quota"
	"github.com/firefly-engineering/quartermaster/internal/rex"
	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/worklog/internal/channel"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
	"github.com/firefly-engineering/quartermaster/worklog/internal/send"
)

// session is the agent session of a fresh dispatch's worker (spec §9.2): a claude one, under
// an id, or an antigravity one, which is the latest conversation of its checkout. The zero session
// is that of a harness of another kind, which has none.
type session struct {
	kind    string
	id      string // claude's session id; "" for antigravity, which takes none
	account string // on the record, it marks that the checkout has a session to resume
	resume  bool   // go on with the record's session; else start a new one
	why     string // why a record that had a worker gets a new session; "" otherwise
}

// newSession is the session of a fresh dispatch of rec on channel on into checkout ws, which
// existed already when reused: the record's, when the same harness, model and account go on in
// the same checkout, which is where the program finds it, else a new one.
func newSession(rec *record.Record, on channel.Resolved, ws string, reused bool) session {
	s := session{kind: on.Harness.Kind, account: on.Harness.AccountName()}
	var has bool
	switch s.kind {
	case quota.KindClaude:
		// The id is typed into a shell: only a uuid, as written here, is.
		_, err := uuid.Parse(rec.Session)
		has = err == nil
	case quota.KindAntigravity:
		has = rec.Account != ""
	default:
		return session{}
	}
	switch {
	case !has:
		s.why = "no session to resume"
	case rec.Harness != on.HarnessName:
		s.why = "the harness changed"
	case rec.Model != on.Model:
		s.why = "the model changed"
	case rec.Account != s.account:
		s.why = "the account changed"
	case rec.WS != ws:
		s.why = "the checkout changed"
	case !reused:
		s.why = "the checkout was recreated"
	default:
		s.resume = true
		if s.kind == quota.KindClaude {
			s.id = rec.Session
		}
		return s
	}
	if rec.WS == "" {
		s.why = "" // no fresh worker before this one
	}
	return s.start()
}

// start is s as a new session: claude's under a new id.
func (s session) start() session {
	s.resume = false
	if s.kind == quota.KindClaude {
		s.id = uuid.New().String()
	}
	return s
}

// lost is s once its resumed agent did not start: a new session in its place.
func (s session) lost() session {
	s.why = "the session could not be resumed"
	return s.start()
}

// argv is args followed by the flags that start or resume s.
func (s session) argv(args []string) []string {
	switch {
	case s.resume && s.kind == quota.KindAntigravity:
		return append(slices.Clip(args), "--continue")
	case s.id == "":
		return args
	case s.resume:
		return append(slices.Clip(args), "--resume", s.id)
	}
	return append(slices.Clip(args), "--session-id", s.id)
}

// summary is what the dispatch writes on the record it claims.
func (s session) summary() string {
	if s.why != "" {
		return "fresh agent: " + s.why
	}
	return freshSummary
}

// followUp is the prompt of a resumed session, which knows the work: the new instruction, after
// enough for an agent that has none of it, as antigravity starts one when it finds no conversation.
func (d Dispatcher) followUp(j job, instruction string) (string, error) {
	what, read, private := "", "", false
	if j.ref != nil {
		what, read, private = " ("+j.ref.String()+")", j.ref.URL(), j.ref.Beadwork()
	} else {
		members, err := d.store().List(record.InBatch(j.rec.ID))
		if err != nil {
			return "", fmt.Errorf("the members of %s: %w", j.rec.ID, err)
		}
		var urls []string
		for _, m := range members {
			if m.Ref != (tracker.Ref{}) {
				urls = append(urls, m.Ref.URL())
				private = private || m.Ref.Beadwork()
			}
		}
		read = strings.Join(urls, " ")
	}
	text := "The " + send.Item(j.rec.ID) + what + " is dispatched to you again: continue the earlier work in this checkout."
	if read != "" {
		text += " If that work is not in your context, read " + read + " first."
	}
	if private {
		text += " A private task's text never goes into a commit message or a pull request."
	}
	if instruction = strings.TrimSpace(instruction); instruction != "" {
		text += "\n\n" + instruction
	}
	return text, nil
}

// closePane closes the tab of pane, one gone already counting as closed.
func closePane(ctx context.Context, c rex.Client, pane string) error {
	p, err := c.PaneGet(ctx, pane)
	if err == nil {
		err = c.TabClose(ctx, p.Tab)
	}
	if code := rex.Code(err); code == rex.PaneNotFound || code == rex.TabNotFound {
		return nil
	}
	return err
}
