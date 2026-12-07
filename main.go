// oncall-scout receives Alertmanager webhooks and writes one triage note per alert group.
// Phase 1: notes + optional Slack post. The LLM triage step comes next.
package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Alertmanager webhook payload (version "4").
type Payload struct {
	Version           string            `json:"version"`
	Status            string            `json:"status"`
	Receiver          string            `json:"receiver"`
	GroupKey          string            `json:"groupKey"`
	GroupLabels       map[string]string `json:"groupLabels"`
	CommonLabels      map[string]string `json:"commonLabels"`
	CommonAnnotations map[string]string `json:"commonAnnotations"`
	ExternalURL       string            `json:"externalURL"`
	Alerts            []Alert           `json:"alerts"`
}

type Alert struct {
	Status       string            `json:"status"`
	Labels       map[string]string `json:"labels"`
	Annotations  map[string]string `json:"annotations"`
	StartsAt     time.Time         `json:"startsAt"`
	EndsAt       time.Time         `json:"endsAt"`
	GeneratorURL string            `json:"generatorURL"`
	Fingerprint  string            `json:"fingerprint"`
}

type server struct {
	notesDir string
	slackURL string // empty = Slack off
	client   *http.Client
	now      func() time.Time
}

func main() {
	s := &server{
		notesDir: envOr("NOTES_DIR", "incidents"),
		slackURL: os.Getenv("SLACK_WEBHOOK_URL"),
		client:   &http.Client{Timeout: 10 * time.Second},
		now:      time.Now,
	}
	addr := envOr("ADDR", ":9095")
	http.HandleFunc("/alerts", s.handleAlerts)
	log.Printf("oncall-scout listening on %s (slack: %v)", addr, s.slackURL != "")
	log.Fatal(http.ListenAndServe(addr, nil))
}

func (s *server) handleAlerts(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	var p Payload
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&p); err != nil {
		http.Error(w, "bad payload: "+err.Error(), http.StatusBadRequest)
		return
	}
	if len(p.Alerts) == 0 {
		http.Error(w, "no alerts in payload", http.StatusBadRequest)
		return
	}
	note := renderNote(p, s.now())
	path, err := s.writeNote(p, note)
	if err != nil {
		log.Printf("write note: %v", err)
		http.Error(w, "could not write note", http.StatusInternalServerError)
		return
	}
	log.Printf("note written: %s", path)
	if s.slackURL != "" {
		// Slack failure must not lose the alert: the note is already on disk.
		if err := s.postSlack(slackText(p)); err != nil {
			log.Printf("slack: %v", err)
		}
	}
	w.WriteHeader(http.StatusAccepted)
}

func renderNote(p Payload, at time.Time) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# %s (%s)\n\n", alertName(p), p.Status)
	fmt.Fprintf(&b, "- Received: %s\n- Alerts in group: %d\n- Receiver: %s\n\n", at.Format(time.RFC3339), len(p.Alerts), p.Receiver)
	b.WriteString("## Triage\n\n_Not implemented yet (agent loop is the next milestone)._\n\n## Alerts\n\n")
	for _, a := range p.Alerts {
		fmt.Fprintf(&b, "### %s since %s\n\n", a.Status, a.StartsAt.Format(time.RFC3339))
		for _, k := range sortedKeys(a.Labels) {
			fmt.Fprintf(&b, "- `%s` = `%s`\n", k, a.Labels[k])
		}
		for _, k := range sortedKeys(a.Annotations) {
			fmt.Fprintf(&b, "- %s: %s\n", k, a.Annotations[k])
		}
		if a.GeneratorURL != "" {
			fmt.Fprintf(&b, "- Source: %s\n", a.GeneratorURL)
		}
		b.WriteString("\n")
	}
	return b.String()
}

var unsafeChars = regexp.MustCompile(`[^A-Za-z0-9_-]+`)

func (s *server) writeNote(p Payload, note string) (string, error) {
	if err := os.MkdirAll(s.notesDir, 0o755); err != nil {
		return "", err
	}
	// Alert names come from outside, so strip anything that could escape the folder.
	name := fmt.Sprintf("%s_%s.md", s.now().UTC().Format("20060102-150405"), unsafeChars.ReplaceAllString(alertName(p), "_"))
	path := filepath.Join(s.notesDir, name)
	return path, os.WriteFile(path, []byte(note), 0o644)
}

func slackText(p Payload) string {
	icon := ":rotating_light:"
	if p.Status == "resolved" {
		icon = ":white_check_mark:"
	}
	summary := p.CommonAnnotations["summary"]
	if summary == "" {
		summary = p.Alerts[0].Annotations["summary"]
	}
	return fmt.Sprintf("%s *%s* (%s, %d alert(s))\n%s\n_Triage: coming soon_", icon, alertName(p), p.Status, len(p.Alerts), summary)
}

func (s *server) postSlack(text string) error {
	body, _ := json.Marshal(map[string]string{"text": text})
	resp, err := s.client.Post(s.slackURL, "application/json", bytes.NewReader(body))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("slack returned %s", resp.Status)
	}
	return nil
}

func alertName(p Payload) string {
	for _, m := range []map[string]string{p.CommonLabels, p.GroupLabels, p.Alerts[0].Labels} {
		if n := m["alertname"]; n != "" {
			return n
		}
	}
	return "unknown-alert"
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}
