package decision

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// GeminiEndpoint creates a decision with Google's Decisions API
// (https://aistudio.google.com/api-reference/decisions/create-decision).
const GeminiEndpoint = "https://generativelanguage.googleapis.com/v1beta/decisions"

// GeminiName is the name of the Gemini backend.
const GeminiName = "gemini"

// Gemini answers with a Gemini Decision model, billed by the input token.
//
// The spend is counted from the tokens the API reports. Before a call is sent, the most it may
// cost is counted instead, and stays counted when the call's usage never comes back: after a
// timeout, a lost connection or a malformed reply it may have been billed.
type Gemini struct {
	Client   *http.Client
	Endpoint string // GeminiEndpoint, or a test's
	Model    string
	// Key prints the API key. It runs once per call, and the key is kept nowhere: it goes in the
	// request's header, and no error says what the command or the server wrote.
	Key                 Program
	USDPerMillionTokens float64 // the price of a million input tokens; above 0
	MaxUSDPerMonth      float64 // the cap; above 0
}

var _ Backend = (*Gemini)(nil)

// Name is GeminiName.
func (*Gemini) Name() string { return GeminiName }

// question is the key of the one question in a request; the model never sees it.
const question = "decision"

// overheadTokens is an allowance for the formatting the API adds around a question.
const overheadTokens = 1024

// cost is the price of tokens input tokens, at least one nano-dollar.
func (g *Gemini) cost(tokens int64) int64 {
	return max(toNano(float64(tokens)*g.USDPerMillionTokens/1e6), 1)
}

func (g *Gemini) ask(ctx context.Context, l ledger, d Decision, input string) (reply, error) {
	if !(g.USDPerMillionTokens > 0 && g.MaxUSDPerMonth > 0) { // a NaN too
		return reply{}, errors.New("it has no price or no cap")
	}
	criteria := make(map[string]string, len(d.Options))
	for _, o := range d.Options {
		criteria[o.ID] = o.Description
	}
	body, err := json.Marshal(map[string]any{"model": g.Model, "input": input, "questions": map[string]any{
		question: map[string]any{"type": "choice", "instructions": d.Question, "criteria": criteria},
	}})
	if err != nil {
		return reply{}, errors.New("the request could not be encoded")
	}
	// A token is at least one byte of text, so the request's length bounds its tokens.
	reserved, err := l.reserve(ctx, g.cost(int64(len(body))+overheadTokens), toNano(g.MaxUSDPerMonth))
	if err != nil {
		return reply{}, err
	}
	key, err := g.key(ctx)
	if err != nil { // nothing was sent
		_ = l.settle(ctx, reserved, 0) // a failure leaves it counted
		return reply{}, err
	}
	status, b, err := g.post(ctx, key, body)
	if err != nil {
		return reply{}, err
	}
	if status != http.StatusOK {
		if status >= 400 { // not billed (https://aistudio.google.com/docs/billing, "failed requests")
			_ = l.settle(ctx, reserved, 0)
		}
		return reply{}, fmt.Errorf("the API answered HTTP %d", status)
	}
	var out struct {
		Answers map[string]json.RawMessage `json:"answers"`
		Usage   struct {
			Tokens int64 `json:"total_input_tokens"`
		} `json:"usage"`
	}
	if json.Unmarshal(b, &out) != nil {
		return reply{}, errors.New("the API's reply is malformed")
	}
	if out.Usage.Tokens > 0 { // else what it cost is not known
		if err := l.settle(ctx, reserved, g.cost(out.Usage.Tokens)); err != nil {
			return reply{}, err
		}
	}
	var a struct {
		Type string `json:"type"`
		reply
	}
	if json.Unmarshal(out.Answers[question], &a) != nil || a.Type != "choice" {
		return reply{}, errors.New("the API's reply has no answer of the kind asked for")
	}
	return a.reply, nil
}

// key runs the key command.
func (g *Gemini) key(ctx context.Context) (string, error) {
	path, err := g.Key.path()
	if err != nil {
		return "", fmt.Errorf("the API key command: %w", err)
	}
	out, err := g.Key.call(path).Run(ctx)
	if err != nil { // which may quote what it wrote
		return "", fmt.Errorf("the API key command %s failed", g.Key.Argv[0])
	}
	key := strings.TrimSpace(string(out))
	if key == "" {
		return "", fmt.Errorf("the API key command %s printed no key", g.Key.Argv[0])
	}
	if strings.ContainsAny(key, "\r\n") {
		return "", fmt.Errorf("the API key command %s printed more than a key: not one line", g.Key.Argv[0])
	}
	return key, nil
}

// post sends body and returns the reply's status and body. Its errors hold nothing of either,
// nor of the request: a client's error quotes a URL or a header.
func (g *Gemini) post(ctx context.Context, key string, body []byte) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, g.Endpoint, bytes.NewReader(body))
	if err != nil {
		return 0, nil, errors.New("the API's URL is not one")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Goog-Api-Key", key)
	c := *g.Client
	// A redirect is not followed: it is a status like any other, and the key stays here.
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := c.Do(req)
	if err != nil {
		return 0, nil, errors.New("the request to the API failed")
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxReply+1))
	if err != nil {
		return 0, nil, errors.New("the API's reply could not be read")
	}
	if len(b) > maxReply {
		return 0, nil, errors.New("the API's reply is too long")
	}
	return resp.StatusCode, b, nil
}
