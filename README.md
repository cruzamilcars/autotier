# autotier

[![CI](https://github.com/cruzamilcars/autotier/actions/workflows/ci.yml/badge.svg)](https://github.com/cruzamilcars/autotier/actions/workflows/ci.yml)
[![Go](https://img.shields.io/badge/go-1.27+-blue.svg)](https://go.dev)
[![License: MIT](https://img.shields.io/badge/license-MIT-green.svg)](LICENSE)

**LLM model router for AI coding agents: cheap model first, escalate only on failure.**
Classifies prompt complexity in under 2 ms (no extra LLM call), routes to the
cheapest capable tier, escalates one rung when the quality gate fails, and learns
per-domain routing with Thompson Sampling. Single static binary, zero Go
dependencies, offline-compilable.

## Why it exists

In OpenCode, Claude Code, Codex, Cursor, Aider, Cline, and Windsurf you pick one
model by hand and pay frontier prices for work a cheaper model handles fine.
autotier inserts a capable orchestrator → cheap workers → capable judge pipeline
in front of your agents: trivial tasks cost a fraction, critical tasks still get
the frontier model, and the routing improves with use.

## Key features

- **Rule-based classifier (<2 ms)** — complexity score 0–1 from stacked keywords
  and stakes signals; no LLM call, no latency penalty.
- **Three tiers** — `haiku-tier` (cheap), `balanced-tier`, `frontier-tier`, with
  per-tier timeouts and quality gates (`too_short`, `hedging`, `tests_failed`).
- **Cascade escalation** — one rung at a time, max 2 escalations; the quality
  floor always wins over the cost ceiling (`budget_exceeded=true` instead of
  degrading to an incapable model).
- **Thompson Sampling bandit** — one arm per `tier|domain` with an optimistic
  `Beta(2,1)` prior: cheap arms are explored first, evidence (≥ `min pulls`)
  can promote a tier down (`learned-cheaper`) or up (`learned-escalate`).
  Empty learn state = deterministic cold start (the eval suite never moves).
- **Universal proxy** - OpenAI-compatible (`/v1/chat/completions`,
  `/v1/responses`, `/v1/models`) and Anthropic-native (`/v1/messages`,
  `/v1/messages/count_tokens`) with real SSE streaming, response cache,
  request bodies capped at 4 MiB (explicit `413`), and JSONL cost logs.
  Sampling params (`temperature`, `top_p`, `seed`, `stop`, penalties,
  `user`, `parallel_tool_calls`, `logprobs`, `top_logprobs`, `logit_bias`,
  `verbosity`) pass through raw and are part of the response cache key.
  `n` (number of alternatives) is supported too: `n=1` or omitted is the
  default; `n > 1` non-streaming returns all choices from the upstream
  (quality gate and cost evaluate choice 0, the canonical one) and
  `n > 1` streaming is delivered as a raw passthrough of the indexed
  deltas.
- **Native adapters** — per-agent models for harnesses that support them;
  proxy for closed systems. Templates under `adapters/`.
- **MCP server** — `autotier mcp serve` (stdio): `route_decide`, `agent_call`,
  `cost_status` for any MCP-capable harness.
- **Cost accounting** — `autotier status` reports cost, `savings_pct` vs an
  all-frontier baseline, escalations, and pass rate per agent.
- **Benchmark catalog with provenance** — SWE-bench Verified, GPQA Diamond,
  MMMU, OCRBench ingested from `internal/bench/data/` (source, date, URL,
  weight; age-decayed with a 180-day half-life). Nothing applies without
  `bench import --write`.

## Architecture

```mermaid
flowchart LR
    A[Agent request] --> B[Classifier <2ms<br/>rules, no LLM]
    B --> C[Policy<br/>complexity x capability x mode]
    C --> D[Provider resolver<br/>healthy/quotas first, circuit-breaker]
    D --> E[Executor<br/>cheap tier first]
    E --> F{Quality gate}
    F -->|pass| G[JSONL log → status]
    F -->|fail| E
    E -.->|+1 rung, max 2| E
```

Two integration paths:

- **Native adapters** — the subagent owns its model, so its cache stays
  isolated. Supported where the harness allows per-agent models.
- **Proxy** — the only path for closed systems and anything OpenAI- or
  Anthropic-compatible.

Full design: [`docs/ARCHITECTURE.md`](docs/ARCHITECTURE.md).

## Installation

```bash
go install github.com/cruzamilcars/autotier/cmd/autotier@latest
# or grab a binary from Releases (windows/linux/mac) and put it on your PATH

autotier doctor   # verifies it is really deciding, not just proxying
```

## Quick start (no API keys required)

```bash
# Eval suite — deterministic cold start, must be 6/6
go run ./cmd/autotier eval --suite evals/suite.yaml
# 6/6 pass (mode=cost)

# Named-agent orchestration
go run ./cmd/autotier agent call orchestrator "Prepare the login change @explore @judge"
# @orchestrator [haiku-tier] c=0.20 ... savings=80%
#   → @explore [haiku-tier] ...
#   → @judge [frontier-tier] ...

# Deterministic mock proxy
go run ./cmd/autotier proxy --port 4000 --mock
curl localhost:4000/v1/chat/completions -d '{"model":"auto","messages":[{"role":"user","content":"find where login is defined"}]}'
# {"autotier":{"tier":"haiku-tier",...,"savings_pct":80,...}}

go run ./cmd/autotier status   # cost, savings_pct, escalations, per agent
```

### CLI reference

```text
autotier <init|proxy|status|eval|agent|learn|bench|mcp|route|doctor> [flags]
  init   --system ... --out DIR [--force] [--with-agents] [--agents-dir agents]
  proxy  --port 4000 [--upstream URL] [--api-key KEY|$AUTOTIER_API_KEY] [--mock]
         [--log autotier.log.jsonl] [--mode cost|balance|intelligence]
         [--agents-dir agents] [--learn learn.json]
  status --log autotier.log.jsonl
  eval   --suite evals/suite.yaml --mode cost|balance|intelligence
  agent  list|show <name>|call <name> "task @other" [--context f] [--to other] [--learn f]
  learn  status|reset [--learn learn.json]
  bench  report|import [--bench-dir internal/bench/data] [--write]
  route  [--mode cost] [--deny ...] [--min-tier ...] [--pin ...] [--max-cost N] [--learn f] "prompt"
  doctor [--proxy URL] [--agents-dir agents]
```

Flags go **before** positional arguments (stdlib flag parser limitation).

## Agent compatibility

| System | Integration |
|---|---|
| **OpenCode** | Custom provider pointed at the proxy (verified end-to-end) + `agent.<id>.model`, `small_model` — `autotier init --system opencode` |
| **Claude Code** | Exported subagents (`model: haiku/sonnet/opus/inherit`) + proxy `/v1/messages` — `autotier init --system claude-code` |
| **Codex CLI** | Via proxy (`/v1/responses`, the 2026 Responses API standard) with `OPENAI_BASE_URL` |
| Cursor | Open replica of the closed Auto Router (Cost/Balance/Intelligence) |
| Cline | Plan/Act/Ask modes + proxy |
| Windsurf Cascade | Via proxy (Kimi dialect switching included) |
| Aider | `--model/--editor-model/--weak-model` + `OPENAI_BASE_URL` at the proxy |
| DeepSeek Harness | Plugin `dsh-plugin-autotier` (`plugins/`, tools `autotier_route/call/status`) |
| Any MCP harness | `autotier mcp serve` (stdio): `route_decide`, `agent_call`, `cost_status` |
| Antigravity, Kimi | Via OpenAI-compatible proxy |

### Claude Code setup

```bash
autotier init --system claude-code --out .claude
```

Exports subagents with explicit tiers in frontmatter (`model: haiku/sonnet/
opus/inherit`) and wires `/v1/messages` through the proxy — Anthropic-native
SSE (`message_start`, `content_block_delta`, `message_stop`) plus
`/v1/messages/count_tokens`, which the Anthropic SDKs call before long contexts.

### Codex setup

Point Codex at the proxy and let `model: auto` resolve per request:

```bash
autotier proxy --port 4000 --upstream https://api.openai.com/v1
export OPENAI_BASE_URL=http://localhost:4000/v1
export OPENAI_API_KEY=$AUTOTIER_API_KEY
```

### OpenCode setup

```json
{
  "$schema": "https://opencode.ai/config.json",
  "model": "autotier/auto",
  "small_model": "autotier/auto"
}
```

Add the proxy as a custom provider (`autotier init --system opencode` writes
`opencode.json.example`). Verified with a real `opencode run`.

### How Thompson Sampling routing works

1. Every outcome (quality pass without escalation = success) is recorded into
   an arm keyed `tier|domain` in `learn.json`.
2. Each arm starts at `Beta(2,1)` — optimistic, so unproven cheap tiers get
   explored first.
3. On each request the router samples each arm's success probability; with
   enough pulls (≥ min pulls) and evidence, it can move a domain to a cheaper
   tier (`learned-cheaper`) or escalate it (`learned-escalate`).
4. With no learn file or no evidence, deterministic rules rule — cold start is
   stable and the eval suite result is reproducible.

Inspect or reset at any time: `autotier learn status` / `autotier learn reset`.

## Modes

| Mode | Quality floor | Bias |
|---|---|---|
| `cost` | 6 | cheap-and-good-enough |
| `balance` | 7 | balanced daily driver |
| `intelligence` | 8 | frontier where decisions matter |

## Configuration

Precedence: **flag > env > `autotier.yaml` > default**. Copy
[`autotier.yaml.example`](autotier.yaml.example) to `autotier.yaml`:

```yaml
port: 4000
mode: cost
log: autotier.log.jsonl
# upstream: https://api.openrouter.ai/v1
rate-limit: 240
cache-max: 4096
log-max-mb: 50
timeout-haiku: 30
timeout-balanced: 60
timeout-frontier: 180
# min-tier: balanced
# deny: frontier-tier
```

Environment variables:

| Variable | Purpose |
|---|---|
| `AUTOTIER_API_KEY` | Upstream provider key (preferred over config; never commit it) |
| `AUTOTIER_PROXY_KEY` | Key clients must present to use the proxy |
| `AUTOTIER_RATE_LIMIT` | Override `rate-limit` |
| `AUTOTIER_LOG_MAX_MB` | Override `log-max-mb` |
| `AUTOTIER_QUIET` | Suppress console output |
| `AUTOTIER_DUMP` | Debug dump |
| `OPENAI_API_KEY` | Fallback upstream key |

## Development

```bash
gofmt -l .          # must be empty
go vet ./...
go test -count=1 ./...
go run ./cmd/autotier eval --suite evals/suite.yaml   # 6/6
```

The CI runs all of it, plus `govulncheck`. Every harness-compatibility fix
ships with a regression test (see `internal/proxy/proxy_test.go`).

## Contributing

PRs and issues are welcome — see [`CONTRIBUTING.md`](CONTRIBUTING.md). Highest
impact:

1. New or updated adapters (`internal/adapters/` + `adapters/`) — include how
   you verified them.
2. Benchmark sources (`internal/bench/data/*.yaml`) — every number needs a
   source; unsourced data is rejected.
3. Eval cases (`evals/suite.yaml`) — must pass in `cost` mode with no learn
   state (deterministic cold start).

Rules: stdlib only (zero dependencies), no secrets in the repo.

## License

[MIT](LICENSE)

## Related Open-Source Projects

- [huntdeck](https://github.com/cruzamilcars/huntdeck) — tactical terminal for IOC investigation across MCP threat-intel providers.
- [netfix](https://github.com/cruzamilcars/netfix) — lightweight local network diagnostics and repair for Windows/macOS.
