package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"

	"github.com/Biswal21/oncall-scout/internal/agent"
)

func TestHandleAlertsWritesNoteAndPostsSlack(t *testing.T) {
	var slackBody string
	slack := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		slackBody = string(b)
	}))
	defer slack.Close()

	dir := t.TempDir()
	s := &server{notesDir: dir, slackURL: slack.URL, client: slack.Client(),
		now: func() time.Time { return time.Date(2026, 12, 7, 10, 1, 0, 0, time.UTC) }}

	payload, err := os.ReadFile("testdata/alert.json")
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	s.handleAlerts(rec, httptest.NewRequest(http.MethodPost, "/alerts", bytes.NewReader(payload)))

	if rec.Code != http.StatusAccepted {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	note, err := os.ReadFile(filepath.Join(dir, "20261207-100100_HighErrorRate.md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"# HighErrorRate (firing)", "`service` = `orders`", "5xx rate above 5%"} {
		if !strings.Contains(string(note), want) {
			t.Errorf("note missing %q", want)
		}
	}
	if !strings.Contains(slackBody, "HighErrorRate") {
		t.Errorf("slack body = %q", slackBody)
	}
}

func TestHandleAlertsRejectsBadInput(t *testing.T) {
	s := &server{notesDir: t.TempDir(), now: time.Now}
	for _, body := range []string{"not json", `{"alerts":[]}`} {
		rec := httptest.NewRecorder()
		s.handleAlerts(rec, httptest.NewRequest(http.MethodPost, "/alerts", strings.NewReader(body)))
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%q: status %d, want 400", body, rec.Code)
		}
	}
}

func TestNoteFilenameCannotEscapeFolder(t *testing.T) {
	dir := t.TempDir()
	s := &server{notesDir: dir, now: time.Now}
	p := Payload{CommonLabels: map[string]string{"alertname": "../../evil"}, Alerts: []Alert{{}}}
	path, err := s.writeNote(p, "x")
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(path) != dir {
		t.Fatalf("note escaped folder: %s", path)
	}
}

// fakeModel answers every call with a finished triage note.
type fakeModel struct{}

func (fakeModel) New(context.Context, anthropic.MessageNewParams, ...option.RequestOption) (*anthropic.Message, error) {
	var m anthropic.Message
	err := json.Unmarshal([]byte(`{"id":"m","type":"message","role":"assistant","stop_reason":"end_turn",
		"content":[{"type":"text","text":"## Triage\n**Likely cause:** bad deploy\n**Confidence:** medium"}],
		"usage":{"input_tokens":10,"output_tokens":5}}`), &m)
	return &m, err
}

func TestFiringAlertGetsTriagedIntoNoteAndSlack(t *testing.T) {
	var slackBody string
	slack := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		slackBody = string(b)
	}))
	defer slack.Close()
	dir := t.TempDir()
	s := &server{notesDir: dir, slackURL: slack.URL, client: slack.Client(), now: time.Now,
		newAgent: func(w io.Writer) *agent.Agent {
			return &agent.Agent{Model: fakeModel{}, ModelID: "m", MaxTurns: 2, MaxToolsPerTurn: 1, Timeout: time.Second, Audit: w}
		}}
	payload, _ := os.ReadFile("testdata/alert.json")
	rec := httptest.NewRecorder()
	s.handleAlerts(rec, httptest.NewRequest(http.MethodPost, "/alerts", bytes.NewReader(payload)))
	s.wg.Wait()

	if rec.Code != http.StatusAccepted {
		t.Fatalf("status %d", rec.Code)
	}
	notes, _ := filepath.Glob(filepath.Join(dir, "*.md"))
	audits, _ := filepath.Glob(filepath.Join(dir, "*.audit.jsonl"))
	if len(notes) != 1 || len(audits) != 1 {
		t.Fatalf("notes=%v audits=%v", notes, audits)
	}
	note, _ := os.ReadFile(notes[0])
	if !strings.Contains(string(note), "**Likely cause:** bad deploy") || strings.Contains(string(note), "Pending") {
		t.Errorf("note not updated:\n%s", note)
	}
	if !strings.Contains(slackBody, "*Likely cause:* bad deploy") {
		t.Errorf("slack body = %s", slackBody)
	}
}
