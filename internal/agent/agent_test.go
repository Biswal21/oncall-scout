package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"

	"github.com/Biswal21/oncall-scout/internal/tools"
)

// replay returns recorded API responses in order and keeps every request it got.
type replay struct {
	responses []string
	requests  []string
}

func (r *replay) New(_ context.Context, body anthropic.MessageNewParams, _ ...option.RequestOption) (*anthropic.Message, error) {
	req, _ := json.Marshal(body)
	r.requests = append(r.requests, string(req))
	if len(r.requests) > len(r.responses) {
		return nil, errors.New("replay: no more responses")
	}
	var m anthropic.Message
	if err := json.Unmarshal([]byte(r.responses[len(r.requests)-1]), &m); err != nil {
		return nil, err
	}
	return &m, nil
}

const toolTurn = `{"id":"msg_1","type":"message","role":"assistant","model":"claude-opus-5-5","stop_reason":"tool_use",
 "content":[{"type":"tool_use","id":"tu_1","name":"query_metrics","input":{"query":"errors"}}],
 "usage":{"input_tokens":1000,"output_tokens":50}}`

const finalTurn = `{"id":"msg_2","type":"message","role":"assistant","model":"claude-opus-5-5","stop_reason":"end_turn",
 "content":[{"type":"text","text":"## Triage\n**Likely cause:** connection pool exhausted after deploy abc123\n**Confidence:** high"}],
 "usage":{"input_tokens":1200,"output_tokens":80}}`

func newAgent(m Model, audit io.Writer, metrics func() (string, error)) *Agent {
	return &Agent{
		Model: m, ModelID: "claude-opus-5-5", Effort: anthropic.OutputConfigEffortMedium,
		MaxTurns: 4, MaxToolsPerTurn: 6, Timeout: 5 * time.Second, Audit: audit,
		Tools: []tools.Tool{{Name: "query_metrics", Description: "metrics",
			Schema: map[string]interface{}{"query": map[string]interface{}{"type": "string"}},
			Run:    func(context.Context, json.RawMessage) (string, error) { return metrics() }}},
	}
}

func TestTriageRunsToolThenReturnsNote(t *testing.T) {
	m := &replay{responses: []string{toolTurn, finalTurn}}
	var audit bytes.Buffer
	a := newAgent(m, &audit, func() (string, error) { return tools.Untrusted("prometheus", "error ratio 0.12"), nil })

	res, err := a.Triage(context.Background(), "alertname=HighErrorRate service=orders")
	if err != nil {
		t.Fatal(err)
	}
	if !res.Complete || !strings.Contains(res.Note, "connection pool exhausted") {
		t.Fatalf("result = %+v", res)
	}
	if res.Turns != 2 || res.InputTokens != 2200 || res.OutputTokens != 130 {
		t.Errorf("turns/tokens = %d/%d/%d", res.Turns, res.InputTokens, res.OutputTokens)
	}
	// First request: alert is wrapped as untrusted, effort and cached system prompt are set.
	for _, want := range []string{`untrusted source=\"alertmanager\"`, `"effort":"medium"`, `"cache_control":{"type":"ephemeral"`} {
		if !strings.Contains(m.requests[0], want) {
			t.Errorf("first request missing %s", want)
		}
	}
	// Second request carries the tool result back.
	if !strings.Contains(m.requests[1], `"tool_use_id":"tu_1"`) || !strings.Contains(m.requests[1], "error ratio 0.12") {
		t.Errorf("tool result not sent back: %s", m.requests[1])
	}
	if n := strings.Count(audit.String(), "\n"); n != 3 { // model, tool, model
		t.Errorf("audit lines = %d:\n%s", n, audit.String())
	}
}

func TestToolErrorGoesBackAsIsError(t *testing.T) {
	m := &replay{responses: []string{toolTurn, finalTurn}}
	a := newAgent(m, nil, func() (string, error) { return "", errors.New("prometheus down token=s3cr3t") })
	if _, err := a.Triage(context.Background(), "x"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(m.requests[1], `"is_error":true`) || strings.Contains(m.requests[1], "s3cr3t") {
		t.Errorf("bad tool error result: %s", m.requests[1])
	}
}

func TestTurnLimitGivesIncompleteNote(t *testing.T) {
	m := &replay{responses: []string{toolTurn, toolTurn, toolTurn, toolTurn, toolTurn}}
	a := newAgent(m, nil, func() (string, error) { return "ok", nil })
	res, err := a.Triage(context.Background(), "x")
	if err != nil {
		t.Fatal(err)
	}
	if res.Complete || res.Turns != 4 || !strings.Contains(res.Note, "Triage incomplete") {
		t.Errorf("result = %+v", res)
	}
}

func TestModelErrorGivesIncompleteNote(t *testing.T) {
	a := newAgent(&replay{}, nil, func() (string, error) { return "", nil })
	res, err := a.Triage(context.Background(), "x")
	if err == nil || res.Complete || !strings.Contains(res.Note, "model call failed") {
		t.Errorf("res=%+v err=%v", res, err)
	}
}
