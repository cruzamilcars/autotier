# Changelog

## Unreleased (compatibilidad: muestreo del cliente reenviado al upstream)

- **Los tres wire formats descartaban todo parametro de muestreo**:
  `temperature`, `top_p`, `seed`, `stop` y `presence/frequency_penalty`
  nunca llegaban al upstream - el modelo respondia con su default
  **en silencio**. Un harness que pedia `temperature:0` (el determinismo
  de evals, tests de regresion y CI) recibia texto aleatorio con
  `X-Autotier-Cached: true` al reintentar; `stop_sequences` de
  `/v1/messages` ni se traducia. Ahora: campos crudos
  (`json.RawMessage`, ausente vs 0/null distinguidos - un `*float64` con
  `omitempty` habria borrado el 0) en `chatRequest`, reenviados en
  `upstreamPayload`, leidos por `flattenAnthropic` (traduce
  `stop_sequences` -> `stop`; `top_k` no existe en el wire OpenAI del
  upstream y un parametro desconocido romperia el request: se descarta,
  documentado) y `flattenResponses` (`temperature` 0-2 y `top_p` 0-1
  existen en create response, verificado en la referencia oficial), y
  ampliadas las whitelists de los sub-requests de `handleAnthropic` y
  `handleResponses` - ahi se caian los campos aunque el flatten los
  leyera.
- **La clave del cache no cubria el muestreo**: dos requests con el
  mismo historial pero distinta temperatura compartian la respuesta
  (falso hit: el determinismo pedido se anulaba en silencio). Los 6
  campos entran en `chatCacheKey` en crudo, igual que
  tools/response_format (#33, #35).
- 7 tests nuevos (`TestUpstreamReceivesSamplingParams`,
  `TestAbsentSamplingParamsNotForwarded`, `TestCacheSplitsBySamplingParams`,
  `TestAnthropicSamplingReachesUpstream`, `TestResponsesSamplingReachesUpstream`,
  `TestFlattenAnthropicMapsSampling`, `TestChatCacheKeyCoversSampling`),
  verificados en rojo en las 3 capas: sin el reenvio en `upstreamPayload`
  (3 tests FALLAN: el upstream no recibia `temperature`), sin el segmento
  en la clave (hit falso: `temperature=0` y `1` compartian cache) y sin
  los campos en las whitelists (anthropic/responses se los tragaban).
- Frontera conocida: la via de agentes (`agent.go`) sigue construyendo
  su `chatRequest` propio con solo `tests_failed` y cachea por
  `model+agent+prompt`; el muestreo del cliente no fluye ahi (como
  antes, sin regresion).

## Unreleased (compatibilidad: historial multi-turno al upstream)

- **El payload del upstream solo llevaba UN user message** (el ultimo texto
  de usuario): el system prompt, los turnos anteriores y los resultados de
  herramientas nunca llegaban al modelo. Un harness multi-turno (Cursor
  chat, Claude Code, Codex CLI) perdia la conversacion a mitad de sesion
  ("sigue?" se respondia a ciegas) y en la via OpenAI el system del cliente
  se ignoraba en todo request. Ahora `upstreamMessages` reenvia el
  historial completo (rol + texto + `tool_call_id`/`tool_calls`, sin el
  campo interno `has_tools`), conservando el par assistant<->tool que los
  upstreams estrictos exigen; los mensajes sin texto y sin tool_calls se
  omiten. La via de agentes (prompt ya acumulado, sin Messages) mantiene
  el single-message de antes.
- **`estIn` cuenta lo que se envia** - system + historial + tools, en
  paridad con `/v1/messages/count_tokens` que ya estimaba sobre todo el
  historial: antes el costo reportado y el techo `max-cost` se calculaban
  sobre el ultimo turno, asi que en sesiones largas el presupuesto no
  mordia. La clasificacion/routing sigue usando solo la senal (system +
  ultimo turno): cero cambio de tier ni de costo en prompts identicos de
  un solo turno (el floor del estimador absorbe la diferencia).
- 4 tests nuevos (`TestUpstreamReceivesFullConversation`,
  `TestUpstreamKeepsToolLoopHistory`, `TestPromptTokensCoversHistory`,
  `TestSingleTurnPromptTokensUnchanged`), verificados en rojo contra el
  payload anterior (el upstream recibia 1 solo mensaje y
  `prompt_tokens=8` ignorando el historial) y en verde con el fix.

## Unreleased (seguridad: /readyz sin fuga de topologia ni amplificacion)

- **CWE-209 en un endpoint sin auth** — `handleReadyz` devolvia
  `err.Error()` de `client.Get` en el campo `error`: el `*url.Error` trae
  la URL interna completa (`Get "http://10.0.0.5:11434/models": dial tcp
  10.0.0.5:11434: ...`), con host, puerto y -si el operador los embebe-
  credenciales. `/readyz` esta **exenta de auth** (los probes no llevan
  secretos), asi que cualquier caller que alcance el puerto leia la
  topologia de red del operador. Es el mismo criterio que `publicError`
  aplicado a los paths de chat (#34), que no llego aca.
  - Ahora el cuerpo solo lleva el veredicto: `unreachable` /
    `unhealthy` + `upstream_status` (5xx), sin detalle de transporte.
- **CWE-770: amplificacion saliente desde un endpoint exento** — al estar
  fuera de auth, rate limit y techo de concurrencia, **cada** probe abria
  una conexion nueva al upstream (timeout 2 s): un flood sin key era un
  amplificador 1→N contra el upstream y churn de sockets/fds locales.
  - **Cooldown + single-flight** (`readyzProbeTTL` = 2 s): el ultimo
    veredicto sirve sin volver a salir y el lock se sostiene durante el
    probe, asi que los probes concurrentes esperan en vez de abrir cada
    uno su conexion. **Un outbound por ventana**, no uno por request; el
    recovery del upstream se refleja con 2 s de retraso maximo.
  - Drenado del body antes de cerrar: la conexion al upstream queda
    reutilizable en vez de abrirse un socket por probe.
  - `cache_entries` ahora se lee con el mutex del cache (antes era una
    lectura cruda del map concurrente con los writers).
- 2 tests nuevos: `TestReadyzNoLeakUpstreamURL` (rojo con el handler
  anterior: el cuerpo traia `127.0.0.1` y `dial tcp`) y
  `TestReadyzCooldownCapsOutboundProbes` (rojo: 10 probes = 10
  outbounds; verde = 1, y 2o outbound tras vencer la ventana).

## Unreleased (cache: clave completa)

- **La clave del cache seguia incompleta** — #33 sumó historial, pin y
  deny, pero cuatro campos que cambian la respuesta no entraban: el
  schema crudo de `tools` / `tool_choice` / `response_format` /
  `reasoning_effort`, la senal `tests_failed` y la cabecera
  `X-Autotier-Force: fail-first` (solo estaba el bool "hay tools").
  - Mismos mensajes con **herramientas distintas** = misma clave: el
    cliente recibia los `tool_calls` cacheados de OTRO esquema y
    ejecutaba una funcion que nunca declaro.
  - `tests_failed` hace fallar el gate siempre, asi que el reintento
    del harness debe re-ejecutar y escalar de tier. Sin el campo en la
    clave, el hit devolvia la MISMA respuesta fallida (nunca escalada)
    marcada como `pass`: el mecanismo de reintento quedaba anulado en
    silencio por el cache.
  - `X-Autotier-Force: fail-first` (demo de cascade) degradaba la
    respuesta y la cacheaba bajo la clave normal: el siguiente request
    identico recibia el texto pobre con `X-Autotier-Cached: true`.
- Los campos crudos viajan tal cual a la clave (distinta forma JSON =
  distinta clave): el falso miss cuesta una llamada upstream de mas,
  mientras que el falso hit sirve la respuesta de otro request.
- 4 tests nuevos (`TestCacheKeyCoversToolsSchema` / `TestsFailed` /
  `ForceFail` / `PayloadFields`), verificados en rojo contra la clave
  anterior y en verde con el fix; los controles confirman que el cache
  sigue cacheando.

## Unreleased (seguridad: limite de body + backpressure)

- Bodies >4 MiB responden **413** en los 4 paths en vez de truncarse en
  silencio y devolver un 400 `bad json` mentiroso. `readRequestBody` lee
  limite+1 para distinguir "exactamente en el limite" (pasa) de "truncado"
  (413 con el error shape de cada path).
- Tests: 413 en chat/messages/responses/count_tokens con body > limite;
  body normal sigue en 200.
- **Techo de requests en vuelo** — `--max-in-flight` / `AUTOTIER_MAX_IN_FLIGHT`
  / `max-in-flight` en autotier.yaml (default 128; negativo = off). El rate
  limit cuenta por ventana, no concurrencia: una rafaga simultanea pasaba
  el bucket y cada request bufferizaba hasta 4 MiB de body (CWE-770, la
  misma familia que el techo del cache). Slots agotados → **503** honesto
  con `Retry-After` en el error shape de cada path (Anthropic recibe
  `overloaded_error`); probes y /metrics siguen respondiendo saturado el
  gateway. Contador nuevo `autotier_busy_rejected_total`.
- **Hardening del servidor HTTP** — `ReadTimeout` 60 s (mata trickle-body:
  1 byte/min sostenia conexion y goroutine para siempre, CWE-400) y
  `MaxHeaderBytes` 64 KiB (default Go: 1 MiB). `WriteTimeout` queda en 0
  a proposito: mataria las streams SSE.

## [0.2.0] - 2026-12-23

Surface completa de gateway multi-protocolo y hardening operativo.
Detalle por pieza en las secciones Unreleased siguientes (se conservan
como cronica).

### Compatibilidad de API
- `/v1/responses` (OpenAI Responses API, #9), content array + system en
  ambos paths (#5, #6), senal agentica tools + `max_completion_tokens`
  (#7), streaming SSE nativo Anthropic (#8), `/v1/messages/count_tokens`
  (#10), filtro `?tier=` en `/v1/models` (#22).

### Seguridad
- Auth Bearer fail-closed del gateway (#11), rate limit token bucket
  (#12), techo del cache de routing (#13), rotacion del log JSONL (#15),
  toolchain go1.27.5 + govulncheck en CI (#20), Go 1.23 -> 1.27 (#14).

### Observabilidad y disponibilidad
- `/metrics` Prometheus (#16), `/readyz` con chequeo real (#17),
  headers `X-Autotier-*` (#18), apagado elegante con drain (#19),
  quiet log (#23), config file `autotier.yaml` (#25).

### Velocidad
- Timeout de upstream por tier (#21) y streaming passthrough TTFT
  en `/v1/chat/completions` (#24).

## Unreleased (integracion: config file)

- `--config <path>` / `autotier.yaml` en el cwd: archivo plano
  `clave: valor` (subconjunto YAML de una linea por clave, stdlib puro,
  sin dependencias nuevas). Precedencia: flag > env > archivo > default;
  los secretos (`api-key`, `proxy-key`) ceden ante el env. Claves
  desconocidas o líneas sin `:` son error al arrancar (fail-loud, como
  deny/min-tier): un typo nunca se ignora en silencio. Incluye
  `autotier.yaml.example`.
- Tests: parser (comillas, comentarios trailing, comentarios de linea
  completa), clave desconocida y linea sin `:` fallan. E2E real: config
  con port+quiet levanta en ese puerto y no escribe log.

## Unreleased (velocidad: streaming passthrough)

- `stream:true` en `/v1/chat/completions` con upstream real ahora hace
  passthrough: los deltas del upstream salen al cliente a medida que
  llegan (TTFT en vivo) en vez de consumirse completos y trocearse. El
  texto acumulado sigue alimentando cache, gate de calidad y log; los
  headers de decisión se fijan justo antes del primer delta.
- Seguridad del cascade en vivo: una vez emitido el primer delta NO se
  reintenta (el cliente ya vio texto parcial) — el gate tampoco escala
  tras emitir. Errores antes del primer delta sí escalan como siempre.
- Alcance documentado: el passthrough aplica al path directo OpenAI.
  Agentes (`@menciones`) y los wrappers Anthropic/Responses siguen
  bufferizados (sus sub-requests internos no piden stream).
- Test: upstream SSE que duerme 600 ms entre deltas — el primero llega en
  <450 ms con el upstream aún abierto; cierre con `finish_reason` + `[DONE]`
  y headers presentes.

## Unreleased (disponibilidad: quiet log)

- `--quiet` / env `AUTOTIER_QUIET=1`: ninguna escritura a disco por
  request (despliegues embebidos, contenedores efimeros sin volumen, o
  cuando el log ya se cobra en otro sitio). Centralizado en
  `Server.appendRecord` (los 3 puntos: chat, agentes, cache-hit); el
  learn Thompson sigue operando en memoria y `/metrics` cuenta igual.
- Tests: Quiet → el archivo de log no existe tras 3 requests ruteados;
  sin Quiet → el log se escribe (paridad).

## Unreleased (compatibilidad: /v1/models?tier=)

- `GET /v1/models?tier=<alias|id>` filtra el catálogo a un solo tier (el ID
  del tier + sus modelos ejemplo). Sin filtro: comportamiento previo
  (`auto` + ejemplos de los tres tiers). Tier inválido → 400
  `invalid_request_error` (un typo nunca degrada en silencio a "todos").
  Aliases aceptados: `haiku`, `sonnet`/`balanced`, `opus`/`frontier` y los
  IDs completos, vía `policy.NormalizeTier` (la misma validación del resto
  del gateway).
- Tests: sin filtro conserva `auto` y los 9 ejemplos; `?tier=haiku` y
  `?tier=frontier-tier` sin contaminación cruzada; `?tier=banana` → 400.

## Unreleased (velocidad: timeout por tier)

- Timeouts de upstream por tier: `--timeout-haiku 30` /
  `--timeout-balanced 60` / `--timeout-frontier 180` (segundos, defaults).
  Antes eran 120 s fijos para todo: un haiku colgado ataba el handler dos
  minutos y un frontier generando largo no tenía margen. Sin entrada en el
  mapa → 120 s (comportamiento previo). El cascade escala al siguiente
  rung cuando el timeout dispara.
- Tests: upstream de 400 ms con haiku a 50 ms → error rápido (<300 ms);
  balanced a 5 s → completa; tier sin entrada → default.

## Unreleased (disponibilidad: apagado elegante)

- Ctrl+C / SIGTERM ya no corta respuestas a medio servir: deja de aceptar
  conexiones nuevas y drena las requests en vuelo (SSE incluido) hasta
  30 s antes de salir. Antes, un reinicio desperdiciaba requests de pago
  y los harnesses veían conexiones rotas. `proxy.WaitForShutdown` con
  canal de stop inyectable (tests multiplataforma sin señales).
- Test: señal con handler dormido → Shutdown espera y la request completa
  dentro del drain; off = comportamiento previo.

## Unreleased (observabilidad: headers X-Autotier-*)

- Headers `X-Autotier-*` en cada respuesta de los 4 paths (JSON y SSE):
  `X-Autotier-Tier`, `X-Autotier-Model`, `X-Autotier-Decider`,
  `X-Autotier-Cost-USD`, `X-Autotier-Savings-Pct`, `X-Autotier-Escalations`
  (solo cuando hubo) y `X-Autotier-Cached: true` en cache hits. El harness
  ve la decisión sin abrir logs ni parsear cuerpos. Se setean ANTES del
  primer byte (incluido el primer frame SSE).
- Tests: JSON con cache-hit marcado a la segunda pasada, y los 4 paths
  (JSON/SSE/Anthropic/Responses) llevando tier.

## Unreleased (disponibilidad: /readyz)

- `GET /readyz`: readiness para orquestadores, distinta de liveness. Con
  mock o sin upstream: siempre ready (`upstream: "mock"`). Con upstream
  configurado: chequeo real de `/models` con timeout de 2 s — si no
  responde o responde 5xx, 503 `not_ready` para que el balanceador saque
  el pod en vez de mandar tráfico que fallará. Incluye entradas de cache
  cuando está ready. Exenta de auth y rate limit (los probes no llevan
  secretos).
- Tests: mock ready, upstream caído → 503 `not_ready`, exención de auth y
  bucket con probe repetido.

## Unreleased (observabilidad: /metrics Prometheus)

- `GET /metrics` en formato de exposición Prometheus: requests totales
  (incluye cache hits), cache hits, escaladas de cascade, y pase/fallo del
  gate de calidad. Contadores en memoria con atomics (convención
  Prometheus: reinician con el proceso), el camino caliente no toca el
  mutex del cache. Autenticada como `/v1/*` (expone tier/costo) y
  rate-limited como el resto. Sin dependencias.
- Tests: formato y valores tras 2 requests (1 cache hit), estado cero con
  series presentes, 401 detrás de auth sin key y 200 con key.

## Unreleased (security: rotacion del log JSONL)

- `--log-max-mb` / env `AUTOTIER_LOG_MAX_MB`: techo del log JSONL con
  rotación a `<log>.1` (a lo sumo 2 × techo en disco). Default 50 MB;
  negativo = sin rotación (opt-in explícito documentado como riesgo).
  Los routers corren meses: un JSONL de-append-para-siempre agota el disco
  (misma familia CWE-770 que el cache y el rate limiter). Se aplica en los
  tres puntos de escritura (chat, agentes, cache-hit).
- Tests: rotación al superar el techo (backup legible + activo acotado) y
  off conservando todos los records.

## Unreleased (anti-obsolescencia: Go 1.23 -> 1.26)

- `go.mod` y CI de 1.23 a 1.26. Go soporta solo las dos líneas recientes:
  1.23 lleva EOL desde el 12-ago-2025 y ha perdido 48 CVEs publicados
  después (endoflife.date, 09-dic-2026) — un router de LLM no puede
  compilar sobre una línea sin parches de seguridad. Soportadas hoy:
  1.26 y 1.27 (el toolchain local 1.27 compila el lenguaje 1.26 sin
  cambios de código). Próxima revisión: cuando 1.26 salga de soporte
  (~feb-2027 con la llegada de 1.28).

## Unreleased (security: techo del cache de routing)

- El cache de routing crecía sin límite: cada señal única (patrón agéntico:
  prompts casi siempre únicos) añadía una entrada para siempre — agotamiento
  de memoria sin gastar cuota (CWE-770, el mismo hueco que se cerró en el
  rate limiter de huntdeck). Ahora cada entrada lleva timestamp y al superar
  el techo se desaloja el ~25% más viejo. `--cache-max` /
  `AUTOTIER_CACHE_MAX`: 0 = default 4096; negativo = sin techo (opt-in
  explícito documentado como riesgo). Se aplica en ambos paths (chat y
  agentes).
- Tests: 50 prompts únicos con techo 8 → tamaño acotado; cache hit intacto
  con el nuevo formato de entrada; negativo = sin techo conserva todo.

## Unreleased (security: rate limit del gateway)

- `--rate-limit` / env `AUTOTIER_RATE_LIMIT`: token bucket global (stdlib
  puro) contra brute-force de la proxy key y flood anónimo — ambos agotan
  cuota upstream de pago. Default generoso 240 req/min (0); negativo = off;
  inválido → fail-fast al arrancar. 429 con `Retry-After` y cuerpo
  `{"error":{type:rate_limit_error}}` que los SDK respetan; `/healthz`
  queda fuera del bucket. Reloj inyectable para tests deterministas.
- Tests: burst agota → 429, recarga por tiempo → 200, healthz abierto,
  off = 500 requests seguidos OK, composición con auth (401 sin key, 200
  con key dentro del bucket). E2E real `--rate-limit 3`:
  `200,200,200,429,429` y healthz 200.

## Unreleased (security: auth propia del gateway)

- `--proxy-key` / env `AUTOTIER_PROXY_KEY`: auth Bearer del gateway. Sin
  auth, cualquiera que alcanzara el puerto (LAN, túnel, puerto expuesto por
  error) gastaba la cuota upstream de pago y leía el catálogo — el hueco
  #1 de seguridad del proxy. Seteada: fail-closed, todo `/v1/*` exige
  `Authorization: Bearer <key>` con comparación constant-time
  (`crypto/subtle`); `/healthz` queda abierto para liveness probes. Sin
  configurar: abierto (compatibilidad total con dev en 127.0.0.1) y el
  banner de arranque lo recuerda. Errores 401 en la forma `{"error":{...}}`
  que los SDK parsean.
- Tests: fail-closed (sin header/malformado/key equivocada), cubre los 5
  paths `/v1/*`, healthz abierto, abierto cuando no se configura. E2E real:
  401 sin key, 200 con key, healthz 200.

## Unreleased (messages: count_tokens)

- `POST /v1/messages/count_tokens` — el endpoint de la API Anthropic que
  los SDK y Claude Code llaman antes de enviar contextos largos; sin el,
  el workflow del SDK muere en 404. Reusa `flattenAnthropic`: el estimado
  cuenta system + texto aplanado de mensajes + sentinela `[image]` +
  definiciones de tools, el mismo estimador con el que el router presupuesta
  costo internamente (paridad: el número que ve el SDK es el que manda el
  presupuesto). Errores en forma `{"type":"error",...}` que el SDK parsea.
- Tests: shape y paridad con el estimador, system/imagen/tools suman,
  bad json con forma Anthropic, GET → 405. E2E contra proxy mock: 200.

## Unreleased (responses: OpenAI Responses API /v1/responses)

- Nuevo endpoint `POST /v1/responses` — el estándar 2026 de los harnesses
  agénticos (Codex CLI migró de Chat Completions a Responses; los SDKs
  nuevos lo usan por defecto). Antes caía en 404: ese tráfico no ruteaba.
  - `input` string o array de items (`message` con role
    user/assistant/system/developer; `function_call`/`function_call_output`/
    `mcp_*` cuentan como señal agéntica sin contaminar la señal con salidas
    de herramientas; items futuros como `reasoning` se ignoran sin 400).
  - `instructions` alimenta dominio/complejidad como el system top-level;
    `input_image` activa la sentinela `[image]` del clasificador;
    `max_output_tokens` fija el presupuesto.
  - `stream:true` emite el wire format de Responses SSE
    (`response.created` → `response.output_text.delta*` → `response.completed`
    con usage); errores en forma `{"error":{message,type}}` y
    `response.failed` en stream. Trade-off igual que /v1/messages: el
    upstream se consume completo antes de emitir (wire-compatible, TTFT
    pendiente de passthrough).
- Tests: input string con paridad de texto contra /v1/chat/completions,
  instructions suben el tier, array con imagen+developer+reasoning,
  loop function_call_output agénticamente balanceado, wire format SSE
  reensamblable, error shape, flatten string vs array. E2E contra proxy
  mock: 200 frontier-tier con instructions y secuencia SSE completa.

## Unreleased (messages: streaming Anthropic nativo)

- `/v1/messages` con `"stream": true` ahora responde en el wire format de
  streaming de Anthropic (docs.anthropic.com/en/api/messages-streaming):
  `message_start` -> `content_block_start` -> `content_block_delta`* ->
  `content_block_stop` -> `message_delta` (stop_reason `end_turn`, usage) ->
  `message_stop`, con linea `event:` por frame. Antes el flag se perdia al
  aplanar al chatRequest interno y la respuesta era JSON plano: los SDK de
  Anthropic (Claude Code, Cline, SDK Python/TS) esperan SSE y se quedaban
  colgados o fallaban al parsear. Los errores en streaming salen como
  `event: error` en la forma del SDK; sin stream el JSON no cambia.
- Trade-off honesto: el upstream se sigue consumiendo completo antes de
  emitir (la senal de routing se decide pre-request); el streaming es
  wire-compatible, no reduce el TTFT todavia. Passthrough real requiere
  refactor de `complete()`.

## Unreleased (proxy: senal agentica + max_completion_tokens)

- El trafico con herramientas clasifica como agentico (+0.15 complejidad,
  igual que `[image]`): `tools` top-level, `tool_calls` y mensajes
  `role=tool` en `/v1/chat/completions`, bloques `tool_use`/`tool_result`/
  `mcp_*` en `/v1/messages`. Antes un loop de Cursor/Cline/Claude Code
  ruteaba como prompt simple (el trafico dominante de 2026 iba al tier
  barato aunque fuera multi-paso). El texto de `tool_result` no se mezcla
  en la senal (salidas enormes desestabilizarian tokens estimados y cache);
  la agencia viaja como flag y entra en la clave de cache.
- `max_completion_tokens` manda sobre el deprecado `max_tokens` para
  presupuesto y cascade: ignorarlo subestimaba el costo (los SDKs nuevos
  ya no mandan `max_tokens`) y el techo `max-cost` no mordia. Tambien vale
  en la via de agentes (`serveAgent`).
- `tool_choice`, `reasoning_effort`, `response_format` (OpenAI) y
  `thinking`, `tool_choice` (Anthropic) se aceptan sin 400 aunque aun no
  se exploten: anti-obsolescencia ante la API real. `lastUserText` salta
  mensajes vacios (el ultimo "user" de un loop suele ser solo tool_result)
  para que la tarea original siga mandando.
- Tests: tools top-level y tool_calls suben tier en ambos paths, loop
  Anthropic terminado en tool_result, presupuesto con max_completion_tokens
  (`budget_exceeded`), paridad `Score`/`ScoreFull`, campos nuevos sin 400
  en `internal/proxy/*_test.go` + `internal/classifier/tools_test.go`.
  `go vet` + `go test ./...` + eval 6/6 + e2e contra proxy mock OK.

## Unreleased (chat completions: content array + system OpenAI)

- `/v1/chat/completions` acepta `content` como string o array de partes
  (`text`/`image_url`), la forma real que mandan los SDKs OpenAI-compatibles
  (Cursor, Aider, Codex CLI, Windsurf Cascade, Kimi/OpenRouter) en cuanto hay
  imagen. Antes la forma array devolvia 400 "bad json": ese trafico
  multimodal no ruteaba (mismo hueco que se cerro en `/v1/messages`, pero en
  el path que sirve a mas harnesses).
- Partes `image_url` propagan la senal multimodal con la misma sentinela
  `[image]` del resto de paths (paridad de clasificador: +0.15 complejidad);
  el payload `image_url` (url o data: base64) no cuenta como texto, asi no
  infla `prompt_tokens` ni el costo estimado. Partes desconocidas/futuras
  (`input_audio`, ...) se ignoran sin fallar.
- Los mensajes `role=system` alimentan dominio/complejidad (antepuestos como
  `System: ...`, paridad con `system` top-level de Anthropic): el mismo
  request ya no rutea barato en OpenAI y frontera en Anthropic. Sin system ni
  array el resultado es identico (cero regresion). Solo stdlib, sin deps
  nuevas (go.mod intacto).
- Tests: paridad array/string, image_url sube tier (haiku->balanced),
  base64 no cuenta tokens, partes futuras ignoradas, system mueve a frontera
  en `internal/proxy/openai_test.go`. `go vet` + `go test ./...` + eval 6/6 +
  e2e contra proxy mock OK.

## Unreleased (anthropic content blocks: /v1/messages acepta string o array + system)

- `/v1/messages` acepta `content` como string o array de bloques tipados
  (`text`, `image`, `document`, `tool_use`, `tool_result`) y `system`
  top-level como string o bloques, igual que la API real de Anthropic.
  Antes la forma array devolvia 400 "bad json": el trafico real de Claude
  Code/Cline/Windsurf con imagen o tool use no ruteaba.
- Bloques `image`/`document` propagan la senal multimodal con la misma
  sentinela `[image]` del path OpenAI (paridad de clasificador: +0.15
  complejidad); `system` se antepone al texto para dominio/complejidad.
  Sin bloques ni system el resultado es identico (cero regresion).
- Bloques desconocidos/futuros se ignoran sin fallar: el router sigue
  decidiendo con el texto disponible en vez de 400 ante extensiones de la
  API. Solo stdlib, sin deps nuevas (go.mod intacto).
- Tests: paridad array/string, image, agentic loop (tool_use/tool_result),
  system string/bloques, bloques futuros ignorados, flatten idempotente
  en `internal/proxy/anthropic_test.go`. `go vet` + `go test ./...` +
  eval 6/6 + e2e contra proxy mock OK.

## Unreleased (anthropic pin/deny: paridad de cuerpo en /v1/messages)

- `/v1/messages` acepta `pin`, `deny` y `tests_failed` en el cuerpo JSON y
  los reenvia al flujo interno (antes se caian en silencio: pedir pin por
  cuerpo decidia por reglas). Paridad con `/v1/chat/completions` (campo +
  header `X-Autotier-Pin`/`X-Autotier-Deny`) y con `route --pin` (#3).
  Fail-closed igual: typo = 400, pin en deny = 400.
- Tests: `TestAnthropicPinBodyForcesTier`,
  `TestAnthropicPinDeniedFailClosed`, `TestAnthropicDenyBodyBlocksTier` en
  `internal/proxy/proxy_test.go`. `go vet` + `go test ./...` + eval 6/6 OK.

## Unreleased (route --pin: dry-run del tier forzado)

- `route --pin <tier|alias>`: previsualiza costo y ahorro del tier forzado
  ($0, 0 llamadas), en paridad con proxy (campo `pin`/`X-Autotier-Pin`) y
  `agent call --pin`. Fail-closed como el resto: typo = error, pin en
  `deny` = error. Lo pineado no entrena: con `--pin` se omite el override
  de learn y la salida lo dice.
- La linea `decision=` de `route` ahora incluye `decider=pin|rules`
  (salida humana, nadie la parseaba).
- Tests: `TestRoutePinForcesTier`, `TestRoutePinAlias`,
  `TestRoutePinTypoFailClosed`, `TestRoutePinDeniedFailClosed`,
  `TestRouteNoPinStillRules` en `cmd/autotier/route_test.go`.

## Unreleased (bench: generacion 2026 cableada + huerfanos visibles)

- `aliasMap`: sonnet-5 y sonnet-4-5 -> familia balanced, kimi-k2-6 -> kimi-k2.5,
  opus-4-7 -> opus-5. Estaban publicados en `internal/bench/data/` (Sep 2026)
  pero la ingesta los ignoraba en silencio (balanced-code n 4->7,
  balanced-reasoning 4->7; blends sin cambio, no requiere `import --write`).
- `bench report` ahora lista scores huerfanos (publicados, no consumidos por
  ningun alias ni excluidos): la proxima generacion se ve, no se pierde.
- Tests: `TestAliasMapCoversPublishedScores`, `TestOrphans` en
  `internal/bench/bench_test.go`. `go vet` + `go test ./...` + eval 6/6 OK.

## Unreleased (min-tier fail-closed)

- `--min-tier` fail-closed en todo el path: `proxy` valida al arrancar
  (typo = no arranca, antes se ignoraba en silencio) y `DecideWith`
  normaliza alias (`sonnet`->balanced, case-insensitive) o devuelve error.
  El piso nunca baja calidad ni viola `deny` (ya era error).
- Tests: `TestDecideWithMinTierTypoFailClosed`, `...Alias`,
  `...CaseInsensitive` en `internal/policy/policy_mintier_test.go`.

## Unreleased (dsh-plugin)

- `plugins/dsh-plugin-autotier`: tool plugin (`autotier_route/call/status`)
  sobre el binario Go, con `tsc` limpio + 5 smoke tests contra binario real.
- Estrategia documentada en `docs/STRATEGY.md` (capas, no-fork, decision log).

## Unreleased (control y confianza)

- `route`: dry-run que explica la decisión sin gastar ($0, 0 llamadas).
- `doctor`: PASS/FAIL de que el proxy decide de verdad (no pantalla).
- `--deny` global/por-request/header + `DecideWith` fail-closed; el cascade
  nunca escala a un tier vetado. Typos en deny = error, no silencio.
- `--pin` / `X-Autotier-Pin`: tier forzado por request; no entrena al bandit.
- `decider` ahora distingue rules|learn|pin|cache en respuesta, log y status.
- README: sección Control (activar/verificar/vetar/detener).

## Unreleased (v3)

- Bench: MMMU->multimodal y OCRBench->ocr (con URLs y fechas); recencia con
  decaimiento exponencial (`--as-of`, `--recency-half-life`, `--recency-min`).
- El blend parte de priors curados (`Priors()`), sin ratchet entre imports.
- Cambios aplicados: haiku multimodal 5→7, balanced ocr 8→9.

## v0.1.0 — 2026-09-09

Router universal de modelos para sistemas de agentes + agentes nombrados +
aprendizaje Thompson Sampling + ingesta de benchmarks.

### Verificación (Go 1.27.1, todo ejecutado)

- `go vet` limpio, `gofmt` limpio, `go test -count=1 ./...` OK (9 pkgs con tests).
- `eval` 6/6 en cost: trivial->haiku (0.05), auth+threat-model+migracion->frontier
  (0.75), refactor+tests->balanced (0.50), landing+lanzamiento->balanced (0.40).
- Proxy mock: trivial->haiku 80% ahorro; `fail-first`->escala a balanced (1 esc,
  40% ahorro); `/v1/messages`->frontier en prompt arquitectura; `/v1/models` + SSE OK.
- **OpenCode real**: `opencode run` contra el proxy completa el loop
  (step_finish `stop`, texto fluye). Hallazgo: sin `finish_reason: stop` en el
  stream, OpenCode repetía la llamada en loop infinito (`reason: unknown`,
  0 tokens); corregido + test de regresión. Los reintentos idénticos ahora se
  ven como `cache hits` en el log en vez de ser invisibles.
- Agentes: `orchestrator "@explore @judge"` delega y sintetiza; denegación
  `@explore->@judge` falla auditable; pin fijo verificado; handoff `--to judge`;
  `X-Autotier-Agent` y `@menciones` sobre HTTP OK.
- Learn: tras 12 fallos de haiku, prompt trivial rutea directo a balanced con
  0 escalaciones (`learn:learned-escalate`); `status` desglosa por decisor.
- Bench: SWE-bench Verified + GPQA Diamond (Sep 2026) -> haiku code 6→7,
  frontier code/reasoning 10→9, haiku reasoning 5→6; 1 test actualizado
  (`TestBudgetCap`) por el cambio de elegibilidad resultante.
- `init --with-agents` genera 4 subagentes Claude + `opencode.autotier.json` válido.
