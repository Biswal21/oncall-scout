// oncall-scout receives Alertmanager webhooks, writes one note per alert group,
// and (when ANTHROPIC_API_KEY is set) runs a read-only triage agent on firing alerts.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"

	"github.com/Biswal21/oncall-scout/internal/agent"
	"github.com/Biswal21/oncall-scout/internal/tools"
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
	// newAgent builds a triage agent that writes its audit log to w. nil = triage off.
	newAgent func(w io.Writer) *agent.Agent
	wg       sync.WaitGroup // running triages
}

func main() {
	s := &server{
		notesDir: envOr("NOTES_DIR", "incidents"),
		slackURL: os.Getenv("SLACK_WEBHOOK_URL"),
		client:   &http.Client{Timeout: 10 * time.Second},
		now:      time.Now,
	}
	if os.Getenv("ANTHROPIC_API_KEY") != "" {
		client := anthropic.NewClient() // reads ANTHROPIC_API_KEY
		toolset := tools.All(tools.Config{
			PromURL: envOr("PROM_URL", "http://localhost:9090"),
			LokiURL: envOr("LOKI_URL", "http://localhost:3100"),
			RepoDir: os.Getenv("REPO_DIR"),
		})
		s.newAgent = func(w io.Writer) *agent.Agent {
			return &agent.Agent{
				Model:   &client.Messages,
				ModelID: envOr("TRIAGE_MODEL", "claude-opus-5-5"),
				Effort:  anthropic.OutputConfigEffort(envOr("TRIAGE_EFFORT", "medium")),
				Tools:   toolset, MaxTurns: 8, MaxToolsPerTurn: 6, Timeout: 90 * time.Second, Audit: w,
			}
		}
	}
	addr := envOr("ADDR", ":9095")
	http.HandleFunc("/alerts", s.handleAlerts)
	log.Printf("oncall-scout listening on %s (slack: %v, triage: %v)", addr, s.slackURL != "", s.newAgent != nil)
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
	path, err := s.writeNote(p, renderNote(p, s.now()))
	if err != nil {
		log.Printf("write note: %v", err)
		http.Error(w, "could not write note", http.StatusInternalServerError)
		return
	}
	log.Printf("note written: %s", path)
	if s.newAgent != nil && p.Status == "firing" {
		// Triage takes tens of seconds; Alertmanager would time out and retry, so answer now.
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			s.triage(p, path)
		}()
	} else {
		s.notifySlack(slackText(p, ""))
	}
	w.WriteHeader(http.StatusAccepted)
}

func (s *server) triage(p Payload, notePath string) {
	auditPath := strings.TrimSuffix(notePath, ".md") + ".audit.jsonl"
	audit, err := os.Create(auditPath)
	if err != nil {
		log.Printf("audit log: %v", err)
		return
	}
	defer audit.Close()
	res, err := s.newAgent(audit).Triage(context.Background(), renderAlerts(p))
	if err != nil {
		log.Printf("triage %s: %v", notePath, err)
	}
	section := fmt.Sprintf("%s\n\n_Turns: %d, tokens in/out: %d/%d, audit: %s_",
		res.Note, res.Turns, res.InputTokens, res.OutputTokens, filepath.Base(auditPath))
	note, err := os.ReadFile(notePath)
	if err == nil {
		err = os.WriteFile(notePath, []byte(strings.Replace(string(note), pendingTriage, section, 1)), 0o644)
	}
	if err != nil {
		log.Printf("update note: %v", err)
	}
	s.notifySlack(slackText(p, res.Note))
}

const pendingTriage = "## Triage\n\n_Pending, or triage is off (set ANTHROPIC_API_KEY)._"

func renderNote(p Payload, at time.Time) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# %s (%s)\n\n", alertName(p), p.Status)
	fmt.Fprintf(&b, "- Received: %s\n- Alerts in group: %d\n- Receiver: %s\n\n", at.Format(time.RFC3339), len(p.Alerts), p.Receiver)
	b.WriteString(pendingTriage + "\n\n")
	b.WriteString(renderAlerts(p))
	return b.String()
}

// renderAlerts is the alert evidence: written to the note and given to the agent (as untrusted data).
func renderAlerts(p Payload) string {
	var b strings.Builder
	b.WriteString("## Alerts\n\n")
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

func slackText(p Payload, triage string) string {
	icon := ":rotating_light:"
	if p.Status == "resolved" {
		icon = ":white_check_mark:"
	}
	summary := p.CommonAnnotations["summary"]
	if summary == "" {
		summary = p.Alerts[0].Annotations["summary"]
	}
	msg := fmt.Sprintf("%s *%s* (%s, %d alert(s))\n%s", icon, alertName(p), p.Status, len(p.Alerts), summary)
	if triage != "" {
		// Slack mrkdwn uses *bold*, not **bold**, and has no headings.
		t := strings.ReplaceAll(strings.Replace(triage, "## Triage\n", "", 1), "**", "*")
		if len(t) > 2500 {
			t = t[:2500] + "\n…"
		}
		msg += "\n\n" + t
	}
	return msg
}

// notifySlack never fails the request: the note on disk is the record.
func (s *server) notifySlack(text string) {
	if s.slackURL == "" {
		return
	}
	if err := s.postSlack(text); err != nil {
		log.Printf("slack: %v", err)
	}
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
