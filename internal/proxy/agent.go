package proxy

import (
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/cruzamilcars/autotier/internal/agents"
	"github.com/cruzamilcars/autotier/internal/catalog"
	"github.com/cruzamilcars/autotier/internal/classifier"
	"github.com/cruzamilcars/autotier/internal/gate"
	"github.com/cruzamilcars/autotier/internal/policy"
	"github.com/cruzamilcars/autotier/internal/provider"
	"github.com/cruzamilcars/autotier/internal/store"
)

// AgentCallOpts controla una invocacion nombrada.
type AgentCallOpts struct {
	Context     string // handoff tipo fork: conversacion previa heredada
	Parent      string // quien delego ("" = usuario directo)
	Depth       int    // nivel de anidamiento actual
	MaxTokens   int
	TestsFailed bool
	ForceFail   bool // demo: primer intento pobre para probar cascade
	MinTier     string
	MaxCostUSD  float64
	Mode        policy.Mode
	Deny        []string // tiers vetados (fail closed si no queda alternativa)
	Pin         string   // tier forzado por el usuario (gana a todo salvo deny)
	// Sampling: los parametros de muestreo/control crudos del chatRequest
	// del cliente (temperature/top_p/...). Sin esto, un chat con
	// temperature:0 y @mencion corria la parte del agente con el default
	// del upstream: determinismo a medias (frontera de #38). Los sub-
	// agentes lo heredan en la delegacion; nil = sin muestreo (MCP).
	Sampling *chatRequest
}

type SubCall struct {
	Agent       string
	Tier        string
	Escalations int
	CostUSD     float64
}

type AgentResult struct {
	Agent          string
	Tier           string
	Provider       string
	Model          string
	Domain         string
	Mode           string
	Complexity     float64
	Escalations    int
	CostUSD        float64
	SavingsPct     float64
	BudgetExceeded bool
	QualityPass    bool
	LatencyMs      float64
	Decider        string
	Text           string
	// Tokens reportados (reales si el upstream los mando, estimados si no);
	// el handler los copia a out.Usage sin recalcular.
	PromptTokens     int
	CompletionTokens int
	Subs             []SubCall
}

// execute corre el cascade barato-primero para un prompt ya resuelto.
// Extraido del handler para reusarlo en llamadas de agentes. sampling
// (puede ser nil) arrastra el muestreo/control crudo del cliente al
// chatRequest interno de la ejecucion.
func (s *Server) execute(tier, prompt string, estOut int, forceFail, testsFailed bool, deny []string, sampling *chatRequest) (res execResult, finalTier string, prov *provider.Candidate, escalations int, err error) {
	internal := &chatRequest{TestsFailed: testsFailed}
	applySampling(internal, sampling)
	return s.executeStream(tier, prompt, estOut, forceFail, internal, deny, nil)
}

// executeStream es execute con streaming real: h.onDelta recibe cada chunk
// de texto del upstream A MEDIDA que llega (TTFT en vivo, no bufferizado);
// h.onRaw los chunks crudos con tool_calls; h.onFinish el finish_reason
// real. req (puede ser nil) arrastra los campos agentic del cliente
// original (tools/tool_choice/...) hasta el payload del upstream y
// tests_failed para el gate. Reglas de seguridad del cascade en vivo: una
// vez emitido el primer delta NO se reintenta (el cliente ya vio texto
// parcial; un segundo intento duplicaria la salida) - el texto parcial se
// acepta como respuesta. h.onStart avisa metadata (tier/modelo/escaladas)
// justo antes del primer delta, momento en que los headers HTTP todavia
// pueden setearse.
func (s *Server) executeStream(tier, prompt string, estOut int, forceFail bool, req *chatRequest, deny []string, h *streamHooks) (res execResult, finalTier string, prov *provider.Candidate, escalations int, err error) {
	outTokens := estOut
	// Respetar el max_tokens del cliente (harnesses como OpenCode piden 32k);
	// techo alto solo contra valores absurdos. El gasto se controla con maxCostUSD.
	if outTokens > 65536 {
		outTokens = 65536
	}
	finalTier = tier
	emitted := false
	testsFailed := req != nil && req.TestsFailed
	for attempt := 0; attempt <= 2; attempt++ {
		cands := provider.DefaultCandidates(finalTier)
		// Circuit-breaker: los modelos con breaker abierto se saltan (fail-fast
		// 502 inmediato en vez de esperar el timeout de un upstream caido).
		allowed := make([]provider.Candidate, 0, len(cands))
		for _, c := range cands {
			if s.breaker.Allow(c.Model) {
				allowed = append(allowed, c)
			}
		}
		prov = provider.Pick(allowed)
		if prov == nil {
			return execResult{}, finalTier, nil, escalations, fmt.Errorf("no healthy provider for tier %s", finalTier)
		}
		if h != nil && h.onDelta != nil {
			wrapped := &streamHooks{
				onStart: h.onStart,
				onDelta: func(chunk string) {
					if !emitted {
						emitted = true
						if h.onStart != nil {
							h.onStart(finalTier, prov.Model, escalations)
						}
					}
					h.onDelta(chunk)
				},
			}
			if h.onRaw != nil {
				wrapped.onRaw = func(data string) {
					if !emitted {
						emitted = true
						if h.onStart != nil {
							h.onStart(finalTier, prov.Model, escalations)
						}
					}
					h.onRaw(data)
				}
			}
			res, err = s.completeStream(finalTier, prov.Model, prompt, outTokens, attempt == 0 && forceFail, wrapped, req)
		} else {
			res, err = s.complete(finalTier, prov.Model, prompt, outTokens, attempt == 0 && forceFail, req)
		}
		text := res.Text
		if err != nil && emitted && text != "" {
			// Parcial ya emitido al cliente: se acepta, no se reintenta.
			s.breaker.RecordFailure(prov.Model)
			break
		}
		if err != nil {
			// Circuit-breaker: registrar el fallo del modelo (N fallos abren
			// el breaker y el Pick lo salta — fail-fast sobre upstream caido).
			s.breaker.RecordFailure(prov.Model)
			// Escalacion: si falla el upstream, probar siguiente rung.
			// El cascade nunca entra a un tier vetado: ahi termina (best effort).
			if next, ok := escalateAllowed(finalTier, deny); ok {
				finalTier = next
				escalations++
				continue
			}
			return execResult{}, finalTier, prov, escalations, err
		}
		s.breaker.RecordSuccess(prov.Model)
		if g := gate.Check(text, testsFailed); !g.Pass && !emitted {
			if next, ok := escalateAllowed(finalTier, deny); ok && attempt < 2 {
				finalTier = next
				escalations++
				continue
			}
		}
		break
	}
	return res, finalTier, prov, escalations, nil
}

// escalateAllowed sube un rung salvo que este vetado (deny) o sea el tope.
func escalateAllowed(tier string, deny []string) (string, bool) {
	next, ok := policy.Escalate(tier)
	if !ok {
		return tier, false
	}
	for _, d := range deny {
		if d == next {
			return tier, false
		}
	}
	return next, true
}

// RunAgent ejecuta un agente nombrado con delegacion @menciones.
// - `task` puede contener @otro: sub-llamada con ese agente (allowlist delegates).
// - `opts.Context` es handoff fork: el agente hereda conversacion sin re-explicar.
// - Profundidad limitada por MaxDepth del agente y MaxDepthCap global.
func (s *Server) RunAgent(reg map[string]agents.Agent, name, task string, o AgentCallOpts) (AgentResult, error) {
	var res AgentResult
	a, ok := reg[strings.ToLower(name)]
	if !ok {
		return res, fmt.Errorf("agente desconocido %q (disponibles: %s)", name, strings.Join(agents.Names(reg), ", "))
	}
	if o.Depth > agents.MaxDepthCap {
		return res, fmt.Errorf("profundidad maxima %d superada en @%s", agents.MaxDepthCap, a.Name)
	}
	// Deny global del servidor como default (el veto por llamada manda si viene).
	deny := o.Deny
	if len(deny) == 0 {
		deny = s.cfg.Deny
	}
	mode := o.Mode
	if mode == "" {
		mode = s.cfg.Mode
	}
	if mode == "" {
		mode = policy.ModeCost
	}

	clean := agents.StripMentions(task)
	if strings.TrimSpace(clean) == "" {
		clean = task // solo menciones: el contexto manda
	}

	// 1. Delegacion: cada @mencion corre como sub-agente con la misma tarea.
	var ctxParts []string
	if o.Context != "" {
		ctxParts = append(ctxParts, "[handoff de "+orParent(o.Parent)+"]\n"+o.Context)
	}
	for _, m := range agents.Mentions(task) {
		sub, ok := reg[m]
		if !ok {
			return res, fmt.Errorf("@%s no existe (desde @%s; disponibles: %s)", m, a.Name, strings.Join(agents.Names(reg), ", "))
		}
		if !a.CanDelegate(m) {
			return res, fmt.Errorf("@%s no puede delegar a @%s (delegates: [%s])", a.Name, m, strings.Join(a.Delegates, ", "))
		}
		if o.Depth >= a.MaxDepth {
			return res, fmt.Errorf("@%s llego a max_depth=%d, no puede llamar a @%s", a.Name, a.MaxDepth, m)
		}
		subRes, err := s.RunAgent(reg, sub.Name, clean, AgentCallOpts{
			Parent: a.Name, Depth: o.Depth + 1,
			MaxTokens: o.MaxTokens, TestsFailed: o.TestsFailed,
			MinTier: o.MinTier, MaxCostUSD: o.MaxCostUSD, Mode: mode,
			Deny: deny, Sampling: o.Sampling, // los sub-agentes heredan el muestreo
		})
		if err != nil {
			return res, err
		}
		res.Subs = append(res.Subs, SubCall{Agent: sub.Name, Tier: subRes.Tier, Escalations: subRes.Escalations, CostUSD: subRes.CostUSD})
		ctxParts = append(ctxParts, "[resultado de @"+sub.Name+" ("+subRes.Tier+")]\n"+subRes.Text)
	}

	// 2. Clasificacion sobre la tarea limpia.
	hasImage := strings.Contains(strings.ToLower(clean), "[image]") ||
		strings.Contains(strings.ToLower(clean), "screenshot")
	complexity := classifier.Score(clean, false, hasImage, len(ctxParts))
	domain := classifier.DetectDomain(clean)

	// 3. Tier: pin del usuario > fijo del agente > policy(auto) > learn.
	// El pin gana a todo salvo deny (fail closed). Lo pineado no entrena.
	minTier := o.MinTier
	dec := a.ResolveTier(complexity, domain, mode, o.MaxCostUSD, 800, 512)
	tier := dec.Tier
	decider := ""
	if o.Pin != "" {
		pin, ok := policy.NormalizeTier(o.Pin)
		if !ok {
			return res, fmt.Errorf("pin desconocido: %q", o.Pin)
		}
		for _, d := range deny {
			if d == pin {
				return res, fmt.Errorf("pin %s esta en deny %v", pin, deny)
			}
		}
		tier = pin
		dec.Tier = pin
		decider = "pin"
	} else {
		if minTier != "" {
			dec2 := policy.Decide(complexity, domain, mode, minTier, o.MaxCostUSD, 800, 512)
			tier = dec2.Tier
			dec.BudgetExceeded = dec2.BudgetExceeded
		}
		if len(deny) > 0 {
			dec2, err := policy.DecideWith(complexity, domain, mode, minTier, deny, o.MaxCostUSD, 800, 512)
			if err != nil {
				return res, err
			}
			// DecideWith respeta minTier y deny; solo aplica si el agente es auto
			// (el pin del agente fijo ya se valido abajo).
			if a.Tier == "auto" || a.Tier == "" {
				tier = dec2.Tier
				dec.BudgetExceeded = dec2.BudgetExceeded
			}
		}
		dec.Tier = tier
		// El pin del agente gana sobre learn; auto sí aprende.
		pinned := a.Tier != "auto" && a.Tier != ""
		if pinned {
			for _, d := range deny {
				if d == tier {
					return res, fmt.Errorf("@%s corre en %s pero esta en deny %v", a.Name, tier, deny)
				}
			}
		}
		tier, decider = s.decideTier(dec, domain, !pinned)
	}

	// 4. Prompt efectivo: system del agente + contexto + tarea.
	var sb strings.Builder
	if a.System != "" {
		sb.WriteString("[system @" + a.Name + "]\n" + a.System + "\n\n")
	}
	for _, c := range ctxParts {
		sb.WriteString(c + "\n\n")
	}
	sb.WriteString("[tarea]\n" + clean)
	fullPrompt := sb.String()

	estIn := estimateTokens(fullPrompt)
	estOut := o.MaxTokens
	if estOut <= 0 {
		estOut = 512
	}

	start := time.Now()
	execRes, finalTier, prov, esc, err := s.execute(tier, fullPrompt, estOut, o.ForceFail, o.TestsFailed, deny, o.Sampling)
	if err != nil {
		return res, err
	}
	latency := time.Since(start)

	models := catalog.Default()
	final := catalog.ByID(models, finalTier)
	// Uso REAL cuando el upstream lo mando (paridad con handleChat #39):
	// el costo, el ahorro y el registro del agente se calculan con los
	// numeros que aqui queden; estimaciones solo como fallback (mock,
	// upstream sin usage).
	inT := estIn
	outT := estimateTokens(execRes.Text)
	if execRes.PromptTokens > 0 || execRes.CompletionTokens > 0 {
		inT, outT = execRes.PromptTokens, execRes.CompletionTokens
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
	qpass := gate.Check(execRes.Text, o.TestsFailed).Pass

	s.appendRecord(store.Record{
		Tier: finalTier, Provider: prov.Provider, Model: prov.Model,
		Domain: domain, Mode: string(mode),
		InTokens: inT, OutTokens: outT, CostUSD: cost,
		LatencyMs:   float64(latency.Milliseconds()),
		Escalations: esc, QualityPass: qpass,
		Agent: a.Name, Parent: o.Parent, Decider: decider,
	})
	s.metrics.requests.Add(1)
	if esc > 0 {
		s.metrics.escalations.Add(uint64(esc))
	}
	if qpass {
		s.metrics.qualityPass.Add(1)
	} else {
		s.metrics.qualityFail.Add(1)
	}
	// Lo pineado por el usuario no entrena al bandit (no fue decision del router).
	if decider != "pin" {
		s.observeLearn(dec.Tier, finalTier, domain, esc, qpass)
	}

	res.Agent = a.Name
	res.Tier = finalTier
	res.Provider = prov.Provider
	res.Model = prov.Model
	res.Domain = domain
	res.Mode = string(mode)
	res.Complexity = complexity
	res.Escalations = esc
	res.CostUSD = cost
	res.SavingsPct = savings
	res.BudgetExceeded = dec.BudgetExceeded
	res.QualityPass = qpass
	res.LatencyMs = float64(latency.Milliseconds())
	res.Decider = decider
	res.Text = execRes.Text
	res.PromptTokens = inT
	res.CompletionTokens = outT
	return res, nil
}

func orParent(p string) string {
	if p == "" {
		return "usuario"
	}
	return "@" + p
}

// serveAgent atiende la via de agentes nombrados sobre HTTP.
func (s *Server) serveAgent(w http.ResponseWriter, r *http.Request, agentName string, req chatRequest, prompt string, forceFail bool) {
	dir := s.cfg.AgentsDir
	if dir == "" {
		dir = agents.DefaultDir
	}
	reg, err := agents.Load(dir)
	if err != nil {
		http.Error(w, "registry: "+err.Error(), http.StatusInternalServerError)
		return
	}
	maxT := effectiveOutTokens(req)
	if maxT <= 0 {
		maxT = 512
	}
	deny, denyErr := policy.ParseDeny(firstNonEmpty(r.Header.Get("X-Autotier-Deny"), req.Deny, strings.Join(s.cfg.Deny, ",")))
	if denyErr != nil {
		http.Error(w, denyErr.Error(), http.StatusBadRequest)
		return
	}
	res, err := s.RunAgent(reg, agentName, prompt, AgentCallOpts{
		MaxTokens: maxT, TestsFailed: req.TestsFailed, ForceFail: forceFail,
		MinTier: s.cfg.MinTier, MaxCostUSD: s.cfg.MaxCostUSD, Mode: s.cfg.Mode,
		Deny: deny, Pin: firstNonEmpty(r.Header.Get("X-Autotier-Pin"), req.Pin),
		Sampling: &req, // el muestreo/control crudo del cliente fluye al agente
	})
	if err != nil {
		code := http.StatusBadRequest
		if strings.Contains(err.Error(), "no healthy") || strings.Contains(err.Error(), "upstream") {
			code = http.StatusBadGateway
		}
		// publicError reduce los errores de upstream a su forma segura
		// (CWE-209): sin URL interna ni cuerpo del proveedor. El resto
		// (registry, deny, policy) son mensajes propios y pasan tal cual.
		http.Error(w, publicError(err), code)
		return
	}
	out := chatResponse{ID: "chatcmpl-autotier-agent", Object: "chat.completion"}
	out.Created = time.Now().Unix()
	out.Model = res.Model
	out.Choices = []chatChoice{{Index: 0, Message: chatMessage{Role: "assistant", Content: res.Text}, FinishReason: "stop"}}
	// Uso real cuando el upstream lo mando (paridad con handleChat #39);
	// estimaciones solo como fallback (mock, upstream sin usage).
	if res.PromptTokens > 0 || res.CompletionTokens > 0 {
		out.Usage.PromptTokens = res.PromptTokens
		out.Usage.CompletionTokens = res.CompletionTokens
	} else {
		out.Usage.PromptTokens = estimateTokens(prompt + res.Text)
		out.Usage.CompletionTokens = estimateTokens(res.Text)
	}
	out.Usage.TotalTokens = out.Usage.PromptTokens + out.Usage.CompletionTokens
	out.Router.Tier = res.Tier
	out.Router.Provider = res.Provider
	out.Router.Model = res.Model
	out.Router.Domain = res.Domain
	out.Router.Mode = res.Mode
	out.Router.Complexity = res.Complexity
	out.Router.Escalations = res.Escalations
	out.Router.CostUSD = res.CostUSD
	out.Router.SavingsPct = res.SavingsPct
	out.Router.BudgetExceeded = res.BudgetExceeded
	out.Router.Agent = res.Agent
	out.Router.Decider = res.Decider

	s.mu.Lock()
	// El fingerprint del muestreo entra en la clave: dos runs del mismo
	// agente con distinta temperatura no comparten respuesta (mismo
	// criterio que chatCacheKey en el path de chat).
	s.cache[cacheKey(req.Model, res.Agent, prompt+"\x00"+samplingFingerprint(&req))] = cacheEntry{resp: out, at: time.Now()}
	if len(s.cache) > s.cacheMaxEntries() {
		s.evictOldestCacheEntries()
	}
	s.mu.Unlock()
	if req.Stream {
		// La via de agentes mantiene sus estimaciones propias (frontera
		// documentada; el usage real del upstream fluye por handleChat).
		writeSSE(w, res.Text, out.ID, out.Usage.PromptTokens, out.Usage.CompletionTokens)
		return
	}
	writeJSON(w, out)
}
