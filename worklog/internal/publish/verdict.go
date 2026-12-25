package publish

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
)

// A project with publish.review asks a reviewer agent whether a sandboxed run's changes should be
// pushed (spec §9.2). The reviewer runs sandboxed too, and writes its verdict in a file of its
// own directory, which refresh reads as hostile input, as it reads a worker's report: decoded
// strictly under a size cap, its verdict from a fixed set, its reason cut down to plain text with
// no link, and each commit a full commit id.

// VerdictFile is the reviewer's verdict filename in its working directory (sandbox.ReviewDir).
const VerdictFile = "verdict.json"

// MaxVerdictSize is the most bytes a verdict file may hold.
const MaxVerdictSize = 16 << 10

// VerdictFormat describes the verdict file a publish reviewer writes: its filename, atomic write,
// and JSON shape, generated from the constants and struct fields ParseVerdict enforces.
func VerdictFormat() string {
	return fmt.Sprintf(
		"When you have judged, write your verdict to `%s` in your working directory, "+
			"as one JSON object written to a temporary file there and renamed into place: "+
			"{%q: %q or %q, %q: \"<plain text, no links>\", %q: [\"<each commit id above, in full>\"]}.",
		VerdictFile,
		jsonField[Verdict]("Verdict"), Approve, Refuse,
		jsonField[Verdict]("Reason"),
		jsonField[Verdict]("Commits"),
	)
}

// ParseVerdict decodes and checks data, a verdict file's content. The reason is sanitised; an
// error says which check failed, phrased to follow "the reviewer's verdict", without echoing the
// content.
func ParseVerdict(data []byte) (Verdict, error) {
	if len(data) > MaxVerdictSize {
		return Verdict{}, fmt.Errorf("is over %d bytes", MaxVerdictSize)
	}
	var v Verdict
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&v); err != nil {
		return Verdict{}, fmt.Errorf("does not decode: %s", decodeReason(err))
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return Verdict{}, errors.New("has more after its one object")
	}
	switch v.Verdict {
	case Approve, Refuse:
	default:
		return Verdict{}, fmt.Errorf("says %q: want %s or %s", clip(v.Verdict, 20), Approve, Refuse)
	}
	v.Reason = PlainText(v.Reason)
	if v.Verdict == Refuse && v.Reason == "" {
		return Verdict{}, errors.New("refuses with no reason")
	}
	if len(v.Commits) == 0 || len(v.Commits) > MaxChanges {
		return Verdict{}, fmt.Errorf("names %d commits: 1 to %d", len(v.Commits), MaxChanges)
	}
	for i, c := range v.Commits {
		if !commitID(c) {
			return Verdict{}, fmt.Errorf("commit %d is not a full commit id", i+1)
		}
	}
	return v, nil
}

// commitID reports whether s is a full commit id: 40 or 64 lowercase hex digits.
func commitID(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	return strings.Trim(s, "0123456789abcdef") == ""
}
