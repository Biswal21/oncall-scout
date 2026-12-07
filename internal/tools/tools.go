// Package tools holds the agent's read-only tools. None of them can change anything.
package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Tool is what the agent loop needs: a name, a JSON schema for the model, and a runner.
type Tool struct {
	Name        string
	Description string
	Schema      map[string]interface{} // JSON Schema "properties"
	Required    []string
	Run         func(ctx context.Context, input json.RawMessage) (string, error)
}

type Config struct {
	PromURL string
	LokiURL string
	RepoDir string // empty disables recent_changes
	Client  *http.Client
	Now     func() time.Time
}

// All returns the enabled tools.
func All(c Config) []Tool {
	if c.Client == nil {
		c.Client = &http.Client{Timeout: 20 * time.Second}
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	ts := []Tool{queryMetrics(c), searchLogs(c)}
	if c.RepoDir != "" {
		ts = append(ts, recentChanges(c))
	}
	return ts
}

func queryMetrics(c Config) Tool {
	return Tool{
		Name:        "query_metrics",
		Description: "Run a PromQL range query against Prometheus. Returns each series' labels with min, max and last value. Use it to check error rates, latency, saturation and when a change started.",
		Schema: map[string]interface{}{
			"query":            map[string]interface{}{"type": "string", "description": "PromQL expression"},
			"lookback_minutes": map[string]interface{}{"type": "integer", "description": "How far back to look, 5-360. Default 60."},
		},
		Required: []string{"query"},
		Run: func(ctx context.Context, raw json.RawMessage) (string, error) {
			var in struct {
				Query    string `json:"query"`
				Lookback int    `json:"lookback_minutes"`
			}
			if err := json.Unmarshal(raw, &in); err != nil {
				return "", err
			}
			if in.Query == "" || len(in.Query) > 1000 {
				return "", errors.New("query must be 1-1000 characters")
			}
			lb := clamp(in.Lookback, 5, 360, 60)
			end := c.Now()
			start := end.Add(-time.Duration(lb) * time.Minute)
			q := url.Values{
				"query": {in.Query},
				"start": {strconv.FormatInt(start.Unix(), 10)},
				"end":   {strconv.FormatInt(end.Unix(), 10)},
				"step":  {strconv.Itoa(lb)}, // lb*60s / 60 points = lb seconds
			}
			var resp struct {
				Status string `json:"status"`
				Error  string `json:"error"`
				Data   struct {
					Result []struct {
						Metric map[string]string `json:"metric"`
						Values [][2]interface{}  `json:"values"`
					} `json:"result"`
				} `json:"data"`
			}
			if err := getJSON(ctx, c.Client, c.PromURL+"/api/v1/query_range?"+q.Encode(), &resp); err != nil {
				return "", err
			}
			if resp.Status != "success" {
				return "", fmt.Errorf("prometheus: %s", resp.Error)
			}
			var b strings.Builder
			fmt.Fprintf(&b, "%d series over the last %dm\n", len(resp.Data.Result), lb)
			for i, s := range resp.Data.Result {
				if i == 15 {
					fmt.Fprintf(&b, "... %d more series omitted\n", len(resp.Data.Result)-15)
					break
				}
				lo, hi, last := summarize(s.Values)
				fmt.Fprintf(&b, "%s min=%s max=%s last=%s\n", labels(s.Metric), lo, hi, last)
			}
			return Untrusted("prometheus", b.String()), nil
		},
	}
}

func searchLogs(c Config) Tool {
	return Tool{
		Name:        "search_logs",
		Description: "Run a LogQL query against Loki and return matching log lines, newest first. Use it to find errors, stack traces and the first time a problem appeared.",
		Schema: map[string]interface{}{
			"query":            map[string]interface{}{"type": "string", "description": `LogQL, e.g. {service="orders"} |= "error"`},
			"lookback_minutes": map[string]interface{}{"type": "integer", "description": "5-60. Default 30."},
			"limit":            map[string]interface{}{"type": "integer", "description": "Max lines, 1-200. Default 50."},
		},
		Required: []string{"query"},
		Run: func(ctx context.Context, raw json.RawMessage) (string, error) {
			var in struct {
				Query    string `json:"query"`
				Lookback int    `json:"lookback_minutes"`
				Limit    int    `json:"limit"`
			}
			if err := json.Unmarshal(raw, &in); err != nil {
				return "", err
			}
			if in.Query == "" || len(in.Query) > 1000 {
				return "", errors.New("query must be 1-1000 characters")
			}
			end := c.Now()
			start := end.Add(-time.Duration(clamp(in.Lookback, 5, 60, 30)) * time.Minute)
			q := url.Values{
				"query":     {in.Query},
				"start":     {strconv.FormatInt(start.UnixNano(), 10)},
				"end":       {strconv.FormatInt(end.UnixNano(), 10)},
				"limit":     {strconv.Itoa(clamp(in.Limit, 1, 200, 50))},
				"direction": {"backward"},
			}
			var resp struct {
				Status string `json:"status"`
				Data   struct {
					Result []struct {
						Stream map[string]string `json:"stream"`
						Values [][2]string       `json:"values"`
					} `json:"result"`
				} `json:"data"`
			}
			if err := getJSON(ctx, c.Client, c.LokiURL+"/loki/api/v1/query_range?"+q.Encode(), &resp); err != nil {
				return "", err
			}
			var b strings.Builder
			n := 0
			for _, s := range resp.Data.Result {
				for _, v := range s.Values {
					ns, _ := strconv.ParseInt(v[0], 10, 64)
					fmt.Fprintf(&b, "%s %s %s\n", time.Unix(0, ns).UTC().Format(time.RFC3339), labels(s.Stream), v[1])
					n++
				}
			}
			if n == 0 {
				b.WriteString("no matching log lines\n")
			}
			return Untrusted("loki", b.String()), nil
		},
	}
}

func recentChanges(c Config) Tool {
	return Tool{
		Name:        "recent_changes",
		Description: "List recent git commits (hash, time, author, subject, files) in the service repository. Use it to check whether a deploy or config change lines up with the alert.",
		Schema: map[string]interface{}{
			"since_hours": map[string]interface{}{"type": "integer", "description": "1-48. Default 24."},
			"path":        map[string]interface{}{"type": "string", "description": "Optional sub-path inside the repo to filter on."},
		},
		Run: func(ctx context.Context, raw json.RawMessage) (string, error) {
			var in struct {
				Since int    `json:"since_hours"`
				Path  string `json:"path"`
			}
			if err := json.Unmarshal(raw, &in); err != nil {
				return "", err
			}
			args := []string{"-C", c.RepoDir, "log", "-n", "30", "--date=iso-strict", "--name-only",
				"--pretty=format:%h %ad %an: %s",
				fmt.Sprintf("--since=%d hours ago", clamp(in.Since, 1, 48, 24))}
			if in.Path != "" {
				p := filepath.Clean(in.Path)
				if filepath.IsAbs(p) || p == ".." || strings.HasPrefix(p, ".."+string(filepath.Separator)) || strings.HasPrefix(p, "-") {
					return "", errors.New("path must be relative and inside the repo")
				}
				args = append(args, "--", p)
			}
			// Fixed argument list, no shell: the model cannot inject flags or commands.
			out, err := exec.CommandContext(ctx, "git", args...).Output()
			if err != nil {
				return "", fmt.Errorf("git log: %w", err)
			}
			if len(out) == 0 {
				out = []byte("no commits in that window")
			}
			return Untrusted("git", string(out)), nil
		},
	}
}

func getJSON(ctx context.Context, client *http.Client, u string, v interface{}) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("%s: %s", resp.Status, strings.TrimSpace(string(body[:minInt(len(body), 300)])))
	}
	return json.Unmarshal(body, v)
}

func summarize(values [][2]interface{}) (lo, hi, last string) {
	if len(values) == 0 {
		return "-", "-", "-"
	}
	var min, max float64
	seen := false
	for _, v := range values {
		s, _ := v[1].(string)
		f, err := strconv.ParseFloat(s, 64)
		if err != nil {
			continue
		}
		if !seen || f < min {
			min = f
		}
		if !seen || f > max {
			max = f
		}
		seen = true
	}
	l, _ := values[len(values)-1][1].(string)
	return strconv.FormatFloat(min, 'g', 4, 64), strconv.FormatFloat(max, 'g', 4, 64), l
}

func labels(m map[string]string) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = k + "=" + strconv.Quote(m[k])
	}
	return "{" + strings.Join(parts, ",") + "}"
}

func clamp(v, lo, hi, def int) int {
	if v == 0 {
		return def
	}
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
