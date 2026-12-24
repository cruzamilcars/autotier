package proxy

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// Timeout por tier: un haiku colgado no ata el handler 120 s; con timeout
// corto el complete falla rapido y el cascade puede escalar a otro rung.
func TestPerTierTimeoutExpiresFast(t *testing.T) {
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(400 * time.Millisecond)
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"tarde"}}]}`))
	}))
	defer slow.Close()

	s := New(Config{
		UpstreamURL: slow.URL,
		UpstreamTimeouts: map[string]time.Duration{
			"haiku-tier":    50 * time.Millisecond,
			"balanced-tier": 5 * time.Second,
		},
	})

	start := time.Now()
	if _, err := s.complete("haiku-tier", "m", "p", 10, false, nil); err == nil {
		t.Fatalf("haiku con timeout 50ms debio fallar contra upstream de 400ms")
	}
	if elapsed := time.Since(start); elapsed > 300*time.Millisecond {
		t.Fatalf("timeout no respetado: tardo %v", elapsed)
	}
}

// El mismo upstream con timeout generoso completa (paridad: el tier que
// necesita margen lo tiene).
func TestPerTierTimeoutGenerousCompletes(t *testing.T) {
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(400 * time.Millisecond)
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"tarde"}}]}`))
	}))
	defer slow.Close()

	s := New(Config{
		UpstreamURL: slow.URL,
		UpstreamTimeouts: map[string]time.Duration{
			"haiku-tier":    5 * time.Second,
			"balanced-tier": 5 * time.Second,
		},
	})
	if _, err := s.complete("balanced-tier", "m", "p", 10, false, nil); err != nil {
		t.Fatalf("balanced con 5s debio completar: %v", err)
	}
}

// Sin entrada en el mapa: default 120 s (comportamiento previo).
func TestPerTierTimeoutDefaultWhenMissing(t *testing.T) {
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"}}]}`))
	}))
	defer slow.Close()

	s := New(Config{UpstreamURL: slow.URL})
	if _, err := s.complete("frontier-tier", "m", "p", 10, false, nil); err != nil {
		t.Fatalf("tier sin entrada debio usar default 120s: %v", err)
	}
}
