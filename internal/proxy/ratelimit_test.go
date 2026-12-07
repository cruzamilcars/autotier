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

// La auth y el rate limit se componen: sin key ni siquiera consume bucket
// la respuesta 401 (el 401 sale antes del bucket? no: el bucket cubre TODO
// incluida la auth - orden rate-limit fuera, auth dentro). Verifica que
// con ambos activos un request sin key da 401 y no 429 mientras haya bucket.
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
