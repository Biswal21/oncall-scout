# oncall-scout

An on-call triage agent in Go. When Prometheus Alertmanager fires an alert, oncall-scout gathers the evidence an on-call engineer would look at (metrics, logs, recent deploys) and writes **one short triage note**: likely root cause, confidence, and links to the evidence.

> Status: early. The webhook receiver, incident notes and Slack posts work. The LLM triage loop is in progress.

## Goals
- **Accurate:** scored against a set of injected failures with known root causes; results published here.
- **Safe:** read-only tools only; logs treated as untrusted input; secrets redacted before anything leaves the machine.
- **Quiet:** decides page / digest / drop, so humans only get paged when it matters.

## Run

```sh
go test ./...
SLACK_WEBHOOK_URL=https://hooks.slack.com/services/... go run .   # Slack is optional
curl -X POST localhost:9095/alerts -H 'Content-Type: application/json' -d @testdata/alert.json
```

Notes are written to `incidents/` (set `NOTES_DIR` to change it; `ADDR` changes the listen address, default `:9095`).

Point Alertmanager at it:

```yaml
receivers:
  - name: oncall-scout
    webhook_configs:
      - url: http://host.docker.internal:9095/alerts
```

## Roadmap
1. Webhook receiver, incident notes, Slack (done)
2. Agent loop with read-only tools: Prometheus, Loki, git history
3. Failure scenarios and a scored benchmark
4. Noise filter (page / digest / drop)
5. Discord notifier

## License
MIT
