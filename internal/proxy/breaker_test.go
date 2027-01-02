package proxy

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

// El circuit-breaker e2e: un upstream que falla SIEMPRE (500 en cada
// request) agota el cascade (3 tiers x 2 candidatos = 6 llamadas por
// request) y los breakers se abren. A partir del segundo request, los
// breakers abiertos hacen que el cascade falle FAST sin tocar el upstream
// (los hits del upstream dejan de subir).

func TestBreakerFailFastOnDeadUpstream(t *testing.T) {
	var hits atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":{"message":"upstream down"}}`))
	}))
	defer upstream.Close()

	s := New(Config{Mock: false, UpstreamURL: upstream.URL, LogPath: "test.log.jsonl", AgentsDir: "test-agents-none", RateLimitPerMin: -1})

	// Requests 1-6: cada tier tiene 2 candidatos (free + paid) y cada
	// modelo abre su breaker con 3 fallos PROPIOS. Requests 1-3 agotan los
	// free (3 tiers x 1 fallo por request); requests 4-6, ya con el free
	// bloqueado, agotan los paid de cada tier. Al 6, los 6 modelos tienen
	// breaker abierto.
	lastCode := 0
	for i := 0; i < 6; i++ {
		r := postChat(t, s, `{"model":"auto","messages":[{"role":"user","content":"reintento"}]}`)
		lastCode = r.Code
		if r.Code == 0 {
			t.Fatalf("request %d sin codigo", i+1)
		}
	}
	hitsBefore := hits.Load()
	if hitsBefore == 0 {
		t.Fatal("los requests debieron tocar el upstream")
	}

	// Request 7: los breakers de los 6 modelos abiertos -> fail-fast sin
	// tocar el upstream (502 inmediato, no 120s de timeout).
	r7 := postChat(t, s, `{"model":"auto","messages":[{"role":"user","content":"septima"}]}`)
	if r7.Code == 0 {
		t.Fatal("request 7 sin codigo")
	}
	if hits.Load() != hitsBefore {
		t.Fatalf("el request 7 toco el upstream %d veces pese a los breakers abiertos (antes: %d)", hits.Load()-hitsBefore, hitsBefore)
	}

	// El fail-fast sigue devolviendo un error honesto (502, no un 200 vacio).
	if lastCode != http.StatusBadGateway && lastCode != http.StatusInternalServerError {
		t.Fatalf("el fail-fast debe devolver 502/500 honesto, got %d", lastCode)
	}
}
