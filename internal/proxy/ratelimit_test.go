package proxy

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func chatReq() *http.Request {
	body := `{"model":"auto","messages":[{"role":"user","content":"hola"}]}`
	return httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
}

// Rate limit on: un burst agota el bucket -> 429 con forma SDK; tras
// avanzar el reloj (recarga) vuelve a pasar. healthz siempre abierto.
func TestRateLimitExhaustsAndRefills(t *testing.T) {
	current := time.Now()
	rl := newRateLimiter(3)
	rl.nowFn = func() time.Time { return current }
	// Alinear last con el reloj inyectado: si last quedara despues de
	// current, el primer elapsed seria negativo y el bucket empezaria por
	// debajo de 3 (flake determinista en CI).
	rl.last = current
	s := New(Config{Mock: true, LogPath: "test.log.jsonl", AgentsDir: "test-agents-none", RateLimitPerMin: 3})
	s.rl = rl

	var last *httptest.ResponseRecorder
	for i := 0; i < 3; i++ {
		last = httptest.NewRecorder()
		s.Handler().ServeHTTP(last, chatReq())
		if last.Code != 200 {
			t.Fatalf("request %d debio pasar, code=%d", i+1, last.Code)
		}
	}
	last = httptest.NewRecorder()
	s.Handler().ServeHTTP(last, chatReq())
	if last.Code != http.StatusTooManyRequests {
		t.Fatalf("burst debio dar 429, code=%d body=%s", last.Code, last.Body.String())
	}
	if last.Header().Get("Retry-After") == "" {
		t.Fatalf("429 sin Retry-After")
	}
	var resp struct {
		Error struct {
			Type string `json:"type"`
		} `json:"error"`
	}
	if err := json.Unmarshal(last.Body.Bytes(), &resp); err != nil || resp.Error.Type != "rate_limit_error" {
		t.Fatalf("429 sin forma SDK: %s", last.Body.String())
	}

	health := httptest.NewRecorder()
	s.Handler().ServeHTTP(health, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if health.Code != 200 {
		t.Fatalf("healthz debio quedar abierto, code=%d", health.Code)
	}

	current = current.Add(2 * time.Minute) // recarga 2 req a 3/min
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, chatReq())
	if rec.Code != 200 {
		t.Fatalf("tras recarga debio pasar, code=%d body=%s", rec.Code, rec.Body.String())
	}
}

// Rate limit off (negativo): el comportamiento previo se conserva intacto.
func TestRateLimitOffWhenNegative(t *testing.T) {
	s := New(Config{Mock: true, LogPath: "test.log.jsonl", AgentsDir: "test-agents-none", RateLimitPerMin: -1})
	for i := 0; i < 500; i++ {
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, chatReq())
		if rec.Code != 200 {
			t.Fatalf("off debio dejar pasar todo, request %d code=%d", i+1, rec.Code)
		}
	}
}

// La auth y el rate limit se componen con buckets separados: con la auth
// como envolvente exterior, un request sin key consume el bucket ANONIMO
// (rlAnon) y responde 401 mientras haya cupo; el bucket principal solo lo
// gastan los autenticados. Verifica que un request sin key da 401 (no
// 429) y que con key sigue pasando.
func TestRateLimitComposesWithAuth(t *testing.T) {
	s := New(Config{Mock: true, LogPath: "test.log.jsonl", AgentsDir: "test-agents-none", ProxyKey: "sekret", RateLimitPerMin: 3})
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, chatReq())
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("sin key debio dar 401, code=%d", rec.Code)
	}
	rec2 := httptest.NewRecorder()
	req2 := chatReq()
	req2.Header.Set("Authorization", "Bearer sekret")
	s.Handler().ServeHTTP(rec2, req2)
	if rec2.Code != 200 {
		t.Fatalf("con key debio pasar, code=%d", rec2.Code)
	}
}

// CWE-770: un flood SIN key no debe agotar la cuota de los clientes
// autenticados. Antes el bucket era global y la auth corria por dentro:
// 4 requests anonimos ya dejaban el bucket principal vacio y el siguiente
// request con key valida recibia 429. Ahora cada identidad gasta su
// propio bucket: el anonimo se agota (429 para el atacante) y el
// principal sigue intacto (200 para el cliente con key).
func TestAnonFloodDoesNotStarveAuthedQuota(t *testing.T) {
	s := New(Config{Mock: true, LogPath: "test.log.jsonl", AgentsDir: "test-agents-none", ProxyKey: "sekret", RateLimitPerMin: 3})

	// 3 fallas de auth pasan (401) y la 4ta agota el bucket anonimo (429).
	for i := 0; i < 3; i++ {
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, chatReq())
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("flood %d: esperaba 401, code=%d body=%s", i+1, rec.Code, rec.Body.String())
		}
	}
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, chatReq())
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("bucket anonimo debio agotarse con 429, code=%d body=%s", rec.Code, rec.Body.String())
	}

	// El cliente autenticado no fue afectado: su bucket principal tiene
	// sus 3 tokens completos.
	authed := func(want int, label string) {
		t.Helper()
		r := httptest.NewRecorder()
		req := chatReq()
		req.Header.Set("Authorization", "Bearer sekret")
		s.Handler().ServeHTTP(r, req)
		if r.Code != want {
			t.Fatalf("%s: esperaba %d, code=%d body=%s", label, want, r.Code, r.Body.String())
		}
	}
	authed(200, "con key tras flood anonimo (principal intacto)")
	authed(200, "segundo request con key")
	authed(200, "tercer request con key")
	authed(http.StatusTooManyRequests, "principal se agota recien en su 4to request")
}

// La auth es el envolvente exterior: un request sin key ya no toma slot
// de concurrencia (el comentario de #30 prometia "solo requests
// autorizados consumen slots" pero la auth corria por dentro). Con el
// unico slot ocupado, un request sin key sigue recibiendo 401 - no 503 -
// y el techo sigue mordiendo para el autenticado.
func TestUnauthenticatedDoesNotConsumeSlots(t *testing.T) {
	s := New(Config{Mock: true, LogPath: "test.log.jsonl", AgentsDir: "test-agents-none", ProxyKey: "sekret", MaxInFlight: 1})
	s.inflight <- struct{}{} // ocupa el unico slot

	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, chatReq())
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("sin key con slot ocupado esperaba 401 (auth antes que slots), code=%d", rec.Code)
	}

	req := chatReq()
	req.Header.Set("Authorization", "Bearer sekret")
	rec2 := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec2, req)
	if rec2.Code != http.StatusServiceUnavailable {
		t.Fatalf("con key y slot ocupado esperaba 503, code=%d", rec2.Code)
	}

	<-s.inflight // libera el slot
	rec3 := httptest.NewRecorder()
	req3 := chatReq()
	req3.Header.Set("Authorization", "Bearer sekret")
	s.Handler().ServeHTTP(rec3, req3)
	if rec3.Code != 200 {
		t.Fatalf("slot liberado debio pasar, code=%d", rec3.Code)
	}
}
