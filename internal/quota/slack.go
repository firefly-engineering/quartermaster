package quota

import (
	"math"
	"time"
)

// Slack is how far windows, read at taken and judged at now, are behind pace (ADR 0024): for the
// worst window, `max(elapsed / length + margin, grace) - used`. It is 0 or more while Evaluate
// calls the windows on pace, and negative while it calls them over. A window with no reset time does not
// limit it, and a window whose reset has passed since taken is unknown, as in Evaluate: it
// limits nothing, but the slack is unknown unless another window is already over. Windows that
// limit nothing give the most slack there is, 1 + margin.
func Slack(windows []Window, taken, now time.Time, margin, grace float64) (slack float64, known bool) {
	slack = 1 + margin
	unknown := false
	for _, w := range windows {
		if w.Reset.IsZero() {
			continue
		}
		if !now.Before(w.Reset) && taken.Before(w.Reset) {
			unknown = true
			continue
		}
		slack = math.Min(slack, line(w, now, margin, grace)-w.Used)
	}
	if unknown && slack >= 0 {
		return 0, false
	}
	return slack, true
}
