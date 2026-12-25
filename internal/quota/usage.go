package quota

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/command"
)

// UsageEndpoint is Claude's subscription usage endpoint, the request Claude Code itself makes. It
// is undocumented and may change without notice. It makes no model call and is not billed.
const UsageEndpoint = "https://api.anthropic.com/api/oauth/usage"

// usageBeta is the anthropic-beta an OAuth token needs on UsageEndpoint.
const usageBeta = "oauth-2025-04-20"

// usageBodyMax bounds the response read.
const usageBodyMax = 1 << 20

// TokenRunner builds a runner for [Meter.Claude] from an account's token_command: it runs argv
// as [CommandRunner] does, takes its trimmed standard output as the subscription's OAuth token,
// gets endpoint with it through client, and returns the windows as status-line JSON. The token is
// a secret: it goes in the request's Authorization header and nowhere else, so an error names the
// command and at most the HTTP status, never what the command or the server wrote.
func TokenRunner(argv []string, lookPath func(string) (string, error), env []string, client *http.Client, endpoint string) Runner {
	argv = slices.Clone(argv)
	// A redirect is not followed: it is a status like any other, and the token stays here.
	c := *client
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return Runner{
		Source: SourceTokenCommand,
		Run: func(ctx context.Context) ([]byte, error) {
			if len(argv) == 0 || argv[0] == "" {
				return nil, errors.New("token_command is empty")
			}
			fail := func(format string, a ...any) ([]byte, error) {
				return nil, fmt.Errorf("token_command %s: "+format, append([]any{argv[0]}, a...)...)
			}
			out, err := runArgv(ctx, argv, lookPath, env)
			if ctx.Err() != nil {
				return fail("%w", ctx.Err())
			}
			if exit := (*command.ExitError)(nil); errors.As(err, &exit) {
				return fail("exited non-zero")
			}
			if err != nil {
				return fail("%w", err)
			}
			token := strings.TrimSpace(string(out))
			if token == "" {
				return fail("printed no token")
			}
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
			if err != nil {
				return fail("the usage endpoint's URL is not one")
			}
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("Accept", "application/json")
			req.Header.Set("anthropic-beta", usageBeta)
			res, err := c.Do(req)
			if err != nil {
				if ctx.Err() != nil {
					return fail("usage request: %w", ctx.Err())
				}
				return fail("usage request failed")
			}
			defer func() { _ = res.Body.Close() }()
			if res.StatusCode != http.StatusOK {
				return fail("usage endpoint answered HTTP %d", res.StatusCode)
			}
			body, err := io.ReadAll(io.LimitReader(res.Body, usageBodyMax))
			if ctx.Err() != nil {
				return fail("usage request: %w", ctx.Err())
			}
			if err != nil {
				return fail("usage response (HTTP %d) could not be read", res.StatusCode)
			}
			line, ok := statuslineFromUsage(body)
			if !ok {
				return fail("usage response (HTTP %d) has no usage windows this version understands", res.StatusCode)
			}
			return line, nil
		},
	}
}

// statuslineFromUsage is UsageEndpoint's response as the status-line JSON [ParseStatusline]
// reads. The shape is OpenUsage's reading of it (ClaudeUsageClient.swift and
// ClaudeUsageMapper.swift, https://github.com/robinebers/openusage at
// c36bce4a1aedcc653fc05c0df09b2ec10f034373): `five_hour` and `seven_day`, each with
// `utilization` from 0 to 100 and `resets_at`, an RFC 3339 string or epoch seconds or
// milliseconds. Unknown fields are ignored. ok is false for a body that is not of this shape or
// has neither window. A reset time it cannot read makes such a body too, as a window with none
// would be judged on pace.
func statuslineFromUsage(body []byte) (line []byte, ok bool) {
	type window struct {
		Utilization *float64        `json:"utilization"`
		ResetsAt    json.RawMessage `json:"resets_at"`
	}
	var in struct {
		FiveHour *window `json:"five_hour"`
		SevenDay *window `json:"seven_day"`
	}
	if json.Unmarshal(body, &in) != nil {
		return nil, false
	}
	limits := map[string]statusWindow{}
	for name, w := range map[string]*window{"five_hour": in.FiveHour, "seven_day": in.SevenDay} {
		if w == nil || w.Utilization == nil {
			continue
		}
		reset, ok := resetSeconds(w.ResetsAt)
		if !ok {
			return nil, false
		}
		limits[name] = statusWindow{Used: w.Utilization, ResetsAt: reset}
	}
	if len(limits) == 0 {
		return nil, false
	}
	line, err := json.Marshal(map[string]any{"rate_limits": limits})
	return line, err == nil
}

// resetSeconds is a resets_at of UsageEndpoint in epoch seconds, nil when there is none.
func resetSeconds(raw json.RawMessage) (*float64, bool) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, true
	}
	var n float64
	if json.Unmarshal(raw, &n) == nil {
		if n >= 1e10 { // milliseconds
			n /= 1000
		}
		return &n, true
	}
	var s string
	if json.Unmarshal(raw, &s) != nil {
		return nil, false
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return nil, false
	}
	n = float64(t.Unix())
	return &n, true
}
