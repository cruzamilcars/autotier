package provider

import (
	"testing"
	"time"
)

func TestBreakerOpensAfterThreshold(t *testing.T) {
	b := NewBreaker()
	for i := 0; i < BreakerThreshold; i++ {
		if !b.Allow("m1") {
			t.Fatalf("Allow false antes del threshold (fallo %d)", i+1)
		}
		b.RecordFailure("m1")
	}
	if b.Allow("m1") {
		t.Fatal("el breaker debio abrirse tras 3 fallos")
	}
	// Otro modelo sin fallos: Allow true (breakers independientes).
	if !b.Allow("m2") {
		t.Fatal("m2 no debe verse afectado por los fallos de m1")
	}
}

func TestBreakerSuccessResets(t *testing.T) {
	b := NewBreaker()
	b.RecordFailure("m1")
	b.RecordFailure("m1")
	b.RecordSuccess("m1")
	// El exito resetea: 1 fallo < threshold, Allow true.
	if !b.Allow("m1") {
		t.Fatal("el exito debio resetear el contador")
	}
}

func TestBreakerHalfOpenAfterCooldown(t *testing.T) {
	b := NewBreaker()
	base := time.Now()
	now := base
	b.nowFn = func() time.Time { return now }

	for i := 0; i < BreakerThreshold; i++ {
		b.RecordFailure("m1")
	}
	if b.Allow("m1") {
		t.Fatal("el breaker abierto debe bloquear durante el cooldown")
	}

	// Avanza el reloj mas alla del cooldown: half-open, el probe pasa.
	now = now.Add(BreakerCooldown + time.Second)
	if !b.Allow("m1") {
		t.Fatal("tras el cooldown el half-open debe permitir el probe")
	}
	// El probe fallo: re-abre SIN esperar otro cooldown completo (fail-fast
	// en el probe fallido, el upstream sigue caido).
	now = now.Add(time.Second)
	b.RecordFailure("m1")
	if b.Allow("m1") {
		t.Fatal("el probe fallido debe re-abrir el breaker")
	}
}

func TestBreakerHalfOpenSuccessCloses(t *testing.T) {
	b := NewBreaker()
	base := time.Now()
	now := base
	b.nowFn = func() time.Time { return now }

	for i := 0; i < BreakerThreshold; i++ {
		b.RecordFailure("m1")
	}
	now = now.Add(BreakerCooldown + time.Second)
	if !b.Allow("m1") {
		t.Fatal("half-open debe permitir el probe")
	}
	b.RecordSuccess("m1")
	// El probe funciono: cerrado, Allow true con contador en 0.
	if !b.Allow("m1") {
		t.Fatal("el probe exitoso debe cerrar el breaker")
	}
	if len(b.failures) != 0 || len(b.openedAt) != 0 {
		t.Fatalf("el recovery debe resetear el estado: %+v", b.failures)
	}
}

func TestBreakerHalfOpenUnProbePorCooldown(t *testing.T) {
	b := NewBreaker()
	base := time.Now()
	now := base
	b.nowFn = func() time.Time { return now }

	for i := 0; i < BreakerThreshold; i++ {
		b.RecordFailure("m1")
	}
	now = now.Add(BreakerCooldown + time.Second)
	if !b.Allow("m1") {
		t.Fatal("half-open debe permitir el primer probe")
	}
	// Sin que el probe termine (sin Record*), el flood de requests del
	// mismo modelo NO debe pasar (un solo probe por ventana de cooldown).
	for i := 0; i < 10; i++ {
		if b.Allow("m1") {
			t.Fatalf("el flood durante el half-open debio bloquearse (request %d)", i+1)
		}
	}
}
