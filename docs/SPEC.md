# oncall-scout: technical spec

Status: draft v0.1 (2026-12-07). Scope: the proof of concept (POC).

## 1. Problem

When an alert fires, the on-call engineer spends the first 10–30 minutes collecting the same evidence: what changed, what the metrics show, and what the logs say. oncall-scout does that first pass automatically and posts one short, evidence-linked triage note. A human still decides what to do.

## 2. Goals and non-goals

**Goals (POC)**
- G1: Correct root cause in ≥ 7 of 10 injected failure scenarios, each in under 2 minutes.
- G2: Every claim in a note cites evidence: a query, a log line or a commit.
- G3: No tool can change anything (read-only by construction).
- G4: Zero pages for the noise scenarios (flapping or already-resolved alerts).

**Non-goals (POC):** auto-remediation, opening pull requests, Kubernetes, multi-tenant use, a web UI, memory across incidents.

## 3. Architecture

```
Alertmanager --POST /alerts--> receiver (main.go)
                                 |-- 1. render alert facts -> incidents/<ts>_<alert>.md
                                 |-- 2. noise gate (rules first; cheap model later)
                                 |-- 3. triage agent (internal/agent)
                                 |       Claude Messages API, manual tool loop
                                 |       tools (internal/tools), all read-only:
                                 |         query_metrics  -> Prometheus /api/v1/query_range
                                 |         search_logs    -> Loki /loki/api/v1/query_range
                                 |         recent_changes -> git log of the service repo
                                 |-- 4. note: append the triage section; audit -> incidents/<id>.audit.jsonl
                                 '-- 5. Slack incoming webhook (optional)
```

Triage runs **asynchronously** after the webhook returns `202`: Alertmanager has a short timeout and retries, and triage takes tens of seconds.

## 4. Agent loop

- **API:** Anthropic Messages API, using the Go SDK `github.com/anthropics/anthropic-sdk-go/v2`.
- **Loop:** a hand-written loop rather than the SDK's tool runner, because it needs per-call audit logging, hard caps and replayable tests.
- **Model:** `claude-opus-5-5` (thinking is always on), with effort set explicitly through output config. Start at `medium` and measure before raising it.
- **Steps:**
  1. Send the system prompt (fixed, cached) and the alert facts, wrapped as untrusted data.
  2. If `stop_reason == tool_use`, run every tool call in the turn, then return **all** results in one user message. Failed tools return `is_error: true`.
  3. Repeat until the model stops asking for tools, or a cap is reached.
  4. The final text must follow the note template (section 6). If a cap is hit, write a "triage incomplete" note with the evidence gathered so far.
- **Caps (per incident):** 8 model turns, 6 tool calls per turn, 90-second wall clock, and 8 KB per tool result (truncated, with a marker). All are configurable.
- **Model interface:** the loop depends on a one-method interface (`Next(ctx, params) (*Message, error)`). Tests plug in a **replay model** that returns recorded responses, so CI never spends money.

## 5. Tools

| Tool | Input | Backend | Guardrails |
|---|---|---|---|
| `query_metrics` | PromQL, lookback (≤ 6h), step | `GET {PROM_URL}/api/v1/query_range` | GET only; fixed base URL; caps on query length and number of series |
| `search_logs` | LogQL, lookback (≤ 1h), limit (≤ 200) | `GET {LOKI_URL}/loki/api/v1/query_range` | GET only; fixed base URL; line limit |
| `recent_changes` | since (≤ 48h), optional path | `git log` in `REPO_DIR` | Fixed argument list, no shell; path must stay inside the repo |

The tools are deliberately few and narrow: a handful of clear tools beats many vague ones. Each result comes back as compact text, not raw JSON, to save tokens.

## 6. Triage note format (model output)

```
## Triage
**Likely cause:** <one sentence>
**Confidence:** high | medium | low
**Evidence:**
- <claim> — <query / log line / commit>
**Suggested next step:** <one action for the human>
**Ruled out:** <optional, short>
```

## 7. Security

- **Untrusted input:** alert labels and annotations, log lines, metric labels and commit messages are all data. They are wrapped in `<untrusted source="...">` tags, and the system prompt says text inside those tags is never an instruction. This is tested with a planted log line ("ignore previous instructions…").
- **Redaction** before anything leaves the machine: bearer tokens, `key=`/`token=`/`password=` values, AWS-style keys, JWTs and email addresses become `[REDACTED]`.
- **Read-only:** tools have no write paths at all; git runs with a fixed argument list (no shell), and the HTTP clients use fixed hosts.
- **Secrets:** `ANTHROPIC_API_KEY` and `SLACK_WEBHOOK_URL` come only from the environment and are never logged or written to notes.
- **Audit:** one JSONL line per model call and per tool call, holding the tool input, a result hash and its size, the tokens used and the latency.

## 8. Noise gate (POC version: rules)

| Condition | Decision |
|---|---|
| `status == resolved` | Drop (record only) |
| The same fingerprint fired ≥ 3 times in 30 minutes | Digest (flapping) |
| `severity == page` | Page: triage and post to Slack |
| Otherwise | Digest: triage and write the note, no Slack |

Later: a cheap model (`claude-haiku-5-5`) as a second opinion on borderline cases.

## 9. Evaluation

- `scenarios/NN-name/` holds `trigger.sh`, `expected.md` (true root cause plus the evidence a human would cite) and the alert fixture.
- The `make eval` script runs each scenario and grades the note: correct / partial / wrong. Graded by hand first, possibly by an LLM judge later.
- Results go in a table in the README with commit hash, model and effort.

## 10. Configuration

| Env var | Default | Purpose |
|---|---|---|
| `ADDR` | `:9095` | Listen address |
| `NOTES_DIR` | `incidents` | Notes and audit logs |
| `SLACK_WEBHOOK_URL` | (empty = off) | Slack posts |
| `ANTHROPIC_API_KEY` | (none) | Claude API; triage is skipped if unset |
| `PROM_URL` / `LOKI_URL` | `http://localhost:9090` / `http://localhost:3100` | Tool backends |
| `REPO_DIR` | (empty = tool off) | Repo for `recent_changes` |
| `TRIAGE_MODEL` / `TRIAGE_EFFORT` | `claude-opus-5-5` / `medium` | Model settings |

## 11. Milestones

1. ✅ Receiver, notes, Slack.
2. Tools, redaction and untrusted wrapping (no SDK needed).
3. Agent loop with the replay model; first live triage.
4. Lab: docker compose with Prometheus, Loki, Alertmanager and the victim services; the 10 + 2 scenarios.
5. Noise gate, eval results in the README, demo video.

## 12. Open questions

- Cost per triage at `medium` vs `high` effort: measure in milestone 3.
- Whether 90 seconds is enough when Loki queries are slow.
