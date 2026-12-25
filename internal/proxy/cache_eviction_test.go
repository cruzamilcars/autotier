package proxy

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// El cache de routing sin techo era agotamiento de memoria (CWE-770):
// prompts unicos infinitos crecian el map para siempre. Con techo, al
// alcanzarlo se desalojan las entradas mas viejas y el tamano queda acotado.
func TestCacheEvictionBoundsMemory(t *testing.T) {
	s := New(Config{Mock: true, LogPath: "test.log.jsonl", AgentsDir: "test-agents-none", CacheMaxEntries: 8})
	for i := 0; i < 50; i++ {
		body := `{"model":"auto","messages":[{"role":"user","content":"prompt unico ` + string(rune('a'+i%26)) + ` ` + strings.Repeat("x", i%7) + ` numero ` + utoa(i) + `"}]}`
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		if rec.Code != 200 {
			t.Fatalf("request %d fallo: code=%d", i, rec.Code)
		}
	}
	s.mu.Lock()
	size := len(s.cache)
	s.mu.Unlock()
	if size > 8 {
		t.Fatalf("cache sin techo efectivo: %d entradas", size)
	}
}

// Cache hit sigue funcionando con el nuevo formato de entrada (cero
// regresion en la via que ahorra cuota).
func TestCacheHitStillWorksWithEntries(t *testing.T) {
	s := New(Config{Mock: true, LogPath: "test.log.jsonl", AgentsDir: "test-agents-none", CacheMaxEntries: 16})
	body := `{"model":"auto","messages":[{"role":"user","content":"cacheame esto"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("primera pasada fallo: code=%d", rec.Code)
	}
	req2 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	rec2 := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec2, req2)
	if rec2.Code != 200 {
		t.Fatalf("segunda pasada fallo: code=%d", rec2.Code)
	}
	var parsed chatRequest
	if err := json.Unmarshal([]byte(body), &parsed); err != nil {
		t.Fatalf("body invalido: %v", err)
	}
	s.mu.Lock()
	_, ok := s.cache[chatCacheKey(parsed, false, "", nil, false)]
	s.mu.Unlock()
	if !ok {
		t.Fatalf("la entrada de cache no quedo registrada")
	}
}

// Techo negativo = sin techo (opt-in explicito documentado).
func TestCacheUnlimitedWhenNegative(t *testing.T) {
	s := New(Config{Mock: true, LogPath: "test.log.jsonl", AgentsDir: "test-agents-none", CacheMaxEntries: -1})
	if s.cacheMaxEntries() != -1 {
		t.Fatalf("cap inesperado: %d", s.cacheMaxEntries())
	}
	for i := 0; i < 30; i++ {
		body := `{"model":"auto","messages":[{"role":"user","content":"unico ` + utoa(i) + `"}]}`
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		if rec.Code != 200 {
			t.Fatalf("request %d fallo: code=%d", i, rec.Code)
		}
	}
	s.mu.Lock()
	size := len(s.cache)
	s.mu.Unlock()
	if size < 30 {
		t.Fatalf("sin techo debio conservar todas: %d", size)
	}
}

func utoa(i int) string {
	if i == 0 {
		return "0"
	}
	digits := ""
	for i > 0 {
		digits = string(rune('0'+i%10)) + digits
		i /= 10
	}
	return digits
}
