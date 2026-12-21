# autotier

[![CI](https://github.com/cruzamilcars/autotier/actions/workflows/ci.yml/badge.svg)](https://github.com/cruzamilcars/autotier/actions/workflows/ci.yml)
[![Go](https://img.shields.io/badge/go-1.26+-blue.svg)](https://go.dev)
[![License: MIT](https://img.shields.io/badge/license-MIT-green.svg)](LICENSE)

**80% de ahorro en tareas triviales de agentes de código, sin perder calidad.**
Clasifica complejidad en <2ms (sin llamada LLM extra), rutea al modelo barato
primero y escala solo si falla. Aprende con Thompson Sampling. Verificado con
eval suite 6/6 y loop real contra OpenCode.

## Instalación

```bash
go install github.com/cruzamilcars/autotier/cmd/autotier@latest
# o descarga el binario de Releases (windows/linux/mac) y ponlo en tu PATH
autotier doctor   # verifica que decide de verdad
```

> Problema: en OpenCode, Claude Code, Codex, Cursor, Cline, Windsurf, Aider
> debes elegir el modelo a mano — pagas frontier donde un barato resuelve igual.
> Solución: `orquestador capaz -> workers baratos -> juez capaz`, automático.

## Sistemas soportados

| Sistema | Cómo se integra |
|---|---|
| OpenCode | Provider custom al proxy (verificado end-to-end) + `agent.<id>.model`, `small_model` |
| Claude Code | Subagentes exportados (`model: haiku/sonnet/opus/inherit`) + proxy `/v1/messages` |
| DeepSeek Harness | Plugin `dsh-plugin-autotier` (`plugins/`, tools `autotier_route/call/status`) |
| Cualquier harness MCP | `autotier mcp serve` (stdio): `route_decide`, `agent_call`, `cost_status` |
| Cursor | Réplica abierta del Auto Router (Cost/Balance/Intelligence) |
| Cline | Modos Plan/Act/Ask + proxy |
| Windsurf Cascade | Vía proxy (dialectos Kimi switching incluidos) |
| Aider | `--model/--editor-model/--weak-model` + `OPENAI_BASE_URL` al proxy |
| Codex CLI, Antigravity, Kimi | Vía proxy OpenAI-compatible |

## Quickstart (2 minutos, sin API keys)

```bash
go run ./cmd/autotier eval --suite evals/suite.yaml
# 6/6 pass (mode=cost)

go run ./cmd/autotier agent call orchestrator "Prepara el cambio de login @explore @judge"
# @orchestrator [haiku-tier] c=0.20 ... ahorro=80%
#   └─ @explore [haiku-tier] ...
#   └─ @judge [frontier-tier] ...

go run ./cmd/autotier proxy --port 4000   # mock determinista
curl localhost:4000/v1/chat/completions -d '{"model":"auto","messages":[{"role":"user","content":"busca donde se define login"}]}'
# {"autotier":{"tier":"haiku-tier",...,"savings_pct":80,...}}

go run ./cmd/autotier status              # costos, savings_pct, escalations, por agente
```

OpenCode contra el proxy (verificado con `opencode run` real):

```json
{ "$schema": "https://opencode.ai/config.json",
  "model": "autotier/auto", "small_model": "autotier/auto",
  "provider": { "autotier": {
    "npm": "@ai-sdk/openai-compatible", "name": "Autotier (local)",
    "options": { "baseURL": "http://127.0.0.1:4000/v1" },
    "models": { "auto": { "name": "Autotier Auto",
      "limit": { "context": 200000, "output": 65536 } } } } } }
```

## Control: activar, verificar, vetar, detener

**Activar / desactivar.** Autotier no se mete solo: solo decide cuando el
tráfico pasa por él. Activar = apuntar el harness al proxy (`baseURL`,
`OPENAI_BASE_URL`, provider custom) o invocar `agent call`. Desactivar =
quitar esa config y volver a tu modelo directo. Nada queda residente salvo
el proceso `proxy` que tú levantaste (Ctrl-C lo baja).

**¿Hace algo de verdad o es pantalla?** Tres pruebas sin gastar un dólar:

```bash
autotier route "tu prompt real"     # dry-run: que decidiría y por qué, $0
autotier route --pin frontier-tier "tu prompt"  # previsualiza tier forzado ($0, no entrena)
autotier doctor --proxy URL         # PASS/FAIL: proxy, modelos, ruteo con ahorro
autotier status                     # ahorro_vs_frontera, quality pass, decisor por request
```

Cada respuesta trae `tier`, `decider` (rules|learn|pin|cache) y `savings_pct`.
Si `savings_pct` es ~0 o `quality pass` < 100% sostenido, no te está ayudando:
apágalo y abre un issue con el log.

**Vetar un modelo (antes y durante).** `--deny` en proxy/agent/MCP/route,
o headers `X-Autotier-Deny` / campo `deny` por request. Si el veto no deja
alternativa, **falla cerrado con error** — nunca corre un tier prohibido en
silencio, ni siquiera por escalación del cascade. `--pin` en proxy/agent/route (o `X-Autotier-Pin`/campo `pin`)`
fuerza un tier exacto para ese request; lo pineado no entrena al bandit.
En `/v1/messages` (Anthropic: Claude Code, Cline, Windsurf) `pin`, `deny` y
`tests_failed` viajan en el cuerpo igual que en `/v1/chat/completions`.
`content` acepta string o array de bloques (`text`/`image`/`document`/
`tool_use`/`tool_result`) y `system` viaja top-level (string o bloques);
la senal multimodal clasifica igual que en OpenAI.
En `/v1/chat/completions` `content` tambien acepta array de partes
(`text`/`image_url`; el payload de imagen no cuenta como tokens) y los
mensajes `role=system` alimentan la clasificacion igual que `system` en
Anthropic. Partes/bloques futuros se ignoran sin 400.
Lo agentico tambien clasifica: `tools` top-level, `tool_calls` y mensajes
`role=tool` (OpenAI) o bloques `tool_use`/`tool_result` (Anthropic) suman
+0.15 de complejidad como `[image]` — un loop con herramientas no rutea
como prompt simple. `max_completion_tokens` manda sobre el deprecado
`max_tokens` para el presupuesto (`tool_choice`, `reasoning_effort`,
`response_format`, `thinking` se aceptan sin 400).
El pin de agente fijo siempre gana sobre learn.

**¿Puedo pararlo a mitad?** En CLI sí (Ctrl-C, es tu proceso). En proxy cada
request es corto: el control real es por-request (pin/deny/`max_cost_usd`),
no un botón de pánico — diseñado así a propósito: sin estado a medio correr
que corromper.

## Agentes nombrados

```bash
go run ./cmd/autotier agent list
go run ./cmd/autotier agent call --to judge explore "lista los archivos de auth"  # handoff
go run ./cmd/autotier init --system claude-code --with-agents --out . --force    # exporta @mencionables
```

Define los tuyos en `agents/*.md` (frontmatter: tier, delegates, max_steps).
Tier fijo = pin exacto; `auto` = decide el router. Delegar fuera de la
allowlist falla con error (no silencioso). Flags antes de posicionales.

## Aprendizaje (Thompson Sampling)

```bash
go run ./cmd/autotier proxy --learn learn.json              # aprende de cada outcome
go run ./cmd/autotier learn status --learn learn.json       # brazos tier|dominio: pulls, wins, media
```

Sin evidencia mandan las reglas (cold start determinista, el eval no cambia).
Con >=5 muestras el router baja (`learned-cheaper`) o sube (`learned-escalate`)
de tier; el pin de agente fijo siempre gana. Ver `CHANGELOG.md` por evidencia.

## Upstream real

```bash
go run ./cmd/autotier proxy --upstream https://api.openrouter.ai/v1 --api-key $env:OPENROUTER_KEY --mock=false
# o env AUTOTIER_API_KEY / OPENAI_API_KEY
```

## Seguridad

```bash
# Auth del gateway (recomendado si el puerto no es solo loopback):
go run ./cmd/autotier proxy --proxy-key $env:AUTOTIER_PROXY_KEY
# o env AUTOTIER_PROXY_KEY. Los clientes mandan: Authorization: Bearer <key>
```

Sin `--proxy-key` el gateway queda abierto — expón solo en `127.0.0.1`.
Con la key seteada, todo `/v1/*` exige `Authorization: Bearer` (fail-closed,
comparación constant-time); `/healthz` queda abierto para probes.

## Rate limit

```bash
go run ./cmd/autotier proxy --rate-limit 120   # 120 req/min (token bucket)
# env AUTOTIER_RATE_LIMIT. 0 = default 240; negativo = off
```

Token bucket global: frena el brute-force de la proxy key y el flood
anónimo antes de que agoten cuota upstream. 429 con `Retry-After`;
`/healthz` no pasa por el bucket.

## Cache de routing

El cache exacta (misma señal → misma decisión) viene con techo de memoria:
default 4096 entradas, desalojo del ~25% más viejo al superarlo.

```bash
go run ./cmd/autotier proxy --cache-max 8192   # techo en entradas
# env AUTOTIER_CACHE_MAX. 0 = default 4096; negativo = sin techo (evitar)
```

## Rotación de log

```bash
go run ./cmd/autotier proxy --log-max-mb 25   # techo del JSONL en MB
# env AUTOTIER_LOG_MAX_MB. 0 = default 50 MB; negativo = sin rotación (evitar)
```

Al superar el techo rota a `<log>.1` (máximo 2 × techo en disco).
Con `--quiet` (o `AUTOTIER_QUIET=1`) no hay escritura a disco por request.

## Config file

`autotier.yaml` en el cwd (o `--config ruta`): una clave por línea
(`port: 4000`, `mode: cost`, `quiet: true`…). Precedencia: flag > env >
archivo > default. Claves desconocidas = error al arrancar. Ver
`autotier.yaml.example`.

## Apagado elegante

Ctrl+C / SIGTERM: deja de aceptar conexiones nuevas y drena las requests
en vuelo (SSE incluido) hasta 30 s antes de salir.

## Métricas

```bash
curl http://127.0.0.1:4000/metrics   # formato Prometheus (con Bearer si hay proxy-key)
```

`autotier_requests_total`, `autotier_cache_hits_total`,
`autotier_escalations_total`, `autotier_quality_pass_total` /
`autotier_quality_fail_total`. Listo para Prometheus/VictoriaMetrics/Grafana.

## Headers de decisión

`GET /v1/models?tier=haiku|balanced|frontier` filtra el catálogo por tier.
Sin filtro devuelve `auto` + todos los ejemplos.

Cada respuesta lleva `X-Autotier-Tier`, `X-Autotier-Model`,
`X-Autotier-Decider`, `X-Autotier-Cost-USD`, `X-Autotier-Savings-Pct`,
`X-Autotier-Escalations` (si hubo) y `X-Autotier-Cached: true` en cache
hits — los 4 paths, JSON y SSE.

## Readiness

`GET /readyz` — readiness (no liveness): con upstream configurado hace un
chequeo real (timeout 2 s) y responde `503 not_ready` si el upstream está
caído, para que el orquestador saque el pod del balanceo. Exenta de auth.

## Streaming

Los tres paths emiten SSE al pedir `"stream": true`:

- `/v1/chat/completions` → chunks `chat.completion.chunk` + `[DONE]`
  (formato OpenAI). Con upstream real es **passthrough**: los deltas
  salen en vivo (TTFT real); agentes y mock siguen la ruta bufferizada.
- `/v1/messages` → eventos Anthropic nativos (`message_start`,
  `content_block_delta`, `message_stop`, con línea `event:` por frame),
  la forma que esperan los SDK de Anthropic (Claude Code, Cline, SDK
  Python/TS). Los errores salen como `event: error`.
- `POST /v1/messages/count_tokens` → estimado de tokens de entrada con el
  mismo estimador interno (system + mensajes aplanados + imagen + tools):
  el endpoint que los SDK de Anthropic llaman antes de contextos largos.
- `/v1/responses` → eventos de la OpenAI Responses API (`response.created`,
  `response.output_text.delta`, `response.completed`), el estándar 2026 de
  Codex CLI y los SDKs agénticos nuevos. Errores como `response.failed`.

## Benchmarks al catálogo

```bash
go run ./cmd/autotier bench report                              # deltas evidencia vs prior
go run ./cmd/autotier bench import --write                      # aplica a capability-catalog.yaml + catalog.gen.go
```

Fuentes con fecha y URL en `internal/bench/data/` (SWE-bench Verified, GPQA
Diamond, MMMU, OCRBench). Nada se aplica sin `--write`; las exclusiones van
documentadas. Recencia: el peso decae con la edad
(`--as-of`, `--recency-half-life` 180d, `--recency-min` 0.2).

## Estructura

- `agents/` — registry de agentes nombrados (define una vez, exporta a todos).
- `internal/catalog/` — capacidades por dominio + overlay de evidencia (`bench import`).
- `internal/classifier/` — score complejidad 0-1 por reglas (<2ms, sin LLM extra).
- `internal/policy/tiers.yaml` — simple→barato, medio→equilibrado, crítico→frontera.
- `internal/learn/` — bandit Thompson Sampling sobre outcomes.
- `internal/bench/` — ingesta de benchmarks públicos con procedencia.
- `internal/proxy/` — gateway OpenAI + Anthropic (`/v1/models`, SSE, caché, learn).
- `adapters/` — plantillas nativas por sistema.

Ver `docs/ARCHITECTURE.md` (diseño), `CHANGELOG.md` (verificación) y
`CONTRIBUTING.md` (cómo mandar adapters).
