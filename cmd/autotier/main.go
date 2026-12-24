package main

import (
	"flag"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/cruzamilcars/autotier/internal/adapters"
	"github.com/cruzamilcars/autotier/internal/evals"
	"github.com/cruzamilcars/autotier/internal/policy"
	"github.com/cruzamilcars/autotier/internal/proxy"
	"github.com/cruzamilcars/autotier/internal/store"
)

const version = "0.2.0"

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(1)
	}
	var code int
	switch os.Args[1] {
	case "init":
		code = cmdInit(os.Args[2:])
	case "proxy":
		code = cmdProxy(os.Args[2:])
	case "status":
		code = cmdStatus(os.Args[2:])
	case "eval":
		code = cmdEval(os.Args[2:])
	case "agent":
		code = cmdAgent(os.Args[2:])
	case "learn":
		code = cmdLearn(os.Args[2:])
	case "bench":
		code = cmdBench(os.Args[2:])
	case "route":
		code = cmdRoute(os.Args[2:])
	case "doctor":
		code = cmdDoctor(os.Args[2:])
	case "mcp":
		code = cmdMCP(os.Args[2:])
	case "version", "--version", "-v":
		fmt.Println("autotier", version)
	default:
		fmt.Println("comando desconocido:", os.Args[1])
		usage()
		code = 1
	}
	os.Exit(code)
}

func usage() {
	fmt.Println("uso: autotier <init|proxy|status|eval|agent|learn|bench|mcp|route|doctor> [flags]")
	fmt.Println("  init   --system ... --out DIR [--force] [--with-agents] [--agents-dir agents]")
	fmt.Println("  proxy  --port 4000 [--upstream URL] [--api-key KEY|$AUTOTIER_API_KEY] [--mock] [--log autotier.log.jsonl] [--mode cost|balance|intelligence] [--agents-dir agents] [--learn learn.json]")
	fmt.Println("  status --log autotier.log.jsonl")
	fmt.Println("  eval   --suite evals/suite.yaml --mode cost|balance|intelligence")
	fmt.Println("  agent  list|show <nombre>|call <nombre> \"tarea @otro\" [--context f] [--to otro] [--learn learn.json]")
	fmt.Println("  learn  status|reset [--learn learn.json]")
	fmt.Println("  bench  report|import [--bench-dir internal/bench/data] [--write]")
	fmt.Println("  route  [--mode cost] [--deny ...] [--min-tier ...] [--pin ...] [--max-cost N] [--learn f] \"prompt\"  (dry-run, $0)")
	fmt.Println("  doctor [--proxy URL] [--agents-dir agents]  (¿esta activo y decide de verdad?)")
	fmt.Println("  (nota: los --flags van ANTES de los posicionales, limite del parser stdlib)")
}

func cmdInit(args []string) int {
	fs := flag.NewFlagSet("init", flag.ContinueOnError)
	system := fs.String("system", "", "sistema destino")
	out := fs.String("out", "out", "directorio destino")
	force := fs.Bool("force", false, "sobrescribir archivos existentes")
	withAgents := fs.Bool("with-agents", false, "exportar registry agents/ a subagentes nativos")
	agentsDir := fs.String("agents-dir", "agents", "registry de agentes")
	if err := fs.Parse(args); err != nil {
		return 1
	}
	if *system == "" {
		fmt.Println("falta --system (usa:", strings.Join(adapters.Systems(), "|")+")")
		return 1
	}
	var written []string
	var err error
	if *withAgents {
		written, err = adapters.GenerateAgents(*system, *agentsDir, *out, *force)
	} else {
		written, err = adapters.Generate(*system, *out, *force)
	}
	if err != nil {
		fmt.Println("error:", err)
		return 1
	}
	fmt.Printf("adapter %s -> %s (%d archivos):\n", *system, *out, len(written))
	for _, w := range written {
		fmt.Println("  +", w)
	}
	return 0
}

func cmdProxy(args []string) int {
	fs := flag.NewFlagSet("proxy", flag.ContinueOnError)
	port := fs.Int("port", 4000, "puerto")
	upstream := fs.String("upstream", "", "URL base upstream (vacio = mock)")
	mock := fs.Bool("mock", true, "respuestas mock deterministas sin API keys")
	logPath := fs.String("log", "autotier.log.jsonl", "log JSONL")
	mode := fs.String("mode", "cost", "cost|balance|intelligence")
	minTier := fs.String("min-tier", "", "piso de calidad (tier id)")
	maxCost := fs.Float64("max-cost", 0, "techo USD por request")
	denyS := fs.String("deny", "", "veto global de tiers (fail closed)")
	agentsDir := fs.String("agents-dir", "agents", "registry de agentes nombrados")
	learnPath := fs.String("learn", "", "estado bandit JSON (aprende de outcomes)")
	apiKey := fs.String("api-key", "", "Bearer upstream (o env AUTOTIER_API_KEY|OPENAI_API_KEY)")
	proxyKey := fs.String("proxy-key", "", "auth del gateway (o env AUTOTIER_PROXY_KEY); vacio = abierto")
	rateLimit := fs.Int("rate-limit", 0, "requests por minuto (token bucket global; 0 = 240; negativo = off)")
	maxInFlight := fs.Int("max-in-flight", 0, "techo de requests en vuelo (0 = 128; negativo = off)")
	cacheMax := fs.Int("cache-max", 0, "techo del cache de routing (0 = 4096 entradas; negativo = sin techo)")
	logMaxMB := fs.Int64("log-max-mb", 0, "techo del log JSONL en MB con rotacion a .1 (0 = 50 MB; negativo = sin rotacion)")
	quiet := fs.Bool("quiet", false, "sin escritura de log por request (o env AUTOTIER_QUIET=1)")
	timeoutHaiku := fs.Int("timeout-haiku", 30, "timeout de upstream para haiku-tier (segundos)")
	timeoutBalanced := fs.Int("timeout-balanced", 60, "timeout de upstream para balanced-tier (segundos)")
	timeoutFrontier := fs.Int("timeout-frontier", 180, "timeout de upstream para frontier-tier (segundos)")
	configPath := fs.String("config", "", "archivo de config (default: autotier.yaml si existe en el cwd)")
	if err := fs.Parse(args); err != nil {
		return 1
	}
	// Config file: precedencia flag > env > file > default. Claves del
	// archivo solo aplican a flags NO seteados en la CLI; los secretos
	// (api-key/proxy-key) ceden ademas ante el env.
	cfgPath := *configPath
	if cfgPath == "" {
		if _, err := os.Stat("autotier.yaml"); err == nil {
			cfgPath = "autotier.yaml"
		}
	}
	if cfgPath != "" {
		cfgMap, err := loadConfigFile(cfgPath)
		if err != nil {
			fmt.Println("error:", err)
			return 1
		}
		setFlags := map[string]bool{}
		fs.Visit(func(f *flag.Flag) { setFlags[f.Name] = true })
		var cfgErr error
		putStr := func(name, key string, dst *string) {
			if cfgErr != nil || setFlags[name] {
				return
			}
			if v, ok := cfgMap[key]; ok {
				*dst = v
			}
		}
		putInt := func(name, key string, dst *int) {
			if cfgErr != nil || setFlags[name] {
				return
			}
			if v, ok := cfgMap[key]; ok {
				n, err := strconv.Atoi(v)
				if err != nil {
					cfgErr = fmt.Errorf("config %s: %s no es entero", key, v)
					return
				}
				*dst = n
			}
		}
		putInt64 := func(name, key string, dst *int64) {
			if cfgErr != nil || setFlags[name] {
				return
			}
			if v, ok := cfgMap[key]; ok {
				n, err := strconv.ParseInt(v, 10, 64)
				if err != nil {
					cfgErr = fmt.Errorf("config %s: %s no es entero", key, v)
					return
				}
				*dst = n
			}
		}
		putFloat := func(name, key string, dst *float64) {
			if cfgErr != nil || setFlags[name] {
				return
			}
			if v, ok := cfgMap[key]; ok {
				n, err := strconv.ParseFloat(v, 64)
				if err != nil {
					cfgErr = fmt.Errorf("config %s: %s no es numero", key, v)
					return
				}
				*dst = n
			}
		}
		putBool := func(name, key string, dst *bool) {
			if cfgErr != nil || setFlags[name] {
				return
			}
			if v, ok := cfgMap[key]; ok {
				switch strings.ToLower(strings.TrimSpace(v)) {
				case "1", "true", "yes", "on":
					*dst = true
				case "0", "false", "no", "off":
					*dst = false
				default:
					cfgErr = fmt.Errorf("config %s: %s no es booleano", key, v)
				}
			}
		}
		putInt("port", "port", port)
		putStr("upstream", "upstream", upstream)
		putBool("mock", "mock", mock)
		putStr("log", "log", logPath)
		putStr("mode", "mode", mode)
		putStr("min-tier", "min-tier", minTier)
		putFloat("max-cost", "max-cost", maxCost)
		putStr("deny", "deny", denyS)
		putStr("agents-dir", "agents-dir", agentsDir)
		putStr("learn", "learn", learnPath)
		if os.Getenv("AUTOTIER_API_KEY") == "" && os.Getenv("OPENAI_API_KEY") == "" {
			putStr("api-key", "api-key", apiKey)
		}
		if os.Getenv("AUTOTIER_PROXY_KEY") == "" {
			putStr("proxy-key", "proxy-key", proxyKey)
		}
		putInt("rate-limit", "rate-limit", rateLimit)
		putInt("max-in-flight", "max-in-flight", maxInFlight)
		putInt("cache-max", "cache-max", cacheMax)
		putInt64("log-max-mb", "log-max-mb", logMaxMB)
		putBool("quiet", "quiet", quiet)
		putInt("timeout-haiku", "timeout-haiku", timeoutHaiku)
		putInt("timeout-balanced", "timeout-balanced", timeoutBalanced)
		putInt("timeout-frontier", "timeout-frontier", timeoutFrontier)
		if cfgErr != nil {
			fmt.Println("error:", cfgErr)
			return 1
		}
		fmt.Printf("  config: %s\n", cfgPath)
	}
	deny, err := policy.ParseDeny(*denyS)
	if err != nil {
		fmt.Println("error:", err)
		return 1
	}
	// Piso fail-closed: typo en --min-tier no arranca (antes se ignoraba en
	// silencio y los alias como "haiku" no aplicaban). route ya valida igual.
	minTierNorm := ""
	if strings.TrimSpace(*minTier) != "" {
		norm, ok := policy.NormalizeTier(*minTier)
		if !ok {
			fmt.Println("error: min-tier desconocido:", *minTier, "(usa haiku|balanced|frontier o sus IDs)")
			return 1
		}
		minTierNorm = norm
	}
	rateLimitPerMin := *rateLimit
	if e := os.Getenv("AUTOTIER_RATE_LIMIT"); e != "" && *rateLimit == 0 {
		if v, err := strconv.Atoi(e); err == nil {
			rateLimitPerMin = v
		}
	}
	if rateLimitPerMin < 0 {
		fmt.Println("error: rate-limit negativo (usa 0 para el default 240, o un valor positivo)")
		return 1
	}
	// Techo de concurrencia: flag/config > env AUTOTIER_MAX_IN_FLIGHT >
	// default 128 (en proxy.New). Negativo = off (documentado en la ayuda).
	maxInFlightVal := *maxInFlight
	if e := os.Getenv("AUTOTIER_MAX_IN_FLIGHT"); e != "" && *maxInFlight == 0 {
		if v, err := strconv.Atoi(e); err == nil {
			maxInFlightVal = v
		}
	}
	srv := proxy.New(proxy.Config{
		UpstreamURL: *upstream, Mock: *mock || *upstream == "",
		UpstreamAPIKey:  apiKeyOrEnv(*apiKey),
		ProxyKey:        proxyKeyOrEnv(*proxyKey),
		RateLimitPerMin: rateLimitPerMin,
		MaxInFlight:     maxInFlightVal,
		CacheMaxEntries: *cacheMax,
		UpstreamTimeouts: map[string]time.Duration{
			"haiku-tier":    time.Duration(*timeoutHaiku) * time.Second,
			"balanced-tier": time.Duration(*timeoutBalanced) * time.Second,
			"frontier-tier": time.Duration(*timeoutFrontier) * time.Second,
		},
		LogMaxBytes: logMaxMBOrEnv(*logMaxMB) * 1024 * 1024,
		Quiet:       *quiet || envTruthy("AUTOTIER_QUIET"),
		LogPath:     *logPath, Mode: policy.Mode(*mode),
		MinTier: minTierNorm, MaxCostUSD: *maxCost, AgentsDir: *agentsDir,
		LearnPath: *learnPath, Deny: deny,
	})
	addr := fmt.Sprintf("127.0.0.1:%d", *port)
	// ReadHeaderTimeout ya estaba (10 s, Slowloris de headers). ReadTimeout
	// acota la lectura completa del request incluido el body: un cliente
	// que truquea 1 byte/min sostenia la conexion y el goroutine para
	// siempre (CWE-400; los bodies son JSON de hasta 4 MiB, 60 s es
	// holgado). MaxHeaderBytes baja el default de 1 MiB a 64 KiB.
	// WriteTimeout queda en 0 a proposito: mataria las streams SSE.
	httpSrv := &http.Server{
		Addr: addr, Handler: srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       60 * time.Second,
		MaxHeaderBytes:    64 << 10,
	}
	fmt.Printf("autotier %s proxy en http://%s (mode=%s mock=%v log=%s)\n", version, addr, *mode, *mock || *upstream == "", *logPath)
	fmt.Println("  POST /v1/chat/completions  (OpenAI: Codex, Cursor, Cline, Windsurf, Aider, Kimi)")
	fmt.Println("  POST /v1/messages          (Anthropic: Claude Code, Cline, Windsurf)")
	fmt.Println("  GET  /healthz")
	if proxyKeyOrEnv(*proxyKey) != "" {
		fmt.Println("  auth: ON (Bearer AUTOTIER_PROXY_KEY) - /v1/* exige Authorization")
	} else {
		fmt.Println("  auth: OFF - expón solo en 127.0.0.1 o usa --proxy-key/AUTOTIER_PROXY_KEY")
	}
	if rateLimitPerMin < 0 {
		fmt.Println("  rate-limit: OFF")
	} else {
		shown := rateLimitPerMin
		if shown == 0 {
			shown = 240
		}
		fmt.Printf("  rate-limit: %d req/min (token bucket global; /healthz fuera)\n", shown)
	}
	go func() {
		if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			fmt.Println("error:", err)
			os.Exit(1)
		}
	}()
	// Apagado elegante: drena requests en vuelo (SSE incluido) hasta 30 s.
	proxy.WaitForShutdown(httpSrv, 30*time.Second, nil)
	fmt.Println("  apagado elegante: requests en vuelo drenadas")
	return 0
}

func cmdStatus(args []string) int {
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	logPath := fs.String("log", "autotier.log.jsonl", "log JSONL")
	if err := fs.Parse(args); err != nil {
		return 1
	}
	recs, err := store.ReadAll(*logPath)
	if err != nil {
		fmt.Println("error:", err)
		return 1
	}
	s := store.Summarize(recs)
	fmt.Printf("requests:      %d\n", s.Requests)
	if s.CacheHits > 0 {
		fmt.Printf("cache hits:    %d\n", s.CacheHits)
	}
	fmt.Printf("costo total:   $%.4f\n", s.TotalCostUSD)
	fmt.Printf("costo frontera:$%.4f\n", s.FrontierCost)
	fmt.Printf("ahorro:        %.1f%%\n", s.SavingsPct)
	fmt.Printf("escalations:   %d\n", s.Escalations)
	fmt.Printf("quality pass:  %.1f%%\n", s.QualityPassPct)
	fmt.Printf("p95 latencia:  %.0fms\n", s.P95LatencyMs)
	fmt.Println("por tier:")
	for _, t := range []string{"haiku-tier", "balanced-tier", "frontier-tier"} {
		fmt.Printf("  %-14s %d\n", t, s.ByTier[t])
	}
	if len(s.ByAgent) > 0 {
		fmt.Println("por agente:")
		for _, a := range []string{"explore", "build", "judge", "orchestrator"} {
			if n := s.ByAgent[a]; n > 0 {
				fmt.Printf("  @%-13s %d\n", a, n)
			}
		}
		for a, n := range s.ByAgent {
			switch a {
			case "explore", "build", "judge", "orchestrator":
			default:
				fmt.Printf("  @%-13s %d\n", a, n)
			}
		}
	}
	if len(s.ByDecider) > 0 {
		fmt.Println("por decisor:")
		for _, d := range []string{"rules", "learn:learned-cheaper", "learn:learned-escalate"} {
			if n := s.ByDecider[d]; n > 0 {
				fmt.Printf("  %-22s %d\n", d, n)
			}
		}
		for d, n := range s.ByDecider {
			switch d {
			case "rules", "learn:learned-cheaper", "learn:learned-escalate":
			default:
				fmt.Printf("  %-22s %d\n", d, n)
			}
		}
	}
	return 0
}

// apiKeyOrEnv resuelve --api-key o env (AUTOTIER_API_KEY, luego OPENAI_API_KEY).
func apiKeyOrEnv(flag string) string {
	if flag != "" {
		return flag
	}
	if k := os.Getenv("AUTOTIER_API_KEY"); k != "" {
		return k
	}
	return os.Getenv("OPENAI_API_KEY")
}

func envTruthy(name string) bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv(name)))
	return v == "1" || v == "true" || v == "yes"
}

func proxyKeyOrEnv(flag string) string {
	if flag != "" {
		return flag
	}
	return os.Getenv("AUTOTIER_PROXY_KEY")
}

// logMaxMBOrEnv: 0 con env seteado toma el env; negativo pasa tal cual
// (sin rotacion, opt-in explicito).
func logMaxMBOrEnv(flag int64) int64 {
	if flag != 0 {
		return flag
	}
	if e := os.Getenv("AUTOTIER_LOG_MAX_MB"); e != "" {
		if v, err := strconv.ParseInt(e, 10, 64); err == nil {
			return v
		}
	}
	return 0
}

func cmdEval(args []string) int {
	fs := flag.NewFlagSet("eval", flag.ContinueOnError)
	suite := fs.String("suite", "evals/suite.yaml", "suite yaml")
	mode := fs.String("mode", "cost", "cost|balance|intelligence")
	if err := fs.Parse(args); err != nil {
		return 1
	}
	cases, err := evals.ParseSuite(*suite)
	if err != nil {
		fmt.Println("error:", err)
		return 1
	}
	results := evals.Run(cases, policy.Mode(*mode))
	pass := 0
	for _, r := range results {
		mark := "OK  "
		if !r.Pass {
			mark = "FAIL"
		} else {
			pass++
		}
		fmt.Printf("%s %-18s domain=%-12s expect=%-13s got=%-13s c=%.2f\n",
			mark, r.Name, r.Domain, r.Expect, r.Got, r.Complexity)
	}
	fmt.Printf("%d/%d pass (mode=%s)\n", pass, len(results), *mode)
	if pass != len(results) {
		return 1
	}
	return 0
}
