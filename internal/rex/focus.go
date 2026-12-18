package rex

import "context"

// PaneFocus is `session.focus_block`: it focuses the pane and makes its tab the active one. A
// pane, or a session, that does not exist is an error whose Code is PaneNotFound.
func (c Client) PaneFocus(ctx context.Context, id string) error {
	s, b, err := split(id)
	if err != nil {
		return err
	}
	err = c.call(ctx, nil, "session.focus_block", map[string]string{"session_id": s, "block_id": b})
	return gone(err, PaneNotFound)
}

// FocusBack is `focus_history.reverse`: it steps focus back to where it was before its last
// change. It returns the pane focus moved to; moved is false, and pane empty, when there is
// nowhere to go back to.
func (c Client) FocusBack(ctx context.Context) (pane string, moved bool, err error) {
	var r struct {
		Reversed bool   `json:"reversed"`
		Session  string `json:"session_id"`
		Block    string `json:"block_id"`
	}
	if err := c.call(ctx, &r, "focus_history.reverse", struct{}{}); err != nil {
		return "", false, err
	}
	if !r.Reversed {
		return "", false, nil
	}
	return join(r.Session, r.Block), true, nil
}
