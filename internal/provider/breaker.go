package provider

// Circuit breaker por modelo: un upstream que falla N veces seguidas se
// marca OPEN por un cooldown y el Pick lo salta — los requests sobre un
// upstream caido fallan FAST (502 inmediato del cascade) en vez de esperar
// el timeout completo (120s) en CADA request. Tras el cooldown, half-open:
// un request de prueba decide si el breaker se cierra (recovery) o
// re-abre (el upstream sigue caido).
//
// El comentario del resolver prometia "el caller marca Healthy=false al
// fallar (ver proxy)" — pero nadie lo marcaba: los candidatos se
// reconstruyen frescos en cada llamada y la salud era siempre true. Este
// Breaker es la implementacion real del circuit-breaker prometido.

import (
	"sync"
	"time"
)

const (
	// Fallos consecutivos que abren el breaker.
	BreakerThreshold = 3
	// Cooldown del breaker abierto antes del half-open (request de prueba).
	BreakerCooldown = 30 * time.Second
)

// Breaker: estado compartido de circuit-breaker por modelo (thread-safe).
type Breaker struct {
	mu        sync.Mutex
	failures  map[string]int
	openedAt  map[string]time.Time
	lastProbe map[string]time.Time
	nowFn     func() time.Time
}

func NewBreaker() *Breaker {
	return &Breaker{
		failures:  map[string]int{},
		openedAt:  map[string]time.Time{},
		lastProbe: map[string]time.Time{},
		nowFn:     time.Now,
	}
}

// Allow devuelve true si el modelo puede recibir un request. En estado
// OPEN con cooldown activo devuelve false (fail-fast). Tras el cooldown,
// half-open: permite UN request de prueba (el siguiente queda bloqueado
// por el cooldown re-armado si el probe falla, o cerrado si tiene exito).
func (b *Breaker) Allow(model string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.nowFn()
	if at, open := b.openedAt[model]; open {
		if now.Sub(at) < BreakerCooldown {
			// Cooldown activo: fail-fast, sin probes.
			return false
		}
		// Cooldown expirado: half-open. UN probe: el lastProbe bloquea el
		// flood mientras el probe esta en vuelo (sin Record* el openedAt
		// sigue y el nowFn no avanza en los tests).
		if lp, seen := b.lastProbe[model]; seen && now.Sub(lp) < BreakerCooldown {
			return false
		}
		b.lastProbe[model] = now
	}
	return true
}

// RecordFailure registra un fallo: N fallos consecutivos abren el breaker.
func (b *Breaker) RecordFailure(model string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.failures[model]++
	if b.failures[model] >= BreakerThreshold {
		b.openedAt[model] = b.nowFn()
	}
}

// RecordSuccess cierra el breaker del modelo (recovery confirmado).
func (b *Breaker) RecordSuccess(model string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.failures, model)
	delete(b.openedAt, model)
	delete(b.lastProbe, model)
}
