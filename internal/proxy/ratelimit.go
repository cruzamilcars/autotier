package proxy

// Rate limiting del gateway (token bucket global).
//
// La auth Bearer (#11) hace constante-time la comparacion, pero no frena el
// brute-force de la key ni el flood anonimo: ambos terminan agotando cuota
// upstream de pago o CPU del router. Un bucket global simple (stdlib puro)
// da ambas protecciones con una perilla: requests por minuto.
//
// 0 = desactivado (comportamiento previo, dev local). /healthz queda fuera:
// los probes de liveness no deben morir por rate limit.
//
// El reloj es inyectable para que el test avance el tiempo sin dormir.

import (
	"encoding/json"
	"net/http"
	"sync"
	"time"
)

const defaultRateLimitPerMin = 240

type rateLimiter struct {
	mu           sync.Mutex
	tokens       float64
	max          float64
	refillPerSec float64
	last         time.Time
	nowFn        func() time.Time
}

func newRateLimiter(perMinute int) *rateLimiter {
	return &rateLimiter{
		tokens:       float64(perMinute),
		max:          float64(perMinute),
		refillPerSec: float64(perMinute) / 60.0,
		last:         time.Now(),
		nowFn:        time.Now,
	}
}

func (r *rateLimiter) allow() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.nowFn()
	elapsed := now.Sub(r.last).Seconds()
	r.last = now
	r.tokens += elapsed * r.refillPerSec
	if r.tokens > r.max {
		r.tokens = r.max
	}
	if r.tokens < 1 {
		return false
	}
	r.tokens--
	return true
}

// middleware rate limit: 429 con Retry-After y el mismo cuerpo JSON que
// parsean los SDK. /healthz abierto (los probes no gastan cuota).
func (s *Server) rateLimitMiddleware(next http.Handler, rl *rateLimiter) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" || r.URL.Path == "/readyz" {
			next.ServeHTTP(w, r)
			return
		}
		if !rl.allow() {
			w.Header().Set("Retry-After", "1")
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error": map[string]string{
					"message": "rate limit exceeded, retry later",
					"type":    "rate_limit_error",
				},
			})
			return
		}
		next.ServeHTTP(w, r)
	})
}
