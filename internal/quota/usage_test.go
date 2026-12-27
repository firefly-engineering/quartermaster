package quota

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/exectest"
)

const testToken = "sk-ant-oat-SECRET"

// tokenScript is a fake token_command that runs body.
func tokenScript(t *testing.T, body string) []string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "token")
	if err := exectest.WriteScript(path, body+"\n"); err != nil {
		t.Fatal(err)
	}
	return []string{path}
}

// usageMeter is a Meter at now whose claude account reads a fake usage endpoint.
func usageMeter(t *testing.T, argv []string, timeout time.Duration, handler http.HandlerFunc) (Meter, *atomic.Int32) {
	t.Helper()
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		handler(w, r)
	}))
	t.Cleanup(srv.Close)
	return Meter{
		Dir:            t.TempDir(),
		Now:            func() time.Time { return now },
		CommandTimeout: timeout,
		Claude:         map[string]Runner{"claude": TokenRunner(argv, nil, nil, srv.Client(), srv.URL)},
	}, &requests
}

func TestTokenRunnerReads(t *testing.T) {
	t.Parallel()
	five, week := now.Add(150*time.Minute), now.Add(84*time.Hour) // both half elapsed
	m, requests := usageMeter(t, tokenScript(t, "echo '  "+testToken+"  '"), 0, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.Header.Get("Authorization") != "Bearer "+testToken ||
			r.Header.Get("anthropic-beta") != "oauth-2025-04-20" {
			t.Errorf("request = %s %v", r.Method, r.Header)
		}
		_, _ = w.Write([]byte(`{"five_hour":{"utilization":80,"resets_at":"` + five.Format("2006-01-02T15:04:05") + `.123456+00:00","new":1},
			"seven_day":{"utilization":25.5,"resets_at":` + itoa(week.UnixMilli()) + `},"seven_day_sonnet":null,"limits":[]}`))
	})
	a := Account{Name: "claude", Kind: KindClaude}
	b := m.Budget(t.Context(), a)
	if b.State != Over || b.Failed != "" || b.Source != SourceTokenCommand || b.Age != 0 || len(b.Windows) != 2 ||
		b.Windows[0].Name != Window5h || b.Windows[0].Used != 0.8 || !b.Windows[0].Reset.Equal(five) ||
		b.Windows[1].Name != WindowWeekly || b.Windows[1].Used != 0.255 || !b.Windows[1].Reset.Equal(week) {
		t.Fatalf("budget = %+v", b)
	}
	if r, err := Load(m.Dir, "claude"); err != nil || len(r.Windows) != 2 {
		t.Errorf("kept reading = %+v, %v", r, err)
	}
	// The reading is fresh: no second request, and the reading came from the cache.
	if b2 := m.Budget(t.Context(), a); requests.Load() != 1 || b2.Source != SourceKept || b2.Age != 0 {
		t.Errorf("requests = %d, budget = %+v, want 1 and SourceKept", requests.Load(), b2)
	}
	files, _ := filepath.Glob(filepath.Join(m.Dir, "*"))
	for _, f := range files {
		if raw, err := os.ReadFile(f); err != nil || strings.Contains(string(raw), "SECRET") {
			t.Errorf("%s holds the token, or cannot be read: %v", f, err)
		}
	}
}

func TestTokenRunnerFails(t *testing.T) {
	t.Parallel()
	good := "echo " + testToken
	answer := func(status int, body string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(body))
		}
	}
	for _, tc := range []struct {
		name    string
		script  string
		timeout time.Duration
		handler http.HandlerFunc
		want    string
	}{
		{name: "401", script: good, handler: answer(401, `{"error":"`+testToken+`"}`), want: "HTTP 401"},
		{name: "timeout", script: good, timeout: 2 * time.Second, want: "deadline exceeded",
			handler: func(_ http.ResponseWriter, r *http.Request) {
				select {
				case <-r.Context().Done():
				case <-time.After(10 * time.Second):
				}
			}},
		{name: "no windows", script: good, handler: answer(200, `{"other":"`+testToken+`"}`), want: "no usage windows"},
		{name: "reset not understood", script: good, handler: answer(200, `{"five_hour":{"utilization":1,"resets_at":"soon"}}`), want: "no usage windows"},
		{name: "not JSON", script: good, handler: answer(200, "<html>"), want: "no usage windows"},
		{name: "redirect", script: good, handler: func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/elsewhere", http.StatusFound) }, want: "HTTP 302"},
		{name: "command fails", script: "echo " + testToken + "; echo " + testToken + " >&2; exit 1", want: "exited non-zero"},
		{name: "command prints nothing", script: ":", want: "printed no token"},
		{name: "token no header can hold", script: "printf '" + testToken + "\\nmore'", want: "usage request failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			argv := tokenScript(t, tc.script)
			m, _ := usageMeter(t, argv, tc.timeout, tc.handler)
			a := Account{Name: "claude", Kind: KindClaude}
			check := func(why string) {
				t.Helper()
				if !strings.Contains(why, tc.want) || !strings.Contains(why, argv[0]) || strings.Contains(why, "SECRET") {
					t.Errorf("why = %q, want the command and %q, and no token", why, tc.want)
				}
			}
			b := m.Budget(t.Context(), a)
			if b.State != Unknown || b.Source != "" {
				t.Fatalf("with no kept reading: %+v", b)
			}
			check(b.Why)

			// An old reading stands, whatever its age, and keeps the reason.
			kept := `{"rate_limits":{"five_hour":{"used_percentage":10,"resets_at":` + itoa(now.Add(time.Hour).Unix()) + `}}}`
			if err := Record(m.Dir, "claude", []byte(kept), now.Add(-3*time.Hour)); err != nil {
				t.Fatal(err)
			}
			b = m.Budget(t.Context(), a)
			if b.State != OnPace || b.Source != SourceKept || b.Age != 3*time.Hour || len(b.Windows) != 1 || b.Windows[0].Used != 0.1 {
				t.Fatalf("with a kept reading: %+v", b)
			}
			check(b.Failed)
		})
	}
}
