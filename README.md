# oncall-scout

An on-call triage agent in Go. When Prometheus Alertmanager fires an alert, oncall-scout gathers the evidence an on-call engineer would look at (metrics, logs, recent deploys) and writes **one short triage note**: likely root cause, confidence, and links to the evidence.

> Status: early. Receiver, notes, Slack and the triage agent loop work (tested with recorded responses); the lab with real failure scenarios is next.

## Goals
- **Accurate:** scored against a set of injected failures with known root causes; results published here.
- **Safe:** read-only tools only; logs treated as untrusted input; secrets redacted before anything leaves the machine.
- **Quiet:** decides page / digest / drop, so humans only get paged when it matters.

## Run

```sh
go test ./...
SLACK_WEBHOOK_URL=... ANTHROPIC_API_KEY=... go run .   # both optional; see docs/SPEC.md for all settings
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
2. Agent loop with read-only tools: Prometheus, Loki, git history (done)
3. Failure scenarios and a scored benchmark
4. Noise filter (page / digest / drop)
5. Discord notifier

## License
MIT
