package proxy

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/cruzamilcars/autotier/internal/agents"
	"github.com/cruzamilcars/autotier/internal/catalog"
	"github.com/cruzamilcars/autotier/internal/classifier"
	"github.com/cruzamilcars/autotier/internal/gate"
	"github.com/cruzamilcars/autotier/internal/learn"
	"github.com/cruzamilcars/autotier/internal/policy"
	"github.com/cruzamilcars/autotier/internal/provider"
	"github.com/cruzamilcars/autotier/internal/store"
)

// Config del gateway.
type Config struct {
	UpstreamURL    string // ej http://localhost:11434/v1 ; vacio = mock
	UpstreamAPIKey string // Bearer para upstreams con auth (o env AUTOTIER_API_KEY)
	// ProxyKey: auth propia del gateway (env AUTOTIER_PROXY_KEY o
	// --proxy-key). Vacia = abierto (compat con dev en 127.0.0.1); seteada
	// = fail-closed: todo /v1/* exige Authorization: Bearer <key> en
	// comparacion constant-time. /healthz queda abierto para liveness.
	ProxyKey string
	// RateLimitPerMin: token bucket global contra brute-force de la key y
	// flood anonimo (agotaria cuota upstream). 0 = default generoso (240);
	// negativo = off (validado fail-fast en cmd). /healthz fuera.
	RateLimitPerMin int
	// MaxInFlight: techo de requests en vuelo (0 = default 128; negativo =
	// off, opt-in explicito). El rate limit cuenta por ventana de tiempo,
	// no concurrencia real: una rafaga simultanea pasa el bucket y cada
	// request bufferiza hasta 4 MiB de body (o mantiene una stream SSE
	// abierta minutos) -> memoria/fds sin techo (CWE-770, la misma familia
	// que el techo del cache y del rate limiter). Slots agotados -> 503
	// honesto con Retry-After en vez de aceptar y explotar.
	MaxInFlight int
	// CacheMaxEntries: techo del cache de routing (0 = default 4096;
	// negativo = sin techo, opt-in explicito documentado como riesgo de
	// memoria). Al superarlo se desalojan las entradas mas viejas.
	CacheMaxEntries int
	// UpstreamTimeouts: timeout de upstream por tier. Un haiku responde en
	// segundos - esperarle 120 s es atarse a un upstream colgado; un
	// frontier generando largo necesita margen real. Falta en el mapa ->
	// default 120 s.
	UpstreamTimeouts map[string]time.Duration
	// LogMaxBytes: techo del log JSONL con rotacion a <path>.1 (0 = default
	// 50 MB; negativo = sin rotacion, opt-in explicito documentado como
	// riesgo de disco). Routers de larga ejecucion sin rotacion agotan disco.
	LogMaxBytes int64
	// Quiet: sin escritura a disco por request (despliegues embebidos/sin
	// volumen persistente). El learn/memoria en proceso no se afecta.
	Quiet      bool
	Mock       bool
	LogPath    string
	Mode       policy.Mode
	MinTier    string
	MaxCostUSD float64
	AgentsDir  string   // registry de agentes nombrados ("agents" por defecto)
	LearnPath  string   // estado bandit JSON (vacio = solo reglas)
	Deny       []string // veto global de tiers (fail closed)
}

type chatMessage struct {
	Role       string          `json:"role"`
	Content    string          `json:"content"`
	ToolCallID string          `json:"tool_call_id,omitempty"`
	ToolCalls  json.RawMessage `json:"tool_calls,omitempty"`
	// HasTools es senal interna del router (agentic loop): viaja en el JSON
	// para sobrevivir al reenvio /v1/messages -> flujo OpenAI.
	HasTools bool `json:"has_tools,omitempty"`
}

type chatRequest struct {
	Model     string        `json:"model"`
	Messages  []chatMessage `json:"messages"`
	MaxTokens int           `json:"max_tokens"`
	// max_completion_tokens es el estandar de los SDKs nuevos (max_tokens
	// esta deprecado en OpenAI): si viene, manda sobre max_tokens para el
	// presupuesto. Ignorarlo subestima el costo del request.
	MaxCompletionTokens int    `json:"max_completion_tokens,omitempty"`
	Stream              bool   `json:"stream,omitempty"`
	TestsFailed         bool   `json:"tests_failed,omitempty"`
	Agent               string `json:"agent,omitempty"`
	Pin                 string `json:"pin,omitempty"`
	Deny                string `json:"deny,omitempty"`
	HasTools            bool   `json:"has_tools,omitempty"`
	// Aceptados sin 400 aunque el flujo interno aun no los explote:
	// anti-obsolescencia ante extensiones de la API (tools del agentic
	// loop, tool_choice del harness, reasoning_effort, response_format).
	Tools           json.RawMessage `json:"tools,omitempty"`
	ToolChoice      json.RawMessage `json:"tool_choice,omitempty"`
	ReasoningEffort json.RawMessage `json:"reasoning_effort,omitempty"`
	ResponseFormat  json.RawMessage `json:"response_format,omitempty"`
	// Muestreo y control: el cliente los pide y el upstream los aplica.
	// Crudos (RawMessage) para distinguir ausente de 0/null y conservar la
	// forma exacta en la clave del cache: sin estos campos el gateway
	// descartaba temperature=0 (el determinismo que exigen evals, tests de
	// regresion y harnesses de CI), top_p, seed, stop y penalties en los
	// tres wire formats.
	Temperature      json.RawMessage `json:"temperature,omitempty"`
	TopP             json.RawMessage `json:"top_p,omitempty"`
	Seed             json.RawMessage `json:"seed,omitempty"`
	Stop             json.RawMessage `json:"stop,omitempty"`
	PresencePenalty  json.RawMessage `json:"presence_penalty,omitempty"`
	FrequencyPenalty json.RawMessage `json:"frequency_penalty,omitempty"`
	// Resto de parametros estandar de chat completions: mismo criterio
	// crudo que el muestreo (#38). user alimenta el abuse-tracking del
	// upstream (limites por end-user); parallel_tool_calls=false lo fijan
	// los harnesses deterministas; logprobs/top_logprobs piden la
	// distribucion de confianza para evals; logit_bias sesga el
	// vocabulario (constrained generation: tokens prohibidos/forzados).
	// n queda fuera (ver CHANGELOG): cambia la forma de la respuesta.
	User              json.RawMessage `json:"user,omitempty"`
	ParallelToolCalls json.RawMessage `json:"parallel_tool_calls,omitempty"`
	Logprobs          json.RawMessage `json:"logprobs,omitempty"`
	TopLogprobs       json.RawMessage `json:"top_logprobs,omitempty"`
	LogitBias         json.RawMessage `json:"logit_bias,omitempty"`
	// verbosity (GPT-5): low/medium/high en chat completions — el cliente
	// controla la extension de la respuesta sin tocar max_tokens. Crudo:
	// el upstream valida los valores.
	Verbosity json.RawMessage `json:"verbosity,omitempty"`
	// n: numero de alternativas. n=1 (o ausente, el default) pasa tal cual;
	// n>1 -> 400 honesto: el gateway entrega UNA respuesta por request
	// (cascade/gate/cache disenados para 1 choice) y descartarlo en
	// silencio haria que el cliente creyera tener N alternativas.
	N json.RawMessage `json:"n,omitempty"`
}

// execResult es la salida del cascade: texto para el cliente, los
// tool_calls upstream crudos (dialecto OpenAI) y el finish_reason real.
// Finish vacio significa "el upstream no senalo finish" -> stop por defecto.
// PromptTokens/CompletionTokens son el uso REAL medido por el upstream;
// 0 = no lo envio (mock, o upstream sin usage) y el caller cae a las
// estimaciones locales.
type execResult struct {
	Text             string
	ToolCalls        json.RawMessage
	Finish           string
	PromptTokens     int
	CompletionTokens int
	// Choices 1..N-1 del upstream cuando el cliente pidio n>1 (no-stream):
	// la choice 0 es la que evalua el cascade/gate, las demas viajan al
	// cliente tal cual (paridad con el estandar n>1). Nil en el camino
	// comun (n ausente o 1) — cero cambio en el path principal.
	ExtraChoices []chatChoice
	// Streaming n>1: el passthrough crudo ya reenvio el cierre ([DONE]) del
	// upstream — el caller NO añade su writeSSEFinish (duplicaria).
	PassthroughDone bool
}

// streamHooks conecta el cascade con el wire del cliente en streaming.
// onDelta lleva texto (content); onRaw lleva el data crudo del chunk SSE
// del upstream para reemitir tool_calls tal cual (los deltas index/id/
// function no se reescriben porque el cliente los acumula por index).
type streamHooks struct {
	onStart func(tier, model string, escalations int)
	onDelta func(string)
	onRaw   func(string)
}

// toolCall es la forma OpenAI de una llamada a funcion.
type toolCall struct {
	ID       string `json:"id,omitempty"`
	Type     string `json:"type,omitempty"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

// parseToolCalls decodifica el array tool_calls de una respuesta. Crudo y
// tolerante: forma rara o ausente -> nil (nunca rompe la respuesta).
func parseToolCalls(raw json.RawMessage) []toolCall {
	if len(raw) == 0 {
		return nil
	}
	var tcs []toolCall
	if err := json.Unmarshal(raw, &tcs); err != nil {
		return nil
	}
	return tcs
}

// toolCallID: id estable para los clientes; el upstream real siempre manda
// id, pero un upstream sin el campo (o mock) no debe producir ids vacios
// (Anthropic exige no vacio en los bloques tool_use).
func toolCallID(tc toolCall, i int) string {
	if tc.ID != "" {
		return tc.ID
	}
	return fmt.Sprintf("call_autotier_%d", i)
}

// upstreamMessages arma el array "messages" del upstream. El historial
// COMPLETO de la conversacion viaja tal cual (rol + texto + tool_call_id/
// tool_calls): antes iba un solo user message con el ultimo texto de
// usuario, asi que el system prompt, los turnos anteriores y el resultado
// de las herramientas nunca llegaban al modelo - un harness multi-turno
// (Cursor chat, Claude Code, Codex CLI) preguntaba "sigue?" y el modelo
// respondia a ciegas. Sin mensajes (via de agentes: prompt ya acumulado),
// un solo user message como antes. El campo interno has_tools no viaja.
func upstreamMessages(prompt string, fwd *chatRequest) []map[string]any {
	if fwd != nil && len(fwd.Messages) > 0 {
		out := make([]map[string]any, 0, len(fwd.Messages))
		for _, m := range fwd.Messages {
			// Sin texto y sin tool_calls no aporta nada al modelo (y los
			// upstreams estrictos rechazan content vacio sin tool_calls).
			if m.Content == "" && len(m.ToolCalls) == 0 && m.Role != "tool" {
				continue
			}
			entry := map[string]any{"role": m.Role}
			if !(m.Content == "" && len(m.ToolCalls) > 0) {
				entry["content"] = m.Content
			}
			if m.ToolCallID != "" {
				entry["tool_call_id"] = m.ToolCallID
			}
			if len(m.ToolCalls) > 0 {
				entry["tool_calls"] = m.ToolCalls
			}
			out = append(out, entry)
		}
		if len(out) > 0 {
			return out
		}
	}
	return []map[string]any{{"role": "user", "content": prompt}}
}

// upstreamPayload arma el body de /chat/completions del upstream. Los
// campos agentic del cliente (tools, tool_choice, response_format,
// reasoning_effort) viajan SOLO si el cliente los trajo: son json.RawMessage
// y se incrustan tal cual (dialecto OpenAI identico al cliente).
func upstreamPayload(model, prompt string, outTokens int, stream bool, fwd *chatRequest) map[string]any {
	payload := map[string]any{
		"model":      model,
		"max_tokens": outTokens,
		"stream":     stream,
		"messages":   upstreamMessages(prompt, fwd),
	}
	if fwd == nil {
		return payload
	}
	if len(fwd.Tools) > 0 {
		payload["tools"] = fwd.Tools
	}
	if len(fwd.ToolChoice) > 0 {
		payload["tool_choice"] = fwd.ToolChoice
	}
	if len(fwd.ResponseFormat) > 0 {
		payload["response_format"] = fwd.ResponseFormat
	}
	if len(fwd.ReasoningEffort) > 0 {
		payload["reasoning_effort"] = fwd.ReasoningEffort
	}
	// Muestreo/control reenviado tal cual (crudo): ausente -> no se setea
	// y el upstream usa su default; presente, aunque sea 0 o null, viaja
	// igual - temperature=0 es determinismo, no "sin valor". Un tipo
	// numerico con omitempty habria borrado el 0.
	if len(fwd.Temperature) > 0 {
		payload["temperature"] = fwd.Temperature
	}
	if len(fwd.TopP) > 0 {
		payload["top_p"] = fwd.TopP
	}
	if len(fwd.Seed) > 0 {
		payload["seed"] = fwd.Seed
	}
	if len(fwd.Stop) > 0 {
		payload["stop"] = fwd.Stop
	}
	if len(fwd.PresencePenalty) > 0 {
		payload["presence_penalty"] = fwd.PresencePenalty
	}
	if len(fwd.FrequencyPenalty) > 0 {
		payload["frequency_penalty"] = fwd.FrequencyPenalty
	}
	// Resto de parametros estandar (#40): mismo criterio crudo que el
	// muestreo — ausente no se setea, presente viaja tal cual.
	if len(fwd.User) > 0 {
		payload["user"] = fwd.User
	}
	if len(fwd.ParallelToolCalls) > 0 {
		payload["parallel_tool_calls"] = fwd.ParallelToolCalls
	}
	if len(fwd.Logprobs) > 0 {
		payload["logprobs"] = fwd.Logprobs
	}
	if len(fwd.TopLogprobs) > 0 {
		payload["top_logprobs"] = fwd.TopLogprobs
	}
	if len(fwd.LogitBias) > 0 {
		payload["logit_bias"] = fwd.LogitBias
	}
	// n=1 explicito viaja tal cual (paridad cruda); n>1 nunca llega aqui
	// (400 honesto en el handler).
	if len(fwd.N) > 0 {
		payload["n"] = fwd.N
	}
	// verbosity (GPT-5): el cliente controla la extension sin tocar
	// max_tokens; crudo, el upstream valida low/medium/high.
	if len(fwd.Verbosity) > 0 {
		payload["verbosity"] = fwd.Verbosity
	}
	return payload
}

type chatChoice struct {
	Index        int         `json:"index"`
	Message      chatMessage `json:"message"`
	FinishReason string      `json:"finish_reason,omitempty"`
}

type chatResponse struct {
	ID      string       `json:"id"`
	Object  string       `json:"object"`
	Created int64        `json:"created,omitempty"`
	Model   string       `json:"model,omitempty"`
	Choices []chatChoice `json:"choices"`
	Usage   struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
		TotalTokens      int `json:"total_tokens"`
	} `json:"usage"`
	Router struct {
		Tier           string  `json:"tier"`
		Provider       string  `json:"provider"`
		Model          string  `json:"model"`
		Domain         string  `json:"domain"`
		Mode           string  `json:"mode"`
		Complexity     float64 `json:"complexity"`
		Escalations    int     `json:"escalations"`
		CostUSD        float64 `json:"cost_usd"`
		SavingsPct     float64 `json:"savings_pct"`
		BudgetExceeded bool    `json:"budget_exceeded"`
		Agent          string  `json:"agent,omitempty"`
		Decider        string  `json:"decider,omitempty"`
	} `json:"autotier"`
}

// Server expone gateway OpenAI-compatible + health.
type Server struct {
	cfg     Config
	cache   map[string]cacheEntry
	mu      sync.Mutex
	learn   *learn.State
	learnMu sync.Mutex
	rng     *rand.Rand
	rl      *rateLimiter // nil = rate limit off (RateLimitPerMin < 0)
	// rlAnon: bucket aparte para requests con auth fallida (nil = sin
	// ProxyKey o rate limit off). El flood/brute-force sin key gasta
	// este bucket, nunca el principal: sin la separacion, un atacante
	// sin la key devolvia 429 a los clientes autenticados (CWE-770).
	rlAnon *rateLimiter
	// breaker: circuit-breaker por modelo — un upstream que falla N veces
	// seguidas se abre por cooldown y el Pick lo salta: los requests sobre
	// un upstream caido fallan FAST (502 inmediato del cascade) en vez de
	// esperar el timeout completo (120s) en CADA request.
	breaker *provider.Breaker
	// inflight: slots de concurrencia (nil = off). Un request en vuelo
	// toma un slot durante toda su vida (incluida la stream SSE) y lo
	// devuelve al terminar; select sin bloqueo para rechazar al lleno.
	inflight chan struct{}
	metrics  gatewayMetrics
	// readyz: veredicto cacheado del probe al upstream + ventana. El
	// endpoint esta exento de auth/rate-limit/techo, asi que sin esto un
	// flood sin key abria una conexion saliente por request (CWE-770) y
	// el err de transporte filtraba la URL interna (CWE-209). Ver readyz.go.
	readyzMu sync.Mutex
	readyzAt time.Time
	readyzV  readyzVerdict
}

// cacheEntry: el cache de routing se guarda con timestamp para poder
// desalojar las entradas mas viejas cuando alcanza el techo. Sin techo,
// prompts unicos infinitos (patron agentico) crecian el map sin limites:
// agotamiento de memoria sin gastar cuota (CWE-770, el mismo hueco que se
// cerro en el rate limiter de huntdeck).
type cacheEntry struct {
	resp chatResponse
	at   time.Time
}

const defaultCacheMaxEntries = 4096

// defaultMaxInFlight: techo por defecto de requests en vuelo. Generoso
// para un router local (el cuello de botella real es el upstream), pero
// finito: una rafaga de N clientes locales sin techo multiplica el 4 MiB
// de body por request hasta agotar memoria.
const defaultMaxInFlight = 128

// cacheMaxEntries: techo vigente del cache de routing.
func (s *Server) cacheMaxEntries() int {
	if s.cfg.CacheMaxEntries < 0 {
		return -1
	}
	if s.cfg.CacheMaxEntries == 0 {
		return defaultCacheMaxEntries
	}
	return s.cfg.CacheMaxEntries
}

// appendRecord centraliza la escritura del log: con Quiet no toca el
// disco (ni siquiera abre el archivo). El learn sigue operando en memoria.
func (s *Server) appendRecord(r store.Record) {
	if s.cfg.Quiet {
		return
	}
	_ = store.AppendWithLimit(s.cfg.LogPath, r, s.logMaxBytes())
}

// logMaxBytes: techo vigente del log JSONL (negativo = sin rotacion).
func (s *Server) logMaxBytes() int64 {
	if s.cfg.LogMaxBytes < 0 {
		return -1
	}
	if s.cfg.LogMaxBytes == 0 {
		return store.DefaultLogMaxBytes
	}
	return s.cfg.LogMaxBytes
}

// evictOldestCacheEntries: desaloja el ~25% mas viejo cuando el cache
// alcanza el techo (amortizado; llama con s.mu tomado).
func (s *Server) evictOldestCacheEntries() {
	cap := s.cacheMaxEntries()
	if cap <= 0 || len(s.cache) <= cap {
		return
	}
	target := cap / 4
	if target < 1 {
		target = 1
	}
	type entry struct {
		key string
		at  time.Time
	}
	all := make([]entry, 0, len(s.cache))
	for k, v := range s.cache {
		all = append(all, entry{key: k, at: v.at})
	}
	// Partial sort por antiguedad: basta con traer los `target` mas viejos.
	for i := 0; i < target && i < len(all); i++ {
		minIdx := i
		for j := i + 1; j < len(all); j++ {
			if all[j].at.Before(all[i].at) {
				minIdx = j
			}
		}
		all[i], all[minIdx] = all[minIdx], all[i]
		for _, e := range all[i : i+1] {
			delete(s.cache, e.key)
		}
	}
}

func New(cfg Config) *Server {
	if cfg.LogPath == "" {
		cfg.LogPath = "autotier.log.jsonl"
	}
	// Techo del cache: 0 = default (4096); negativo = sin techo (opt-in
	// explicito, documentado como riesgo de memoria).
	if cfg.CacheMaxEntries < 0 {
		cfg.CacheMaxEntries = -1
	} else if cfg.CacheMaxEntries == 0 {
		cfg.CacheMaxEntries = defaultCacheMaxEntries
	}
	if cfg.Mode == "" {
		cfg.Mode = policy.ModeCost
	}
	// Slots de concurrencia: 0 = default; negativo = off (opt-in).
	if cfg.MaxInFlight < 0 {
		cfg.MaxInFlight = -1
	} else if cfg.MaxInFlight == 0 {
		cfg.MaxInFlight = defaultMaxInFlight
	}
	s := &Server{cfg: cfg, cache: map[string]cacheEntry{}, rng: rand.New(rand.NewSource(time.Now().UnixNano())), breaker: provider.NewBreaker()}
	if cfg.MaxInFlight > 0 {
		s.inflight = make(chan struct{}, cfg.MaxInFlight)
	}
	if cfg.RateLimitPerMin >= 0 {
		perMin := cfg.RateLimitPerMin
		if perMin == 0 {
			perMin = defaultRateLimitPerMin
		}
		s.rl = newRateLimiter(perMin)
		// Bucket anonimo para auth fallida, mismo rate que el principal:
		// el brute-force sigue acotado pero ya no toca la cuota de los
		// autenticados.
		if cfg.ProxyKey != "" {
			s.rlAnon = newRateLimiter(perMin)
		}
	}
	if cfg.LearnPath != "" {
		if st, err := learn.Load(cfg.LearnPath); err == nil {
			s.learn = st
		} else {
			s.learn = learn.New()
		}
	}
	return s
}

// decideTier aplica el bandit si hay estado y aprendizaje permitido.
// El pin de agente fijo siempre gana sobre learn.
func (s *Server) decideTier(dec policy.Decision, domain string, allowLearn bool) (tier, decider string) {
	if s.learn == nil || !allowLearn {
		return dec.Tier, "rules"
	}
	s.learnMu.Lock()
	defer s.learnMu.Unlock()
	eligible := catalog.Eligible(catalog.Default(), domain, dec.MinScore)
	out := s.learn.Override(learn.Input{
		RulesTier: dec.Tier, Eligible: eligible,
		Complexity: dec.Complexity, Domain: domain, RNG: s.rng,
	})
	if out.Reason == "rules-cold" || out.Reason == "rules-unranked" || out.Reason == "rules-ok" {
		return out.Tier, "rules"
	}
	return out.Tier, "learn:" + out.Reason
}

// observeLearn registra el outcome en el bandit y persiste.
// El tier inicial aprende de si basto (sin escalacion + pass);
// el tier final aprende de si resolvio (pass).
func (s *Server) observeLearn(initialTier, finalTier, domain string, esc int, pass bool) {
	if s.learn == nil || s.cfg.LearnPath == "" {
		return
	}
	s.learnMu.Lock()
	defer s.learnMu.Unlock()
	if initialTier == finalTier {
		s.learn.Observe(initialTier, domain, pass)
	} else {
		s.learn.Observe(initialTier, domain, esc == 0 && pass)
		s.learn.Observe(finalTier, domain, pass)
	}
	_ = s.learn.Save(s.cfg.LearnPath)
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte("ok"))
	})
	mux.HandleFunc("/v1/models", serveModels)
	mux.HandleFunc("/v1/chat/completions", s.handleChat)
	mux.HandleFunc("/v1/messages", s.handleAnthropic)
	mux.HandleFunc("/v1/messages/count_tokens", s.handleCountTokens)
	mux.HandleFunc("/v1/responses", s.handleResponses)
	mux.HandleFunc("/metrics", s.handleMetrics)
	mux.HandleFunc("/readyz", s.handleReadyz)
	guarded := http.Handler(mux)
	// Orden de ejecucion (envolvente -> interior): auth -> rate limit ->
	// concurrencia -> mux; se aplican de dentro hacia afuera. La auth va
	// FUERA para que un request sin key no gaste bucket compartido ni
	// slot: con la auth en el interior, el flood anonimo agotaba la
	// cuota global y el gateway devolvia 429 a sus propios clientes
	// legitimos (CWE-770) y los requests rechazados ocupaban slots.
	// Solo un request autenticado que paso el bucket ocupa slot. Las
	// fallas de auth gastan el bucket aparte rlAnon (dentro de la auth).
	// Probes (/healthz, /readyz) y /metrics quedan fuera de los techos
	// dentro de la propia middleware.
	guarded = s.concurrencyMiddleware(guarded)
	if s.rl != nil {
		guarded = s.rateLimitMiddleware(guarded, s.rl)
	}
	if s.cfg.ProxyKey != "" {
		guarded = s.requireProxyAuth(guarded)
	}
	return guarded
}

// concurrencyMiddleware: techo de requests en vuelo (CWE-770). El rate
// limit cuenta por ventana de tiempo, no concurrencia real: una rafaga
// simultanea pasa el bucket y cada request bufferiza hasta 4 MiB de body
// (o mantiene una stream SSE abierta minutos) -> memoria/fds sin techo.
// Con todos los slots ocupados responde 503 honesto con Retry-After en
// vez de aceptar y explotar. Solo los 4 paths de carga: probes y
// /metrics deben seguir respondiendo cuando el gateway esta saturado.
func (s *Server) concurrencyMiddleware(next http.Handler) http.Handler {
	if s.inflight == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/chat/completions", "/v1/messages", "/v1/messages/count_tokens", "/v1/responses":
			// path de carga: pasa por el techo
		default:
			next.ServeHTTP(w, r)
			return
		}
		select {
		case s.inflight <- struct{}{}:
			defer func() { <-s.inflight }()
		default:
			s.metrics.busyRejected.Add(1)
			writeBusy(w, r.URL.Path)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// writeBusy: 503 en el error shape de cada path (mismo criterio que el
// 413 de bodies, #27) + Retry-After para que el cliente reintente en
// vez de martillar un gateway saturado.
func writeBusy(w http.ResponseWriter, path string) {
	const msg = "server busy: too many in-flight requests"
	w.Header().Set("Retry-After", "1")
	switch {
	case strings.HasPrefix(path, "/v1/messages"):
		// Anthropic: 503 = overloaded_error (no invalid_request_error).
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"type":  "error",
			"error": map[string]string{"type": "overloaded_error", "message": msg},
		})
	case strings.HasPrefix(path, "/v1/responses"):
		writeResponsesError(w, http.StatusServiceUnavailable, msg, "server_error")
	default: // OpenAI chat: forma estandar de error del chat completions
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"error": map[string]string{"message": msg, "type": "server_error"},
		})
	}
}

// requireProxyAuth cierra el gateway: sin auth valida, cualquiera que
// alcance el puerto (LAN, tunnel, puerto expuesto por error) gastaria la
// cuota upstream de pago y leeria el catalogo. Comparacion constant-time
// (crypto/subtle) para no abrir un oraculo de timing; /healthz se queda
// abierto porque orquestadores/probes solo preguntan liveness.
//
// Las fallas de auth consumen el bucket anonimo rlAnon, nunca el
// principal: sin esa separacion un flood sin key agotaba la cuota
// compartida y el gateway respondia 429 a sus propios clientes
// legitimos (CWE-770). El brute-force de la key queda igual de acotado
// (mismo rate) pero ya no toca la cuota de los autenticados.
func (s *Server) requireProxyAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" || r.URL.Path == "/readyz" {
			next.ServeHTTP(w, r)
			return
		}
		const prefix = "Bearer "
		got := r.Header.Get("Authorization")
		if !strings.HasPrefix(got, prefix) ||
			subtle.ConstantTimeCompare([]byte(got[len(prefix):]), []byte(s.cfg.ProxyKey)) != 1 {
			// Auth fallida: gasta el bucket anonimo (si esta activo).
			// Agotado -> 429 con la misma forma SDK que el rate limit
			// normal (sin revelar que el motivo es el bucket de auth).
			if s.rlAnon != nil && !s.rlAnon.allow() {
				writeRateLimited(w)
				return
			}
			w.Header().Set("WWW-Authenticate", `Bearer realm="autotier"`)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error": map[string]string{
					"message": "missing or invalid proxy key (Authorization: Bearer <AUTOTIER_PROXY_KEY>)",
					"type":    "authentication_error",
				},
			})
			return
		}
		next.ServeHTTP(w, r)
	})
}

// serveModels lista virtual + ejemplos (algunos clientes validan el catalogo).
func serveModels(w http.ResponseWriter, r *http.Request) {
	// ?tier=<alias|id>: filtra el catalogo a un solo tier (los clientes
	// 2026 que pinnean costo consultan el catalogo por tier en vez de
	// descargar todo y filtrar). Sin ?tier: comportamiento previo
	// ("auto" + ejemplos de todos). Tier invalido -> 400, como el resto
	// del gateway: un typo nunca se ignora en silencio.
	var ids []string
	if raw := r.URL.Query().Get("tier"); raw != "" {
		norm, ok := policy.NormalizeTier(raw)
		if !ok {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error": map[string]string{
					"message": "tier desconocido (usa haiku|balanced|frontier o sus IDs)",
					"type":    "invalid_request_error",
				},
			})
			return
		}
		for _, m := range catalog.Default() {
			if m.ID == norm {
				ids = append(ids, norm)
				ids = append(ids, m.Examples...)
			}
		}
	} else {
		ids = append(ids, "auto")
		for _, m := range catalog.Default() {
			ids = append(ids, m.Examples...)
		}
	}
	type item struct {
		ID     string `json:"id"`
		Object string `json:"object"`
	}
	out := map[string]any{"object": "list"}
	var data []item
	for _, id := range ids {
		data = append(data, item{ID: id, Object: "model"})
	}
	out["data"] = data
	writeJSON(w, out)
}

func firstNonEmpty(vs ...string) string {
	for _, v := range vs {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// fullHistoryText: todo el texto que se enviara al upstream (system +
// historial completo), para que el estimado de tokens cubra lo realmente
// enviado. Paridad con /v1/messages/count_tokens, que ya contaba todo el
// historial mientras el presupuesto del chat solo miraba el ultimo turno:
// en sesiones largas estIn subestimaba costo y el techo max-cost no
// mordia.
func fullHistoryText(ms []chatMessage) string {
	var sb strings.Builder
	for _, m := range ms {
		sb.WriteString(m.Content)
		sb.WriteString("\n")
	}
	return sb.String()
}

func lastUserText(ms []chatMessage) string {
	// Salta mensajes vacios: en un agentic loop el ultimo "user" suele ser
	// solo un tool_result (sin texto tras aplanar), y la tarea real esta en
	// un user anterior. Sin loops el resultado es identico al anterior.
	for i := len(ms) - 1; i >= 0; i-- {
		if ms[i].Role == "user" && strings.TrimSpace(ms[i].Content) != "" {
			return ms[i].Content
		}
	}
	for i := len(ms) - 1; i >= 0; i-- {
		if strings.TrimSpace(ms[i].Content) != "" {
			return ms[i].Content
		}
	}
	if len(ms) > 0 {
		return ms[len(ms)-1].Content
	}
	return ""
}

// nonEmptyArray dice si un campo JSON trae un array con elementos
// (top-level "tools", "tool_calls", ...). null, vacio y [] no cuentan.
func nonEmptyArray(raw json.RawMessage) bool {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" || s == "[]" {
		return false
	}
	var arr []json.RawMessage
	if err := json.Unmarshal(raw, &arr); err != nil {
		return false
	}
	return len(arr) > 0
}

// effectiveOutTokens respeta max_completion_tokens (estandar de los SDKs
// nuevos) sobre el deprecado max_tokens para el presupuesto y el cascade.
func effectiveOutTokens(req chatRequest) int {
	if req.MaxCompletionTokens > 0 {
		return req.MaxCompletionTokens
	}
	return req.MaxTokens
}

func cacheKey(model, agent, text string) string {
	h := sha256.Sum256([]byte(model + "\x00" + agent + "\x00" + text))
	return hex.EncodeToString(h[:])
}

// chatCacheKey: clave del cache de respuestas. El cache guarda la
// respuesta COMPLETA del modelo, asi que la clave cubre todo lo que la
// determina: historial completo (no solo el ultimo user msg), max_tokens,
// senal agentica, pin y deny efectivos (#33), y ahora tambien lo que
// decide el PAYLOAD y el cascade:
//   - schema crudo de tools/tool_choice/response_format/reasoning_effort:
//     dos requests con los mismos mensajes pero distintas herramientas
//     comparten historial, NO respuesta - servir los tool_calls cacheados
//     de otro schema hace ejecutar al cliente una funcion que no tiene.
//   - tests_failed: el gate lo trata como fallo siempre, asi que un
//     reintento del harness re-ejecuta el cascade y escala de tier. Sin
//     el campo en la clave el hit devolvia la MISMA respuesta fallida
//     (nunca escalada) y encima la marcaba como pass: el mecanismo de
//     reintento quedaba anulado en silencio.
//   - force-fail (X-Autotier-Force): la senal de demo degradaba la
//     respuesta y la cacheaba bajo la clave normal - el siguiente request
//     identico recibia el texto pobre con X-Autotier-Cached: true.
//   - muestreo (temperature/top_p/seed/stop/penalties): la respuesta del
//     modelo depende de ellos; sin el campo en la clave un hit servia la
//     respuesta de temperature=1 a un request de temperature=0 (el
//     determinismo que pide el cliente quedaba anulado en silencio).
//
// Los campos crudos viajan tal cual (distinta forma JSON = distinta
// clave): el falso miss cuesta una llamada upstream de mas, mientras que
// el falso hit sirve la respuesta de otro request. Extraida para que los
// tests blancos la reconstruyan sin duplicar el formato.
func chatCacheKey(req chatRequest, hasTools bool, pinTier string, deny []string, forceFail bool) string {
	keyMsgs, _ := json.Marshal(req.Messages)
	cacheText := fmt.Sprintf("%s\x01max=%d\x01tools=%t\x01tools_raw=%s\x01tool_choice=%s\x01response_format=%s\x01reasoning_effort=%s\x01tests_failed=%t\x01force_fail=%t\x01pin=%s\x01deny=%s\x01temperature=%s\x01top_p=%s\x01seed=%s\x01stop=%s\x01presence_penalty=%s\x01frequency_penalty=%s\x01user=%s\x01parallel_tool_calls=%s\x01logprobs=%s\x01top_logprobs=%s\x01logit_bias=%s\x01n=%s\x01verbosity=%s",
		keyMsgs, effectiveOutTokens(req), hasTools,
		rawField(req.Tools), rawField(req.ToolChoice), rawField(req.ResponseFormat),
		rawField(req.ReasoningEffort), req.TestsFailed, forceFail,
		pinTier, strings.Join(deny, ","),
		rawField(req.Temperature), rawField(req.TopP), rawField(req.Seed),
		rawField(req.Stop), rawField(req.PresencePenalty), rawField(req.FrequencyPenalty),
		rawField(req.User), rawField(req.ParallelToolCalls),
		rawField(req.Logprobs), rawField(req.TopLogprobs), rawField(req.LogitBias),
		rawField(req.N), rawField(req.Verbosity))
	return cacheKey(req.Model, "", cacheText)
}

// rawField: JSON crudo del request para la clave. Ausente -> "" (con %s
// un RawMessage nil imprimiria "<nil>" y colisionaria con el literal).
func rawField(b json.RawMessage) string {
	if len(b) == 0 {
		return ""
	}
	return string(b)
}

// applySampling copia los parametros de muestreo/control crudos de src a
// dst, campo a campo. El chatRequest interno de la via de agentes no lleva
// Messages (el prompt del agente va aparte); solo hereda el muestreo del
// cliente — un chat con temperature:0 y @mencion no puede correr la parte
// del agente con el default del upstream (determinismo a medias, frontera
// de #38). Nil-safe: sin src, dst queda como esta (MCP, sin muestreo).
func applySampling(dst, src *chatRequest) {
	if dst == nil || src == nil {
		return
	}
	dst.Temperature = src.Temperature
	dst.TopP = src.TopP
	dst.Seed = src.Seed
	dst.Stop = src.Stop
	dst.PresencePenalty = src.PresencePenalty
	dst.FrequencyPenalty = src.FrequencyPenalty
	dst.User = src.User
	dst.ParallelToolCalls = src.ParallelToolCalls
	dst.Logprobs = src.Logprobs
	dst.TopLogprobs = src.TopLogprobs
	dst.LogitBias = src.LogitBias
}

// samplingFingerprint: los campos de muestreo en crudo para la clave del
// cache de agentes — dos runs del mismo agente con distinta temperatura no
// comparten respuesta (mismo criterio que chatCacheKey).
func samplingFingerprint(src *chatRequest) string {
	if src == nil {
		return ""
	}
	return strings.Join([]string{
		rawField(src.Temperature), rawField(src.TopP), rawField(src.Seed),
		rawField(src.Stop), rawField(src.PresencePenalty), rawField(src.FrequencyPenalty),
		rawField(src.User), rawField(src.ParallelToolCalls),
		rawField(src.Logprobs), rawField(src.TopLogprobs), rawField(src.LogitBias),
	}, "\x00")
}

// estimateTokens ~ len/4, suficiente para presupuesto y ventana en MVP.
func estimateTokens(text string) int {
	n := len(text) / 4
	if n < 8 {
		n = 8
	}
	return n
}

func (s *Server) handleChat(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	body, err := readRequestBody(r)
	if err != nil {
		if err == errBodyTooLarge {
			http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "bad body", http.StatusBadRequest)
		return
	}
	// AUTOTIER_DUMP=1 vuelca el body crudo (debug de compatibilidad con harnesses).
	if os.Getenv("AUTOTIER_DUMP") == "1" {
		f, _ := os.OpenFile(s.cfg.LogPath+".dump", os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
		if f != nil {
			fmt.Fprintf(f, "### %s %s\n%s\n", r.Method, r.URL.Path, truncate(string(body), 4000))
			f.Close()
		}
	}
	var req chatRequest
	if err := json.Unmarshal(body, &req); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	// n>1 -> 400 honesto: el gateway entrega UNA respuesta por request
	// (cascade/gate/cache disenados para 1 choice). Descartarlo en silencio
	// haria que el cliente creyera tener N alternativas y recibiera una.
	// n=1 o ausente (el default) siguen su camino; n no-numerico -> 400
	// (no se adivina la intencion).
	if len(req.N) > 0 {
		var n int
		if err := json.Unmarshal(req.N, &n); err != nil || n < 1 || n > 128 {
			http.Error(w, "n: se requiere un entero entre 1 y 128 (el gateway entrega una respuesta por request; n>1 no esta soportado)", http.StatusBadRequest)
			return
		}
	}
	forceFail := r.Header.Get("X-Autotier-Force") == "fail-first"

	prompt := lastUserText(req.Messages)

	// Senal de clasificacion: los mensajes role=system se anteponen igual
	// que el system top-level de /v1/messages (paridad: el mismo request ya
	// no rutea barato en OpenAI y frontera en Anthropic). El payload que se
	// ejecuta y el path de agentes siguen usando el prompt de usuario.
	signal := prompt
	if sys := systemText(req.Messages); strings.TrimSpace(sys) != "" {
		signal = "System: " + sys + "\n\n" + prompt
	}

	// Via agentes nombrados: campo "agent", header X-Autotier-Agent,
	// o @menciones (orquestador por defecto). Incluye delegacion.
	agentName := req.Agent
	if agentName == "" {
		agentName = r.Header.Get("X-Autotier-Agent")
	}
	if agentName == "" && len(agents.Mentions(prompt)) > 0 {
		agentName = "orchestrator"
	}
	if agentName != "" {
		s.serveAgent(w, r, agentName, req, prompt, forceFail)
		return
	}

	hasImage := strings.Contains(strings.ToLower(signal), "[image]") ||
		strings.Contains(strings.ToLower(signal), "screenshot")
	// Senal agentica: tools top-level, tool_calls / role=tool en mensajes
	// OpenAI, o bloques tool_use/tool_result en /v1/messages (ya aplanados
	// a HasTools por flattenAnthropic). Suma +0.15 como [image].
	hasTools := req.HasTools || nonEmptyArray(req.Tools)
	if !hasTools {
		for _, m := range req.Messages {
			if m.HasTools {
				hasTools = true
				break
			}
		}
	}

	// Veto y pin SE LEEN ANTES del cache: la respuesta cacheada depende
	// del ruteo que ellos fijan, y la validacion de input no debe
	// depender de la suerte del cache (con hit, un deny malformado
	// pasaba sin 400 porque el parse estaba despues del hit).
	deny, denyErr := policy.ParseDeny(firstNonEmpty(r.Header.Get("X-Autotier-Deny"), req.Deny, strings.Join(s.cfg.Deny, ",")))
	if denyErr != nil {
		http.Error(w, denyErr.Error(), http.StatusBadRequest)
		return
	}
	pin := firstNonEmpty(r.Header.Get("X-Autotier-Pin"), req.Pin)
	pinTier := ""
	if pin != "" {
		p, ok := policy.NormalizeTier(pin)
		if !ok {
			http.Error(w, "pin desconocido: "+pin, http.StatusBadRequest)
			return
		}
		for _, d := range deny {
			if d == p {
				http.Error(w, fmt.Sprintf("pin %s esta en deny %v", p, deny), http.StatusBadRequest)
				return
			}
		}
		pinTier = p
	}

	// Cache exacta: la clave cubre TODO lo que determina la respuesta
	// guardada. Antes solo entraban system + ultimo mensaje de usuario
	// (#24 la diseno para el ruteo; despues el cache paso a guardar la
	// respuesta entera del modelo): dos sesiones con el mismo "ok"
	// final compartian el texto generado para la otra (CWE-200), y el
	// pin/deny ni entraba en la clave - un pin=frontier podia servir la
	// respuesta ruteada al tier barato en silencio.
	key := chatCacheKey(req, hasTools, pinTier, deny, forceFail)
	s.mu.Lock()
	if hit, ok := s.cache[key]; ok {
		hitResp := hit.resp
		s.mu.Unlock()
		s.appendRecord(store.Record{
			Tier: hitResp.Router.Tier, Provider: hitResp.Router.Provider, Model: hitResp.Router.Model,
			Domain: hitResp.Router.Domain, Mode: hitResp.Router.Mode,
			InTokens: hitResp.Usage.PromptTokens, OutTokens: hitResp.Usage.CompletionTokens,
			LatencyMs: 0, QualityPass: true, Cached: true, Decider: "cache",
		})
		s.metrics.requests.Add(1)
		s.metrics.cacheHits.Add(1)
		s.metrics.qualityPass.Add(1)
		setAutotierHeaders(w, hitResp, true)
		if req.Stream {
			// El hit sirve el usage REAL medido en el miss original (el
			// que guardo la respuesta cacheada); fabricar uno aqui
			// volvia a ser estimaciones con prompt=longitud de la respuesta.
			writeSSE(w, hitResp.Choices[0].Message.Content, hitResp.ID,
				hitResp.Usage.PromptTokens, hitResp.Usage.CompletionTokens)
			return
		}
		writeJSON(w, hitResp)
		return
	}
	s.mu.Unlock()

	domain := classifier.DetectDomain(signal)
	complexity := classifier.ScoreFull(signal, false, hasImage, hasTools, len(req.Messages))

	// estIn cuenta lo que realmente se envia: system + historial completo
	// + tools (paridad con count_tokens y con el costo upstream real);
	// signal sigue alimentando solo la clasificacion/routing.
	estIn := estimateTokens(fullHistoryText(req.Messages))
	if nonEmptyArray(req.Tools) {
		estIn += estimateTokens(string(req.Tools))
	}
	estOut := effectiveOutTokens(req)
	if estOut <= 0 {
		estOut = 512
	}
	// deny/pin ya estan validados antes del cache (arriba); aca solo se
	// fija el routing con ellos.
	decider := ""
	tier := ""
	var dec policy.Decision
	if pinTier != "" {
		tier, decider = pinTier, "pin"
		dec = policy.Decide(complexity, domain, s.cfg.Mode, s.cfg.MinTier, s.cfg.MaxCostUSD, estIn, estOut)
		dec.Tier = tier
	} else {
		var err error
		dec, err = policy.DecideWith(complexity, domain, s.cfg.Mode, s.cfg.MinTier, deny, s.cfg.MaxCostUSD, estIn, estOut)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		tier, decider = s.decideTier(dec, domain, true)
	}

	start := time.Now()
	// Streaming passthrough: con stream:true los deltas del upstream salen
	// en vivo (TTFT real). onStart fija los headers de decision justo antes
	// del primer byte (Tier/Model/Decider conocidos ahi). onRaw reemite los
	// chunks crudos con tool_calls (forma del upstream intacta); onFinish
	// guarda el finish_reason real para el cierre del stream.
	streamStarted := false
	var hooks *streamHooks
	if req.Stream {
		hooks = &streamHooks{
			onStart: func(startTier, model string, esc int) {
				w.Header().Set("X-Autotier-Tier", startTier)
				w.Header().Set("X-Autotier-Model", model)
				w.Header().Set("X-Autotier-Decider", decider)
				if esc > 0 {
					w.Header().Set("X-Autotier-Escalations", fmt.Sprintf("%d", esc))
				}
				streamStarted = true
			},
			onDelta: func(chunk string) {
				writeSSEChunk(w, chunk, "chatcmpl-autotier")
			},
			onRaw: func(data string) {
				writeSSERawChunk(w, data)
			},
		}
	}
	res, tier, prov, escalations, err := s.executeStream(tier, prompt, estOut, forceFail, &req, deny, hooks)
	if err != nil {
		if strings.Contains(err.Error(), "no healthy provider") {
			http.Error(w, err.Error(), http.StatusBadGateway)
		} else {
			// publicError reduce los errores de upstream a su forma
			// segura (CWE-209): sin URL interna ni cuerpo del proveedor.
			http.Error(w, publicError(err), http.StatusBadGateway)
		}
		return
	}
	latency := time.Since(start)

	final := catalog.ByID(catalog.Default(), tier)
	// Uso REAL cuando el upstream lo mando (ver #39): las estimaciones
	// solo son fallback (mock, upstream sin usage). El costo, el ahorro,
	// el registro y el usage de los tres wire formats se calculan de los
	// numeros que aqui queden - con estimaciones eran mentira de
	// precision para un gateway que vende ahorro de costo.
	inT := estIn
	outT := estimateTokens(res.Text)
	if res.PromptTokens > 0 || res.CompletionTokens > 0 {
		inT, outT = res.PromptTokens, res.CompletionTokens
	}
	cost := 0.0
	if final != nil {
		cost = catalog.CostFor(*final, inT, outT)
	}
	frontier := catalog.FrontierCost(inT, outT)
	savings := 0.0
	if frontier > 0 {
		savings = 100 * (frontier - cost) / frontier
	}

	resp := chatResponse{ID: "chatcmpl-autotier", Object: "chat.completion"}
	resp.Created = time.Now().Unix()
	resp.Choices = []chatChoice{{
		Index: 0,
		Message: chatMessage{
			Role:      "assistant",
			Content:   res.Text,
			ToolCalls: res.ToolCalls,
		},
		FinishReason: finishOrDefault(res),
	}}
	// n>1 (no-stream): las alternativas 1..N-1 del upstream viajan al
	// cliente tal cual (paridad con el estandar). El gate/cost/registro
	// evaluan la choice 0 — la canónica del cascade.
	resp.Choices = append(resp.Choices, res.ExtraChoices...)
	resp.Usage.PromptTokens = inT
	resp.Usage.CompletionTokens = outT
	resp.Usage.TotalTokens = inT + outT
	resp.Router.Tier = tier
	if prov != nil {
		resp.Router.Provider = prov.Provider
		resp.Router.Model = prov.Model
	}
	resp.Router.Domain = domain
	resp.Router.Mode = string(dec.Mode)
	resp.Router.Complexity = dec.Complexity
	resp.Router.Escalations = escalations
	resp.Router.CostUSD = cost
	resp.Router.SavingsPct = savings
	resp.Router.BudgetExceeded = dec.BudgetExceeded
	resp.Router.Decider = decider
	if prov != nil {
		resp.Model = prov.Model
	}

	pass := gate.Check(res.Text, req.TestsFailed).Pass
	s.appendRecord(store.Record{
		Tier: tier, Provider: resp.Router.Provider, Model: resp.Router.Model,
		Domain: domain, Mode: string(dec.Mode),
		InTokens: inT, OutTokens: outT, CostUSD: cost,
		LatencyMs:   float64(latency.Milliseconds()),
		Escalations: escalations,
		QualityPass: pass,
		Decider:     decider,
	})
	s.metrics.requests.Add(1)
	if escalations > 0 {
		s.metrics.escalations.Add(uint64(escalations))
	}
	if pass {
		s.metrics.qualityPass.Add(1)
	} else {
		s.metrics.qualityFail.Add(1)
	}
	// Lo pineado por el usuario no entrena al bandit.
	if decider != "pin" {
		s.observeLearn(dec.Tier, tier, domain, escalations, pass)
	}
	setAutotierHeaders(w, resp, false)

	s.mu.Lock()
	s.cache[key] = cacheEntry{resp: resp, at: time.Now()}
	if len(s.cache) > s.cacheMaxEntries() {
		s.evictOldestCacheEntries()
	}
	s.mu.Unlock()
	if req.Stream {
		if streamStarted {
			if res.PassthroughDone {
				// Streaming n>1: el passthrough crudo ya reenvio TODO el
				// stream del upstream (deltas indexados, usage, [DONE]) —
				// añadir el cierre del proxy duplicaria el [DONE].
				return
			}
			// Passthrough ya emitio los deltas en vivo: solo cierre con el
			// finish_reason real del upstream (tool_calls/stop/...).
			writeSSEFinish(w, resp.ID, resp.Usage.PromptTokens, resp.Usage.CompletionTokens, resp.Choices[0].FinishReason)
			return
		}
		writeSSE(w, res.Text, resp.ID, inT, outT)
		return
	}
	writeJSON(w, resp)
}

// maxRequestBody: techo de body por request (4 MiB). Leer con limite+1
// permite distinguir "exactamente en el limite" de "truncado": sin esto un
// body gigante se cortaba en silencio y el JSON roto devolvia un 400
// "bad json" mentirosa en vez de un 413 honesto.
const maxRequestBody = 4 << 20

var errBodyTooLarge = fmt.Errorf("request body exceeds %d bytes", maxRequestBody)

func readRequestBody(r *http.Request) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r.Body, maxRequestBody+1))
	if err != nil {
		return nil, err
	}
	if len(b) > maxRequestBody {
		return nil, errBodyTooLarge
	}
	return b, nil
}

// upstreamTimeout: timeout por tier (default 120 s sin entrada).
func (s *Server) upstreamTimeout(tier string) time.Duration {
	if timeout, ok := s.cfg.UpstreamTimeouts[tier]; ok && timeout > 0 {
		return timeout
	}
	return 120 * time.Second
}

// completeStream llama al upstream pidiendo stream:true y emite cada delta
// A MEDIDA que llega (TTFT real). h.onDelta recibe texto; h.onRaw recibe el
// data crudo de los chunks con tool_calls (no se reescribe su forma);
// h.onFinish reporta el finish_reason real del upstream. fwd reenvia los
// campos agentic del cliente original. Mock: emite el texto de una vez.
func (s *Server) completeStream(tier, model, prompt string, outTokens int, forcePoor bool, h *streamHooks, fwd *chatRequest) (execResult, error) {
	if s.cfg.Mock || s.cfg.UpstreamURL == "" {
		text := mockComplete(tier, prompt, forcePoor)
		if h != nil && h.onDelta != nil && text != "" {
			h.onDelta(text)
		}
		return execResult{Text: text}, nil
	}
	upstream := strings.TrimRight(s.cfg.UpstreamURL, "/") + "/chat/completions"
	payload := upstreamPayload(model, prompt, outTokens, true, fwd)
	// El gateway pide usage al upstream EN NOMBRE del cliente: sin
	// stream_options el upstream no emite el chunk final de usage y el
	// cliente recibia estimaciones locales como si fueran conteos reales
	// (la via no-stream ya los trae; solo el stream los perdia).
	payload["stream_options"] = map[string]any{"include_usage": true}
	b, _ := json.Marshal(payload)
	client := &http.Client{Timeout: s.upstreamTimeout(tier)}
	upReq, err := http.NewRequest(http.MethodPost, upstream, bytes.NewReader(b))
	if err != nil {
		return execResult{}, err
	}
	upReq.Header.Set("Content-Type", "application/json")
	if s.cfg.UpstreamAPIKey != "" {
		upReq.Header.Set("Authorization", "Bearer "+s.cfg.UpstreamAPIKey)
	}
	resp, err := client.Do(upReq)
	if err != nil {
		// Err de transporte: trae la URL interna del upstream (CWE-209).
		return execResult{}, newUpstreamError(0, err.Error())
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		rb, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
		return execResult{}, newUpstreamError(resp.StatusCode, truncate(string(rb), 300))
	}
	var acc strings.Builder
	finish := ""
	var usage *struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
	}
	// n>1 (streaming): los deltas del upstream llegan INDEXADOS por choice
	// — el passthrough crudo los reenvia tal cual (el cliente OpenAI los
	// acumula por index) y el proxy solo acumula el index 0 para el
	// gate/cost. El stream sintetizado es lineal y romperia el multi-choice.
	multi := false
	if fwd != nil && len(fwd.N) > 0 {
		var n int
		if json.Unmarshal(fwd.N, &n) == nil && n > 1 {
			multi = true
		}
	}
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 1024*1024), 1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "[DONE]" {
			// Passthrough multi-choice: el cierre del upstream viaja tal
			// cual (el writeSSEFinish del proxy duplicaria el [DONE]).
			if multi && h != nil && h.onRaw != nil {
				h.onRaw(data)
			}
			break
		}
		var chunk struct {
			Choices []struct {
				Index int `json:"index"`
				Delta struct {
					Content   string            `json:"content"`
					ToolCalls []json.RawMessage `json:"tool_calls"`
				} `json:"delta"`
				FinishReason *string `json:"finish_reason"`
			} `json:"choices"`
			Usage *struct {
				PromptTokens     int `json:"prompt_tokens"`
				CompletionTokens int `json:"completion_tokens"`
			} `json:"usage"`
		}
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			continue
		}
		// Chunk de usage (include_usage): choices vacio, antes de [DONE].
		// El guard len(Choices)==0 lo descartaba aunque se hubiera pedido.
		if chunk.Usage != nil {
			usage = chunk.Usage
		}
		// Passthrough multi-choice: TODOS los chunks del upstream (deltas
		// indexados, finish de cada choice, chunk de usage) viajan crudos;
		// el proxy solo acumula el index 0 para el gate/cost. El onDelta no
		// corre (el crudo ya lleva el content — sin duplicados en el cliente).
		if multi && h != nil && h.onRaw != nil {
			h.onRaw(data)
			for _, c := range chunk.Choices {
				if c.Index != 0 {
					continue
				}
				if c.FinishReason != nil && *c.FinishReason != "" {
					finish = *c.FinishReason
				}
				if c.Delta.Content != "" {
					acc.WriteString(c.Delta.Content)
				}
			}
			continue
		}
		if len(chunk.Choices) == 0 {
			continue
		}
		choice := chunk.Choices[0]
		if choice.FinishReason != nil && *choice.FinishReason != "" {
			finish = *choice.FinishReason
		}
		// tool_calls: reemitir el chunk crudo tal cual al cliente (los
		// deltas index/id/function no se reescriben). Si el mismo chunk
		// trae content, onDelta lo emite aparte: el SDK lo concatena.
		if len(choice.Delta.ToolCalls) > 0 && h != nil && h.onRaw != nil {
			h.onRaw(data)
		}
		if c := choice.Delta.Content; c != "" {
			acc.WriteString(c)
			if h != nil && h.onDelta != nil {
				h.onDelta(c)
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return streamResult(acc.String(), finish, usage, multi), err
	}
	return streamResult(acc.String(), finish, usage, multi), nil
}

// streamResult arma el execResult del stream con el usage real cuando el
// upstream lo envio; 0/0 si no (mock, upstream sin include_usage) y el
// caller cae a las estimaciones.
func streamResult(text, finish string, usage *struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
}, multi bool) execResult {
	res := execResult{Text: text, Finish: finish, PassthroughDone: multi}
	if usage != nil {
		res.PromptTokens = usage.PromptTokens
		res.CompletionTokens = usage.CompletionTokens
	}
	return res
}

// complete llama al upstream o al mock determinista. fwd lleva los campos
// agentic del cliente original (tools/tool_choice/...) para reenviarlos.
func (s *Server) complete(tier, model, prompt string, outTokens int, forcePoor bool, fwd *chatRequest) (execResult, error) {
	if s.cfg.Mock || s.cfg.UpstreamURL == "" {
		return execResult{Text: mockComplete(tier, prompt, forcePoor)}, nil
	}
	upstream := strings.TrimRight(s.cfg.UpstreamURL, "/") + "/chat/completions"
	payload := upstreamPayload(model, prompt, outTokens, false, fwd)
	b, _ := json.Marshal(payload)
	client := &http.Client{Timeout: s.upstreamTimeout(tier)}
	upReq, err := http.NewRequest(http.MethodPost, upstream, bytes.NewReader(b))
	if err != nil {
		return execResult{}, err
	}
	upReq.Header.Set("Content-Type", "application/json")
	if s.cfg.UpstreamAPIKey != "" {
		upReq.Header.Set("Authorization", "Bearer "+s.cfg.UpstreamAPIKey)
	}
	resp, err := client.Do(upReq)
	if err != nil {
		// Err de transporte: trae la URL interna del upstream (CWE-209).
		return execResult{}, newUpstreamError(0, err.Error())
	}
	defer resp.Body.Close()
	rb, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if resp.StatusCode >= 300 {
		return execResult{}, newUpstreamError(resp.StatusCode, truncate(string(rb), 300))
	}
	// Intenta forma OpenAI; si no, devuelve texto crudo.
	var parsed chatResponse
	if err := json.Unmarshal(rb, &parsed); err == nil && len(parsed.Choices) > 0 {
		// n>1 (no-stream): las choices 1..N-1 viajan al cliente tal cual
		// (paridad con el estandar); la 0 es la que evalua el cascade/gate.
		var extras []chatChoice
		for i := 1; i < len(parsed.Choices); i++ {
			c := parsed.Choices[i]
			c.Index = i
			extras = append(extras, c)
		}
		return execResult{
			Text:      parsed.Choices[0].Message.Content,
			ToolCalls: parsed.Choices[0].Message.ToolCalls,
			Finish:    parsed.Choices[0].FinishReason,
			// El upstream ya trae el conteo real en la respuesta no-stream;
			// antes se parseaba y se descartaba, y el cliente recibia
			// estimaciones locales como si fueran usage.
			PromptTokens:     parsed.Usage.PromptTokens,
			CompletionTokens: parsed.Usage.CompletionTokens,
			ExtraChoices:     extras,
		}, nil
	}
	var generic struct {
		Content string `json:"content"`
		Text    string `json:"text"`
	}
	if err := json.Unmarshal(rb, &generic); err == nil && (generic.Content != "" || generic.Text != "") {
		return execResult{Text: generic.Content + generic.Text}, nil
	}
	return execResult{Text: string(rb)}, nil
}

// mockComplete determinista para demos/tests sin API keys.
func mockComplete(tier, prompt string, forcePoor bool) string {
	if forcePoor {
		return "No estoy seguro, podria ser varias cosas."
	}
	short := truncate(prompt, 60)
	switch tier {
	case catalog.TierHaiku:
		return "Hallazgos: " + short + " — ver archivos citados. Sin cambios propuestos."
	case catalog.TierFrontier:
		return "Plan frontera:\n1) Alcance y riesgos\n2) Diseno por capas\n3) Migracion por pasos con rollback\n4) Tests + observabilidad\nContexto: " + short
	default:
		return "Implementacion:\n- Cambio acotado por pasos\n- Tests que lo cubren\n- Verificacion local\nContexto: " + short
	}
}

// handleAnthropic acepta /v1/messages y lo traduce al flujo interno,
// respondiendo en forma Anthropic minima. Suficiente para Cline/Windsurf/Cursor.
// Acepta content como string o array de bloques (la forma real que mandan
// Claude Code/Cline/Windsurf) y system top-level string o bloques;
// ver flattenAnthropic en anthropic.go.
func (s *Server) handleAnthropic(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	b, err := readRequestBody(r)
	if err == errBodyTooLarge {
		writeAnthropicJSONError(w, http.StatusRequestEntityTooLarge, "request body too large")
		return
	}
	if err != nil {
		http.Error(w, "bad body", http.StatusBadRequest)
		return
	}
	flat, err := flattenAnthropic(b)
	if err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	// Reusa el handler OpenAI construyendo un sub-request.
	// Paridad cuerpo: pin/deny/tests_failed viajan igual que en
	// /v1/chat/completions (antes se caian en silencio y el router
	// decidia por reglas aunque el cliente pidiera pin). Headers
	// X-Autotier-Pin/Deny ya funcionaban por copia de r.Header.
	// La senal agentica (HasTools/tools) tambien viaja: sin ella el loop
	// con herramientas ruteaba como prompt simple tras el reenvio.
	sub, _ := json.Marshal(chatRequest{Model: flat.Model, Messages: flat.Messages, MaxTokens: flat.MaxTokens, Agent: flat.Agent, Pin: flat.Pin, Deny: flat.Deny, TestsFailed: flat.TestsFailed, HasTools: flat.HasTools, Tools: flat.Tools, ToolChoice: flat.ToolChoice, Temperature: flat.Temperature, TopP: flat.TopP, Stop: flat.Stop})
	r2, _ := http.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(sub))
	r2.Header = r.Header
	rec := &captureWriter{header: http.Header{}}
	s.handleChat(rec, r2)
	if rec.status >= 400 {
		msg := strings.TrimSpace(rec.body.String())
		if flat.Stream {
			writeAnthropicSSEError(w, rec.status, msg)
			return
		}
		http.Error(w, msg, rec.status)
		return
	}
	var cr chatResponse
	if err := json.Unmarshal(rec.body.Bytes(), &cr); err != nil || len(cr.Choices) == 0 {
		if flat.Stream {
			writeAnthropicSSEError(w, http.StatusBadGateway, "autotier error")
			return
		}
		http.Error(w, "autotier error", http.StatusBadGateway)
		return
	}
	// El sub-request corrio contra captureWriter: los headers X-Autotier-*
	// de esa respuesta no llegan al cliente - replicarlos en la real.
	setAutotierHeaders(w, cr, false)
	text := cr.Choices[0].Message.Content
	toolCalls := parseToolCalls(cr.Choices[0].Message.ToolCalls)
	if flat.Stream {
		writeAnthropicSSE(w, cr)
		return
	}
	content := []map[string]any{}
	if text != "" || len(toolCalls) == 0 {
		content = append(content, map[string]any{"type": "text", "text": text})
	}
	for i, tc := range toolCalls {
		// input debe ser un objeto JSON: arguments es un string; si no
		// parsea (o viene vacio) -> objeto vacio, nunca string crudo.
		var input any = map[string]any{}
		if tc.Function.Arguments != "" {
			var parsed any
			if err := json.Unmarshal([]byte(tc.Function.Arguments), &parsed); err == nil {
				input = parsed
			}
		}
		content = append(content, map[string]any{
			"type":  "tool_use",
			"id":    toolCallID(tc, i),
			"name":  tc.Function.Name,
			"input": input,
		})
	}
	stopReason := "end_turn"
	if len(toolCalls) > 0 {
		stopReason = "tool_use"
	}
	out := map[string]any{
		"id":            "msg_autotier",
		"type":          "message",
		"role":          "assistant",
		"content":       content,
		"model":         cr.Router.Model,
		"stop_reason":   stopReason,
		"usage":         map[string]int{"input_tokens": cr.Usage.PromptTokens, "output_tokens": cr.Usage.CompletionTokens},
		"autotier_tier": cr.Router.Tier,
	}
	writeJSON(w, out)
}

type captureWriter struct {
	header http.Header
	body   bytes.Buffer
	status int
}

func (c *captureWriter) Header() http.Header { return c.header }
func (c *captureWriter) Write(b []byte) (int, error) {
	if c.status == 0 {
		c.status = 200
	}
	return c.body.Write(b)
}
func (c *captureWriter) WriteHeader(s int) { c.status = s }

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// writeSSEChunk emite UN delta en vivo (passthrough): setea headers SSE
// (idempotente; tras el primer Write ya no surten efecto) y flushea.
func writeSSEChunk(w http.ResponseWriter, chunk, id string) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	b, _ := json.Marshal(map[string]any{
		"id": id, "object": "chat.completion.chunk", "created": time.Now().Unix(),
		"choices": []map[string]any{
			{"index": 0, "delta": map[string]string{"content": chunk}},
		},
	})
	fmt.Fprintf(w, "data: %s\n\n", b)
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}

// writeSSERawChunk reemite un chunk SSE del upstream TAL CUAL (data crudo).
// Es el camino de los tool_calls: los deltas index/id/function no se
// reescriben porque el cliente los acumula por index; inventar la forma
// aqui romperia los SDK. Idempotente con writeSSEChunk.
func writeSSERawChunk(w http.ResponseWriter, data string) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	fmt.Fprintf(w, "data: %s\n\n", data)
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}

// finishOrDefault: el finish_reason real del upstream; vacio -> stop
// (mock o upstream sin senal). Con tool_calls y sin senal explicita,
// tool_calls es lo correcto: los SDK lo usan para disparar el loop.
func finishOrDefault(res execResult) string {
	if res.Finish != "" {
		return res.Finish
	}
	if len(res.ToolCalls) > 0 {
		return "tool_calls"
	}
	return "stop"
}

// writeSSEFinish cierra un stream passthrough: chunk final con
// finish_reason real (stop por defecto) + usage, luego [DONE] (sin esto
// algunos SDK repiten la llamada en loop).
func writeSSEFinish(w http.ResponseWriter, id string, promptTokens, completionTokens int, finish string) {
	if finish == "" {
		finish = "stop"
	}
	emit := func(v any) {
		b, _ := json.Marshal(v)
		fmt.Fprintf(w, "data: %s\n\n", b)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
	}
	emit(map[string]any{
		"id": id, "object": "chat.completion.chunk", "created": time.Now().Unix(),
		"choices": []map[string]any{
			{"index": 0, "delta": map[string]string{}, "finish_reason": finish},
		},
		"usage": map[string]int{
			"prompt_tokens":     promptTokens,
			"completion_tokens": completionTokens,
			"total_tokens":      promptTokens + completionTokens,
		},
	})
	fmt.Fprint(w, "data: [DONE]\n\n")
}

// writeSSE emite la respuesta en Server-Sent Events (clientes como OpenCode
// piden stream:true). Trocea en 3 partes, cierra con finish_reason:stop
// (sin esto algunos SDK repiten la llamada en loop) y luego [DONE].
// writeSSE emite la respuesta cacheada en Server-Sent Events (clientes
// como OpenCode piden stream:true). Trocea en 3 partes, cierra con
// finish_reason:stop (sin esto algunos SDK repiten la llamada en loop)
// y usage con los tokens REALES del hit (los guardados en el cache al
// miss original): fabricarlos aqui volvia a reportar estimaciones, y
// prompt_tokens era la longitud de la propia respuesta.
func writeSSE(w http.ResponseWriter, text, id string, promptTokens, completionTokens int) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	emit := func(v any) {
		b, _ := json.Marshal(v)
		fmt.Fprintf(w, "data: %s\n\n", b)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
	}
	runes := []rune(text)
	n := len(runes)
	parts := 3
	if n < 3 {
		parts = 1
	}
	for i := 0; i < parts; i++ {
		chunk := string(runes[i*n/parts : (i+1)*n/parts])
		emit(map[string]any{
			"id": id, "object": "chat.completion.chunk", "created": time.Now().Unix(),
			"choices": []map[string]any{
				{"index": 0, "delta": map[string]string{"content": chunk}},
			},
		})
	}
	emit(map[string]any{
		"id": id, "object": "chat.completion.chunk", "created": time.Now().Unix(),
		"choices": []map[string]any{
			{"index": 0, "delta": map[string]string{}, "finish_reason": "stop"},
		},
		"usage": map[string]int{
			"prompt_tokens": promptTokens, "completion_tokens": completionTokens,
			"total_tokens": promptTokens + completionTokens,
		},
	})
	fmt.Fprint(w, "data: [DONE]\n\n")
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}
