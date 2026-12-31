package signing

import (
	"errors"
	"testing"
)

// jj 0.46's error for a commit it could not sign, around ssh-keygen's two messages.
const head = `Internal error: Unexpected error from backend
Caused by:
1: Could not write object of type commit
2: Signing error
3: SSH sign failed with exit status: 255:
Signing data on standard input
`

const (
	refusedMsg = head + "Couldn't sign message (signer): agent refused operation\nSigning (stdin) failed: agent refused operation"
	lostMsg    = head + "Couldn't sign message (signer): communication with agent failed\nSigning (stdin) failed: communication with agent failed"
	noKeyMsg   = head + `No private key found for public key "key.pub"`
)

func TestRecognise(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, msg, line string
		lost            bool
		reason          string
	}{
		{"refused", refusedMsg, "Couldn't sign message (signer): agent refused operation", false, "the signing agent refused to sign"},
		{"lost", lostMsg, "Couldn't sign message (signer): communication with agent failed", true, "the signing agent could not be reached"},
		{"no key", noKeyMsg, "", false, ""},
		// A fetch over ssh meets the agent too: that is no signature.
		{"not signing", "sign_and_send_pubkey: signing failed: agent refused operation", "", false, ""},
	} {
		if got := Line(c.msg); got != c.line || Unavailable(c.msg) != (c.line != "") || Lost(c.msg) != c.lost {
			t.Errorf("%s: line %q, unavailable %v, lost %v", c.name, got, Unavailable(c.msg), Lost(c.msg))
		}
		if got := Reason(c.msg); got != c.reason {
			t.Errorf("%s: reason %q, want %q", c.name, got, c.reason)
		}
	}
}

func TestRetry(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name  string
		errs  []string // one per try, "" for success
		tries int
		fails bool
	}{
		{"lost then signed", []string{lostMsg, ""}, 2, false},
		{"lost twice", []string{lostMsg, lostMsg}, 2, true},
		{"refused", []string{refusedMsg}, 1, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			tries := 0
			err := Retry(t.Context(), func() error {
				msg := c.errs[tries]
				tries++
				if msg == "" {
					return nil
				}
				return errors.New(msg)
			})
			if tries != c.tries || (err != nil) != c.fails {
				t.Errorf("%d tries, %v", tries, err)
			}
		})
	}
}
