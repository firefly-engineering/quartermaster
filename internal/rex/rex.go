// Package rex drives Rex for send, refresh and dispatch: one method per call they make, and
// the types they share (ADR 0012). A workspace is a rex session, a tab a window, a pane a
// block.
//
// Every rex call on a block or a window needs its session, so a pane id is
// `<session_id>/<block_id>` and a tab id `<session_id>/<window_id>`.
//
// Most calls go through `rex api call <method> <json>`, which answers JSON, including
// `session.create` for a session with no initial windows. Sessions with a shell and windows are
// made with `rex new` and `rex window new`, which take a cwd and a label where the raw API wants
// a block layout. remote.go adds the client of another server ([Client.On]) and what a remote
// machine needs of it (`rex cp` and `rex run --wait`).
//
// Like every package but main, this one reads neither the environment nor the cwd: the caller
// gives the executable's path and its environment.
package rex

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/command"
)

// The codes Code gives a call on a pane, or a tab, that does not exist.
const (
	PaneNotFound = "pane_not_found"
	TabNotFound  = "tab_not_found"
)

// The statuses an agent reports: idle or done, its turn over; working, running a turn;
// blocked, waiting on an approval or a question.
const (
	Idle    = "idle"
	Done    = "done"
	Working = "working"
	Blocked = "blocked"
)

// MaxName is the longest agent name send and dispatch give, as its block's label. A name is
// [a-z][a-z0-9_-]{0,31}: a NameStart, then NameChars.
const MaxName = 32

// NameStart reports whether r may start an agent name: [a-z].
func NameStart(r rune) bool { return r >= 'a' && r <= 'z' }

// NameChar reports whether r may be in an agent name: [a-z0-9_-].
func NameChar(r rune) bool { return NameStart(r) || r >= '0' && r <= '9' || r == '_' || r == '-' }

// Agent is a pane running a program other than its shell (AgentList).
type Agent struct {
	Kind      string // the program in the pane's foreground, as claude or omp, or the agent a sandbox supervisor runs
	Name      string // its block's label: the name send or dispatch gave it, else the developer's
	Workspace string
	Tab       string
	Pane      string
	Cwd       string
	Status    string // what the program last reported; "" when it reported nothing
	Remote    bool   // runs behind an ssh: Cwd is where that was started, not the agent's
}

// IsBlocked reports whether the agent waits at a prompt, which attention lists and refresh keeps
// on its record.
func (a Agent) IsBlocked() bool { return a.Status == Blocked }

// Workspace is a session: its id, and its label.
type Workspace struct {
	ID    string
	Label string
}

// Pane is a block: its id, its session's and window's, and what runs in it.
type Pane struct {
	ID        string
	Workspace string
	Tab       string
	Cwd       string
	Kind      string // the agent in the pane, as Agent's Kind; "" for none
	Status    string
	Remote    bool // as Agent's
}

// Runner runs rex with args and returns its standard output. A run that exits non-zero
// returns an *ExitError. Tests stand in a fake for it.
type Runner func(ctx context.Context, args ...string) ([]byte, error)

// Client calls rex through Run. The zero Client reports rex as not found.
type Client struct {
	Run Runner
	// Tick is how often AgentStart looks for its program, and AgentPrompt for its prompt taken.
	// Zero is 250ms.
	Tick time.Duration
	// Patience and PromptPatience are how long AgentStart and AgentPrompt wait. Zero is 30s and
	// 15s.
	Patience, PromptPatience time.Duration
	// Settle is how long a program's idle or done report must stay unchanged before AgentStart
	// returns. Zero is 1s.
	Settle time.Duration
}

// New is a Client for the executable at path, run directly with no shell and with env as its
// whole environment. A path of "" is rex not found: the zero Client, which every call reports.
func New(path string, env []string) Client {
	if path == "" {
		return Client{}
	}
	return Client{Run: func(ctx context.Context, args ...string) ([]byte, error) {
		out, err := command.Run(ctx, path, "", env, args)
		if exit := (*command.ExitError)(nil); errors.As(err, &exit) {
			return nil, (*ExitError)(exit)
		}
		if err != nil {
			return nil, fmt.Errorf("rex: %w", err)
		}
		return out, nil
	}}
}

// ExitError is a rex call that exited non-zero, with what it wrote to standard error.
type ExitError command.ExitError

func (e *ExitError) Error() string { return "rex " + verb(e.Args) + ": " + e.Message() }

// Message is what rex wrote to standard error, else to standard output, trimmed.
func (e *ExitError) Message() string { return (*command.ExitError)(e).Message() }

// apiCode is the API error code in err, as not_found: rex's CLI ends a failed call's message with
// `(status=404 code=not_found)`. "" when err is not rex's or carries none.
//
// shortcut: rex is closed source, with no documented error shape on the CLI; read the token
// until it has one.
func apiCode(err error) string {
	var exit *ExitError
	if !errors.As(err, &exit) {
		return ""
	}
	msg := exit.Message()
	i := strings.LastIndex(msg, "code=")
	if i < 0 {
		return ""
	}
	c := msg[i+len("code="):]
	if end := strings.IndexAny(c, ") \n"); end >= 0 {
		c = c[:end]
	}
	return c
}

// Code is the not-found code in err, PaneNotFound or TabNotFound; "" when err is none of these.
func Code(err error) string {
	var nf *notFound
	if errors.As(err, &nf) {
		return nf.want
	}
	return ""
}

// Answered reports whether err is what a rex server answered a call with, and not a server that was not
// reached.
func Answered(err error) bool { return apiCode(err) != "" }

// notFound is err, a call on something that does not exist, which Code reads as want.
type notFound struct {
	err  error
	want string
}

func (e *notFound) Error() string { return e.err.Error() }
func (e *notFound) Unwrap() error { return e.err }

// gone wraps err in want when rex says its session or target does not exist.
func gone(err error, want string) error {
	if c := apiCode(err); c == "not_found" || c == "session_not_found" {
		return &notFound{err: err, want: want}
	}
	return err
}

// join and split build and read a pane or tab id: a session id, then a block or window id.
func join(session, id string) string { return session + "/" + id }

func split(id string) (session, local string, err error) {
	session, local, ok := strings.Cut(id, "/")
	if !ok || session == "" || local == "" {
		return "", "", fmt.Errorf("rex id %q: want <session_id>/<id>", id)
	}
	return session, local, nil
}

// block is one of session.list_blocks's blocks.
type block struct {
	ID     string `json:"block_id"`
	Label  string `json:"label"`
	Window string `json:"window_id"`
}

// proc is one process in a block's `process` method's answer.
type proc struct {
	PID  int    `json:"pid"`
	Name string `json:"name"`
	Cwd  string `json:"cwd"`
}

// WorkspaceList is `session.list`: each session's id and label.
func (c Client) WorkspaceList(ctx context.Context) ([]Workspace, error) {
	var r struct {
		Sessions []struct {
			ID    string `json:"session_id"`
			Label string `json:"label"`
		} `json:"sessions"`
	}
	if err := c.call(ctx, &r, "session.list", struct{}{}); err != nil {
		return nil, err
	}
	ws := make([]Workspace, len(r.Sessions))
	for i, s := range r.Sessions {
		ws[i] = Workspace{ID: s.ID, Label: s.Label}
	}
	return ws, nil
}

// PaneList is every block of every session, as panes.
func (c Client) PaneList(ctx context.Context) ([]Pane, error) {
	spaces, err := c.WorkspaceList(ctx)
	if err != nil {
		return nil, err
	}
	var panes []Pane
	for _, s := range spaces {
		blocks, err := c.blocks(ctx, s.ID)
		if err != nil {
			return nil, err
		}
		for _, b := range blocks {
			v, err := c.pane(ctx, s.ID, b)
			if err != nil {
				return nil, err
			}
			panes = append(panes, v.Pane)
		}
	}
	return panes, nil
}

// AgentList is every pane running a program other than its shell, named by its block's label.
func (c Client) AgentList(ctx context.Context) ([]Agent, error) {
	spaces, err := c.WorkspaceList(ctx)
	if err != nil {
		return nil, err
	}
	var agents []Agent
	for _, s := range spaces {
		blocks, err := c.blocks(ctx, s.ID)
		if err != nil {
			return nil, err
		}
		for _, b := range blocks {
			p, err := c.pane(ctx, s.ID, b)
			if err != nil {
				return nil, err
			}
			if p.Kind != "" {
				agents = append(agents, Agent{Kind: p.Kind, Name: p.Label, Workspace: p.Workspace, Tab: p.Tab, Pane: p.ID, Cwd: p.Cwd, Status: p.Status, Remote: p.Remote})
			}
		}
	}
	return agents, nil
}

// PaneGet is the pane id names. A pane, or a session, that does not exist is an error whose
// Code is PaneNotFound.
func (c Client) PaneGet(ctx context.Context, id string) (Pane, error) {
	s, b, err := split(id)
	if err != nil {
		return Pane{}, err
	}
	v, err := c.look(ctx, s, b)
	return v.Pane, err
}

// WorkspaceCreate is `rex new <label> -c <cwd>`: a session with one shell, started where rex starts
// one when cwd is "". It returns that shell's pane. rex new shows the session in no app.
func (c Client) WorkspaceCreate(ctx context.Context, cwd, label string) (Pane, error) {
	var r struct {
		Session string `json:"session_id"`
		Windows []struct {
			ID     string   `json:"window_id"`
			Blocks []string `json:"block_ids"`
		} `json:"initial_windows"`
	}
	args := []string{"new", label}
	if cwd != "" {
		args = append(args, "-c", cwd)
	}
	if err := c.json(ctx, &r, append(args, "--json")...); err != nil {
		return Pane{}, err
	}
	if r.Session == "" || len(r.Windows) == 0 || len(r.Windows[0].Blocks) == 0 {
		return Pane{}, errors.New("rex new: no block in its answer")
	}
	w := r.Windows[0]
	return Pane{ID: join(r.Session, w.Blocks[0]), Workspace: r.Session, Tab: join(r.Session, w.ID), Cwd: cwd}, nil
}

// WorkspaceCreateEmpty is `session.create` with no initial windows: a session labelled label that
// holds no window until one is added (TabCreate, TabRunIn). It shows the session in no app.
func (c Client) WorkspaceCreateEmpty(ctx context.Context, label string) (Workspace, error) {
	var r struct {
		Session string `json:"session_id"`
		Label   string `json:"label"`
	}
	args := struct {
		Label string `json:"label,omitempty"`
	}{Label: label}
	if err := c.call(ctx, &r, "session.create", args); err != nil {
		return Workspace{}, err
	}
	if r.Session == "" {
		return Workspace{}, errors.New("rex api call session.create: no session_id in its answer")
	}
	return Workspace{ID: r.Session, Label: cmp.Or(r.Label, label)}, nil
}

// TabCreate is `rex window new`, unfocused, in session workspace at cwd, or where rex starts a shell
// when cwd is "", labelled label. It returns the new window's shell pane.
func (c Client) TabCreate(ctx context.Context, workspace, cwd, label string) (string, error) {
	var r struct {
		Blocks []string `json:"block_ids"`
	}
	args := []string{"window", "new", "-s", workspace, label}
	if cwd != "" {
		args = append(args, "-c", cwd)
	}
	if err := c.json(ctx, &r, append(args, "--focus=false", "--json")...); err != nil {
		return "", err
	}
	if len(r.Blocks) == 0 {
		return "", errors.New("rex window new: no block in its answer")
	}
	return join(workspace, r.Blocks[0]), nil
}

// TabRun is `rex window new <label> -- <argv...>`: a tab in the developer's current session, the
// one rex selects when no -s is given, whose only program is argv, run directly with no shell
// line, in cwd when it is not "". The tab takes focus, as the developer asked for it, and stays
// open after argv exits (--keep-open), so its last output can be read. It returns the tab's pane
// when rex's answer names one, else "".
func (c Client) TabRun(ctx context.Context, cwd, label string, argv []string) (string, error) {
	return c.TabRunIn(ctx, "", cwd, label, argv)
}

// TabRunIn is TabRun in session workspace, which is the current session when "".
func (c Client) TabRunIn(ctx context.Context, workspace, cwd, label string, argv []string) (string, error) {
	return c.tabRun(ctx, workspace, cwd, label, argv, "--keep-open")
}

// TabRunOnce is TabRunIn for a tab that closes when argv exits: what argv has to say it says, or
// waits for the developer to have read, before it does.
func (c Client) TabRunOnce(ctx context.Context, workspace, cwd, label string, argv []string) (string, error) {
	return c.tabRun(ctx, workspace, cwd, label, argv)
}

func (c Client) tabRun(ctx context.Context, workspace, cwd, label string, argv []string, flags ...string) (string, error) {
	if len(argv) == 0 || argv[0] == "" {
		return "", errors.New("rex window new: no command to run")
	}
	args := append([]string{"window", "new"}, append(flags, "--json")...)
	if workspace != "" {
		args = append(args, "-s", workspace)
	}
	if cwd != "" {
		args = append(args, "-c", cwd)
	}
	args = append(args, label, "--")
	var r struct {
		Session string   `json:"session_id"`
		Blocks  []string `json:"block_ids"`
	}
	if err := c.json(ctx, &r, append(args, argv...)...); err != nil {
		return "", err
	}
	if r.Session == "" || len(r.Blocks) == 0 {
		return "", nil
	}
	return join(r.Session, r.Blocks[0]), nil
}

// TabClose is `session.close_window`: it closes the window and every block in it. A window
// already gone is an error whose Code is TabNotFound.
func (c Client) TabClose(ctx context.Context, id string) error {
	s, w, err := split(id)
	if err != nil {
		return err
	}
	err = c.call(ctx, nil, "session.close_window", map[string]string{"session_id": s, "window_id": w})
	return gone(err, TabNotFound)
}

// PaneClose is `block.close`: it closes the pane, which ends what runs in it, and its tab when it was the
// last one there. A pane already gone is an error whose Code is PaneNotFound.
func (c Client) PaneClose(ctx context.Context, id string) error {
	s, b, err := split(id)
	if err != nil {
		return err
	}
	err = c.call(ctx, nil, "block.close", map[string]string{"session_id": s, "block_id": b})
	return gone(err, PaneNotFound)
}

// PaneRename is `session.set_block_label`: it sets the label of pane id, by which PaneLabelled finds
// it. A pane that does not exist is an error whose Code is PaneNotFound.
func (c Client) PaneRename(ctx context.Context, id, label string) error {
	s, b, err := split(id)
	if err != nil {
		return err
	}
	return gone(c.setBlockLabel(ctx, s, b, label), PaneNotFound)
}

func (c Client) setBlockLabel(ctx context.Context, session, blk, label string) error {
	return c.call(ctx, nil, "session.set_block_label", map[string]string{"session_id": session, "block_id": blk, "label": label})
}

// PaneLabelled is the first pane labelled label in a tab of session workspace, "" when there is none.
// A session that does not exist is an error whose Code is PaneNotFound.
func (c Client) PaneLabelled(ctx context.Context, workspace, label string) (string, error) {
	blocks, err := c.blocks(ctx, workspace)
	if err != nil {
		return "", gone(err, PaneNotFound)
	}
	for _, b := range blocks {
		if b.Label == label && b.Window != "" { // a detached block is in no window
			return join(workspace, b.ID), nil
		}
	}
	return "", nil
}

// TabRename is `session.set_window_label`: it sets the label of tab id (`<session_id>/<window_id>`,
// at most 128 characters with no control characters). A tab, or a session, that does not exist
// is an error whose Code is TabNotFound.
func (c Client) TabRename(ctx context.Context, id, label string) error {
	s, w, err := split(id)
	if err != nil {
		return err
	}
	err = c.call(ctx, nil, "session.set_window_label", map[string]string{"session_id": s, "window_id": w, "label": label})
	return gone(err, TabNotFound)
}

// TabOf is the tab of pane and every pane id in that tab, read from `session.list_blocks`
// without inspecting any pane's process. A pane, or a session, that does not exist is an error
// whose Code is PaneNotFound.
func (c Client) TabOf(ctx context.Context, pane string) (tab string, panes []string, err error) {
	s, b, err := split(pane)
	if err != nil {
		return "", nil, err
	}
	blocks, err := c.blocks(ctx, s)
	if err != nil {
		return "", nil, gone(err, PaneNotFound)
	}
	var w string
	found := false
	for _, bl := range blocks {
		if bl.ID == b {
			w, found = bl.Window, true
			break
		}
	}
	if !found {
		return "", nil, &notFound{err: fmt.Errorf("rex: no block %s in session %s", b, s), want: PaneNotFound}
	}
	if w == "" {
		return "", nil, nil
	}
	for _, bl := range blocks {
		if bl.Window == w {
			panes = append(panes, join(s, bl.ID))
		}
	}
	return join(s, w), panes, nil
}

// NotStartedError is an AgentStart that saw no agent in the pane's foreground. Behind an ssh or in a
// sandbox, an agent that reports no status is not seen either.
type NotStartedError struct {
	Command, Pane string
	Patience      time.Duration
}

func (e *NotStartedError) Error() string {
	return fmt.Sprintf("rex: %s did not start in pane %s within %s", e.Command, e.Pane, e.Patience)
}

// NotSettledError is an AgentStart whose program is in the foreground and reporting,
// but stayed working or did not stay quiet for Settle within Patience.
type NotSettledError struct {
	Command, Pane string
	Patience      time.Duration
	Status        string
}

func (e *NotSettledError) Error() string {
	return fmt.Sprintf("rex: %s in pane %s did not settle within %s (last status %s)", e.Command, e.Pane, e.Patience, e.Status)
}

// AgentStart labels pane's block name, then types command and args into its shell and presses
// Enter: rex has no agent kinds, so command is the program to run. It returns once the program is
// in the foreground and has reported idle or done unchanged for Settle. Not by Patience is an
// error, and nothing more is typed: a program that shows a screen before it reports, as claude's
// folder-trust question, would take a prompt's Enter as its answer, and one still starting,
// reporting working or fresh idle reports before its input is ready, would drop it.
//
// A program that already exited looks like one not started yet. So while no agent is in the
// foreground, each look also reads the pane's last StartLines lines and asks each of over
// whether they mean the launch is over: the first error one returns ends the wait, as it is.
// With no over, the pane is not read.
//
// A wait that ends with no agent in the foreground is a *NotStartedError; one whose agent is
// running and reporting, but did not settle, is a *NotSettledError.
func (c Client) AgentStart(ctx context.Context, name, command, pane string, args []string, over ...func(screen []byte) error) error {
	s, b, err := split(pane)
	if err != nil {
		return err
	}
	if err := c.setBlockLabel(ctx, s, b, name); err != nil {
		return err
	}
	if err := c.submit(ctx, s, b, shellLine(append([]string{command}, args...))); err != nil {
		return err
	}
	tick, patience, settle := c.tick(), c.Patience, c.Settle
	if patience == 0 {
		patience = 30 * time.Second
	}
	if settle == 0 {
		settle = time.Second
	}
	var quietSince time.Time
	var quietStatus, quietReported string
	for deadline := time.Now().Add(patience); ; {
		blocks, err := c.blocks(ctx, s)
		if err != nil {
			return err
		}
		running, status, reported := false, "", ""
		for _, bl := range blocks {
			if bl.ID != b {
				continue
			}
			p, err := c.pane(ctx, s, bl)
			if err != nil {
				return err
			}
			running, status, reported = p.Kind != "", p.Status, p.Reported
			break
		}
		now := time.Now()
		if running && (status == Idle || status == Done) {
			if quietSince.IsZero() || status != quietStatus || reported != quietReported {
				quietSince, quietStatus, quietReported = now, status, reported
			} else if now.Sub(quietSince) >= settle {
				return nil
			}
		} else {
			quietSince, quietStatus, quietReported = time.Time{}, "", ""
		}
		if !running && len(over) > 0 {
			// A screen that cannot be read says nothing: the wait goes on.
			if screen, err := c.AgentRead(ctx, pane, StartLines); err == nil {
				for _, check := range over {
					if err := check(screen); err != nil {
						return err
					}
				}
			}
		}
		if now.After(deadline) {
			if !running {
				return &NotStartedError{Command: command, Pane: pane, Patience: patience}
			}
			if status == "" || status == Blocked {
				return fmt.Errorf("rex: %s in pane %s reported no status, or is waiting on a question, within %s: if its screen asks a question, as a folder-trust one, start it there by hand to answer it, else check that it reports OSC 7501", command, pane, patience)
			}
			return &NotSettledError{Command: command, Pane: pane, Patience: patience, Status: status}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(tick):
		}
	}
}

// AgentPrompt pastes text into pane's block and presses Enter: one turn, whatever its lines. It
// returns once the agent took it: a report rex recorded after the one seen before the paste whose
// status is working, blocked or done (a new idle is not evidence, nor is an unchanged report from
// before the paste). Because a new idle is ignored, a turn that finishes with idle (rather than
// done) between two looks is reported as not taken, and remote looks can exceed Tick. Not by
// PromptPatience is an error quoting the screen's last lines: a screen that ate the prompt, as
// omp's setup wizard, reporting idle, shows there. The screen's words are never matched.
func (c Client) AgentPrompt(ctx context.Context, pane, text string) error {
	s, b, err := split(pane)
	if err != nil {
		return err
	}
	before, err := c.look(ctx, s, b)
	if err != nil {
		return err
	}
	if err := c.submit(ctx, s, b, text); err != nil {
		return err
	}
	tick, patience := c.tick(), c.PromptPatience
	if patience == 0 {
		patience = 15 * time.Second
	}
	for deadline := time.Now().Add(patience); ; {
		v, err := c.look(ctx, s, b)
		if err != nil {
			return err
		}
		if v.Reported != "" && v.Reported != before.Reported && (v.Status == Working || v.Status == Blocked || v.Status == Done) {
			return nil
		}
		if time.Now().After(deadline) {
			screen, err := c.AgentRead(ctx, pane, notTakenLines)
			if err != nil {
				return fmt.Errorf("rex: prompt not taken by %s within %s; its screen could not be read: %w", pane, patience, err)
			}
			return fmt.Errorf("rex: prompt not taken by %s within %s; its screen ends:\n%s", pane, patience, strings.TrimSuffix(string(screen), "\n"))
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(tick):
		}
	}
}

// StartLines is how many of a pane's last lines AgentStart gives its checks.
const StartLines = 20

// notTakenLines is how many of the screen's last lines a prompt not taken quotes.
const notTakenLines = 5

// tick is how often AgentStart and AgentPrompt look at their block.
func (c Client) tick() time.Duration {
	if c.Tick == 0 {
		return 250 * time.Millisecond
	}
	return c.Tick
}

// AgentRead is the last lines of pane's screen and scrollback, unwrapped, as plain text.
func (c Client) AgentRead(ctx context.Context, pane string, lines int) ([]byte, error) {
	s, b, err := split(pane)
	if err != nil {
		return nil, err
	}
	out, err := c.run(ctx, "capture", "-s", s, "-b", b, "--trim", "--unwrap")
	if err != nil {
		return nil, err
	}
	all := strings.Split(strings.TrimSuffix(string(out), "\n"), "\n")
	return []byte(strings.Join(all[max(0, len(all)-lines):], "\n") + "\n"), nil
}

// submit pastes text into a block, then presses Enter. A bracketed paste never submits on its
// own, in a shell or an agent's prompt.
func (c Client) submit(ctx context.Context, session, blk, text string) error {
	paste := map[string]any{"session_id": session, "block_id": blk, "event": map[string]any{"type": "paste", "payload": map[string]string{"text": text}}}
	if err := c.call(ctx, nil, "block.event", paste); err != nil {
		return err
	}
	_, err := c.run(ctx, "send-key", "-s", session, "-b", blk, "enter")
	return err
}

// blocks is `session.list_blocks` for session.
func (c Client) blocks(ctx context.Context, session string) ([]block, error) {
	var r struct {
		Blocks []block `json:"blocks"`
	}
	err := c.call(ctx, &r, "session.list_blocks", map[string]string{"session_id": session})
	return r.Blocks, err
}

// view is a block as a Pane, with its label and when its status was reported.
type view struct {
	Pane
	Label string
	// Reported is the updated_at of the record Status came from, as rex wrote it, compared only
	// for change: a report rex records later can only carry a later time, so a different one is
	// newer, and its format need not be known. "" when the program reported nothing.
	Reported string
}

// pane reads block b of session as a Pane. Its Kind is the name of the program in its
// foreground when that is not the block's shell, and its Status what that program last
// reported, "" when it reported nothing. When the foreground is a supervisor (isSupervisor),
// Kind comes from the status record's app (ADR 0025), and with no such record the pane holds
// no agent (Kind is "").
func (c Client) pane(ctx context.Context, session string, b block) (view, error) {
	v := view{Pane: Pane{ID: join(session, b.ID), Workspace: session, Tab: join(session, b.Window)}, Label: b.Label}
	var pr struct {
		Child      *proc  `json:"child"`
		Foreground *proc  `json:"foreground"`
		Ancestors  []proc `json:"ancestors"`
	}
	if err := c.method(ctx, &pr, session, b.ID, "process"); err != nil {
		return view{}, err
	}
	if pr.Foreground == nil {
		return v, nil
	}
	v.Cwd = pr.Foreground.Cwd
	if !agentRunning(pr.Child, pr.Foreground, pr.Ancestors) {
		return v, nil
	}
	supervised := isSupervisor(pr.Foreground.Name)
	if !supervised {
		v.Kind = pr.Foreground.Name
	}
	var st struct {
		Records []struct {
			ID      string          `json:"id"`
			State   string          `json:"state"`
			App     string          `json:"app"`
			Owner   *proc           `json:"owner"`
			Updated json.RawMessage `json:"updated_at"`
		} `json:"records"`
	}
	if err := c.method(ctx, &st, session, b.ID, "program_status"); err != nil {
		return view{}, err
	}
	for _, r := range st.Records {
		// The root record, reported by the program now in the foreground: an exited program's
		// record outlives it. pid and name together, as rex asks, since pids are reused.
		if r.ID == "" && r.Owner != nil && r.Owner.PID == pr.Foreground.PID && r.Owner.Name == pr.Foreground.Name {
			if supervised {
				k := appKind(r.App)
				if k == "" {
					continue
				}
				v.Kind, v.Remote = k, pr.Foreground.Name == ssh
			}
			v.Status, v.Reported = r.State, string(r.Updated)
		}
	}
	return v, nil
}

// isSupervisor reports whether name is a program whose foreground pane holds the agent it runs rather
// than being an agent itself: a sandbox's (ADR 0025), or the ssh to the guest an agent runs in, whose
// status comes through the terminal as a local one's does (ADR 0032).
func isSupervisor(name string) bool { return name == "playpen" || name == ssh }

const ssh = "ssh"

// appKind is the agent kind for a program_status record's app field, used when a sandbox
// supervisor is in the foreground (ADR 0025).
func appKind(app string) string {
	switch app {
	case "claude-code":
		return "claude"
	default:
		return app
	}
}

// look is block blk of session, read as pane does. A block, or a session, that does not exist
// is an error whose Code is PaneNotFound.
func (c Client) look(ctx context.Context, session, blk string) (view, error) {
	blocks, err := c.blocks(ctx, session)
	if err != nil {
		return view{}, gone(err, PaneNotFound)
	}
	for _, b := range blocks {
		if b.ID == blk {
			v, err := c.pane(ctx, session, b)
			return v, gone(err, PaneNotFound)
		}
	}
	return view{}, &notFound{err: fmt.Errorf("rex: no block %s in session %s", blk, session), want: PaneNotFound}
}

// agentRunning reports whether fg, a block's foreground process, is a program other than the
// block's shell. ancestors runs from fg's parent up to child, the block's own process. The shell
// is child, or child's child when child is login, as macOS starts a login shell.
//
// shortcut: login is the one wrapper known; add any other a platform puts above the shell.
func agentRunning(child, fg *proc, ancestors []proc) bool {
	if child == nil || fg.PID == child.PID {
		return false
	}
	depth := 1
	if child.Name == "login" {
		depth = 2
	}
	return len(ancestors) >= depth
}

// shellLine is words as one line a POSIX shell or fish runs as that command: each word not
// plainly safe is single-quoted.
//
// shortcut: fish reads \\ and \' inside single quotes, so a word with a backslash breaks there;
// start the agent through a block command if a harness ever needs one.
func shellLine(words []string) string {
	q := make([]string, len(words))
	for i, w := range words {
		if w != "" && !strings.ContainsFunc(w, func(r rune) bool { return !safe(r) }) {
			q[i] = w
			continue
		}
		q[i] = "'" + strings.ReplaceAll(w, "'", `'\''`) + "'"
	}
	return strings.Join(q, " ")
}

func safe(r rune) bool {
	return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("-_=+:,./@%", r)
}

// method calls block method name on a block, decoding its answer into v.
func (c Client) method(ctx context.Context, v any, session, blk, name string) error {
	return c.call(ctx, v, "block.method", map[string]string{"session_id": session, "block_id": blk, "method": name})
}

// call is `rex api call <method> <args as JSON>`, its answer decoded into v unless v is nil.
func (c Client) call(ctx context.Context, v any, method string, args any) error {
	b, err := json.Marshal(args)
	if err != nil {
		return err
	}
	if v == nil {
		_, err = c.run(ctx, "api", "call", method, string(b))
		return err
	}
	return c.json(ctx, v, "api", "call", method, string(b))
}

// json runs rex with args and decodes its answer into v.
func (c Client) json(ctx context.Context, v any, args ...string) error {
	out, err := c.run(ctx, args...)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(out, v); err != nil {
		return fmt.Errorf("rex %s: %w", verb(args), err)
	}
	return nil
}

func (c Client) run(ctx context.Context, args ...string) ([]byte, error) {
	if c.Run == nil {
		return nil, errors.New("rex not found on PATH")
	}
	return c.Run(ctx, args...)
}

// verb is the call args make, as `api call session.list` or `window new`, which errors name it by.
func verb(args []string) string {
	if len(args) >= 2 && args[0] == serverFlag {
		args = args[2:]
	}
	switch {
	case len(args) >= 3 && args[0] == "api":
		return strings.Join(args[:3], " ")
	case len(args) >= 2 && args[0] == "window":
		return strings.Join(args[:2], " ")
	case len(args) >= 1:
		return args[0]
	}
	return ""
}
