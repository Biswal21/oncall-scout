package main

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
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
