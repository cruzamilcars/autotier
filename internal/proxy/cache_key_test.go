package proxy

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

// El cache guardaba la RESPUESTA COMPLETA del modelo con una clave que
// solo cubria system + ultimo mensaje de usuario (#24 la diseno para el
// ruteo; despues se cachea la respuesta entera). Dos sesiones distintas
// con el mismo cierre ("ok", "sigue", "hazlo") compartian el texto
// generado para la otra: fuga de contexto entre conversaciones
// (CWE-200) ademas de servir una respuesta que no corresponde al
// historial.
func TestCacheKeyCoversConversationHistory(t *testing.T) {
	s := testServer()
	// Sesion A: contexto confidencial, cierra con "ok".
	bodyA := `{"model":"auto","messages":[` +
		`{"role":"user","content":"recuerda el secreto: clave prod 123"},` +
		`{"role":"assistant","content":"anotado"},` +
		`{"role":"user","content":"ok"}]}`
	reqA := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(bodyA))
	recA := httptest.NewRecorder()
	s.Handler().ServeHTTP(recA, reqA)
	if recA.Code != 200 {
		t.Fatalf("sesion A fallo: code=%d", recA.Code)
	}
	// Sesion B: historial DIFERENTE, mismo ultimo "ok".
	bodyB := `{"model":"auto","messages":[` +
		`{"role":"user","content":"cuanto es 2+2"},` +
		`{"role":"assistant","content":"4"},` +
		`{"role":"user","content":"ok"}]}`
	reqB := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(bodyB))
	recB := httptest.NewRecorder()
	s.Handler().ServeHTTP(recB, reqB)
	if recB.Code != 200 {
		t.Fatalf("sesion B fallo: code=%d", recB.Code)
	}
	if recB.Header().Get("X-Autotier-Cached") == "true" {
		t.Fatal("historial distinto sirvio la respuesta cacheada de otra conversacion")
	}
	// Control: la sesion identica SI sigue cacheando (el ahorro no se rompe).
	reqA2 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(bodyA))
	recA2 := httptest.NewRecorder()
	s.Handler().ServeHTTP(recA2, reqA2)
	if recA2.Header().Get("X-Autotier-Cached") != "true" {
		t.Fatal("sesion identica dejo de cachear")
	}
}

// El pin/deny del request tampoco entraba en la clave (ni siquiera se
// leia antes del hit): un pin=frontier podia recibir la respuesta
// cacheada que otro request habia ruteado al tier barato - el control
// explicito del usuario se ignoraba en silencio.
func TestCacheKeyCoversPin(t *testing.T) {
	s := testServer()
	body := `{"model":"auto","max_tokens":64,"messages":[{"role":"user","content":"explica el captcha"}]}`
	// Pasada sin pin: llena el cache con el tier que el router decida.
	req1 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	rec1 := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec1, req1)
	if rec1.Code != 200 {
		t.Fatalf("pasada sin pin fallo: code=%d", rec1.Code)
	}
	// Mismo prompt con pin=frontier-tier: debe respetar el pin, no el cache.
	req2 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"auto","max_tokens":64,"pin":"frontier-tier","messages":[{"role":"user","content":"explica el captcha"}]}`))
	rec2 := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec2, req2)
	if rec2.Code != 200 {
		t.Fatalf("pasada con pin fallo: code=%d", rec2.Code)
	}
	if rec2.Header().Get("X-Autotier-Cached") == "true" {
		t.Fatal("pin ignorado: se sirvio respuesta cacheada de otro ruteo")
	}
	if tier := rec2.Header().Get("X-Autotier-Tier"); tier != "frontier-tier" {
		t.Fatalf("pin no respetado: tier=%q", tier)
	}
}

// El deny invalido se validaba DESPUES del hit: con el cache lleno un
// X-Autotier-Deny malformado pasaba sin 400 (la validacion de input
// dependia de la suerte del cache).
func TestInvalidDenyRejectedEvenOnCacheHit(t *testing.T) {
	s := testServer()
	body := `{"model":"auto","messages":[{"role":"user","content":"hola cache"}]}`
	req1 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	rec1 := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec1, req1)
	if rec1.Code != 200 {
		t.Fatalf("primera pasada fallo: code=%d", rec1.Code)
	}
	req2 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	req2.Header.Set("X-Autotier-Deny", "no-existe-tier")
	rec2 := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusBadRequest {
		t.Fatalf("deny invalido sobre cache hit debio dar 400, dio %d", rec2.Code)
	}
}

// shot dispara un POST /v1/chat/completions contra el server de test.
func shot(s *Server, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	return rec
}

func mustCached(t *testing.T, rec *httptest.ResponseRecorder, what string) {
	t.Helper()
	if rec.Header().Get("X-Autotier-Cached") != "true" {
		t.Fatalf("%s debio servirse del cache", what)
	}
}

func mustNotCached(t *testing.T, rec *httptest.ResponseRecorder, what string) {
	t.Helper()
	if rec.Header().Get("X-Autotier-Cached") == "true" {
		t.Fatalf("%s sirvio la respuesta cacheada de otro request", what)
	}
}

// El schema de tools no entraba en la clave (solo el bool "hay tools"):
// mismos mensajes, funciones distintas -> misma clave. El cliente
// recibia los tool_calls cacheados de OTRO esquema y ejecutaba una
// funcion que nunca declaro.
func TestCacheKeyCoversToolsSchema(t *testing.T) {
	s := testServer()
	msgs := `"messages":[{"role":"user","content":"busca el error en el log"}]`
	withTools := func(name string) string {
		return `{"model":"auto","max_tokens":64,` + msgs +
			`,"tools":[{"type":"function","function":{"name":"` + name +
			`","parameters":{"type":"object"}}}]}`
	}
	rec1 := shot(s, withTools("search"))
	if rec1.Code != 200 {
		t.Fatalf("pasada con tools=search fallo: code=%d", rec1.Code)
	}
	// Mismo historial, otra funcion declarada: debe re-ejecutar.
	rec2 := shot(s, withTools("calculator"))
	if rec2.Code != 200 {
		t.Fatalf("pasada con tools=calculator fallo: code=%d", rec2.Code)
	}
	mustNotCached(t, rec2, "schema de tools distinto")
	// Control: el MISMO schema sigue cacheando (el ahorro no se rompe).
	mustCached(t, shot(s, withTools("search")), "repeticion con el mismo schema")
}

// tests_failed cambia el resultado del cascade: el gate lo trata como
// fallo SIEMPRE, asi que el reintento del harness escala de tier y
// re-ejecuta. Sin el campo en la clave, el reintento recibia la misma
// respuesta fallida (nunca escalada) marcada como pass - el mecanismo de
// reintento quedaba anulado en silencio por el cache.
func TestCacheKeyCoversTestsFailed(t *testing.T) {
	s := testServer()
	msgs := `"messages":[{"role":"user","content":"arregla el test roto del modulo de facturas"}]`
	body := `{"model":"auto","max_tokens":64,` + msgs + `}`
	rec1 := shot(s, body)
	if rec1.Code != 200 {
		t.Fatalf("pasada normal fallo: code=%d", rec1.Code)
	}
	mustCached(t, shot(s, body), "repeticion normal")
	// Reintento del harness con tests_failed: otra clave, otro cascade.
	rec2 := shot(s, `{"model":"auto","max_tokens":64,"tests_failed":true,`+msgs+`}`)
	if rec2.Code != 200 {
		t.Fatalf("reintento con tests_failed fallo: code=%d", rec2.Code)
	}
	mustNotCached(t, rec2, "reintento con tests_failed")
	// El reintento no piso la entrada de la pasada normal.
	mustCached(t, shot(s, body), "repeticion normal tras el reintento")
}

// X-Autotier-Force: fail-first degradaba la respuesta del mock y la
// cacheaba bajo la clave normal: el siguiente request identico recibia el
// texto pobre con X-Autotier-Cached: true (veneno de cache por header).
func TestCacheKeyCoversForceFail(t *testing.T) {
	s := testServer()
	// En frontier no hay rung arriba: el texto pobre del force-fail
	// sobrevive al gate y es lo que quedaria cacheado.
	body := `{"model":"auto","max_tokens":64,"pin":"frontier-tier",` +
		`"messages":[{"role":"user","content":"revisa el plan de despliegue de esta semana"}]}`
	req1 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	req1.Header.Set("X-Autotier-Force", "fail-first")
	rec1 := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec1, req1)
	if rec1.Code != 200 {
		t.Fatalf("pasada force-fail fallo: code=%d", rec1.Code)
	}
	// Pasada identica SIN la senal: no debe heredar el texto pobre.
	rec2 := shot(s, body)
	if rec2.Code != 200 {
		t.Fatalf("pasada normal fallo: code=%d", rec2.Code)
	}
	mustNotCached(t, rec2, "pasada sin force-fail tras una degradada")
	if strings.Contains(strings.ToLower(rec2.Body.String()), "no estoy seguro") {
		t.Fatal("la pasada normal heredo el texto pobre cacheado por force-fail")
	}
	// Control: la pasada normal si cachea su propia respuesta.
	mustCached(t, shot(s, body), "repeticion de la pasada normal")
}

// response_format / tool_choice / reasoning_effort viajan crudos al
// upstream (mismo mensaje, distinta semantica -> distinta respuesta), y
// ninguno entraba en la clave del cache.
func TestCacheKeyCoversPayloadFields(t *testing.T) {
	s := testServer()
	pair := func(what, withField, withoutField string) {
		t.Helper()
		if rec := shot(s, withField); rec.Code != 200 {
			t.Fatalf("%s: pasada con campo fallo: code=%d", what, rec.Code)
		}
		rec2 := shot(s, withoutField)
		if rec2.Code != 200 {
			t.Fatalf("%s: pasada sin campo fallo: code=%d", what, rec2.Code)
		}
		mustNotCached(t, rec2, what)
	}
	msgs := func(n int) string {
		return `"messages":[{"role":"user","content":"estado del despliegue numero ` +
			strconv.Itoa(n) + `"}]`
	}
	pair("response_format",
		`{"model":"auto","max_tokens":64,`+msgs(1)+`,"response_format":{"type":"json_object"}}`,
		`{"model":"auto","max_tokens":64,`+msgs(1)+`}`)
	pair("tool_choice",
		`{"model":"auto","max_tokens":64,`+msgs(2)+`,"tool_choice":"auto","tools":`+
			`[{"type":"function","function":{"name":"search","parameters":{"type":"object"}}}]}`,
		`{"model":"auto","max_tokens":64,`+msgs(2)+`,"tools":`+
			`[{"type":"function","function":{"name":"search","parameters":{"type":"object"}}}]}`)
	pair("reasoning_effort",
		`{"model":"auto","max_tokens":64,`+msgs(3)+`,"reasoning_effort":"high"}`,
		`{"model":"auto","max_tokens":64,`+msgs(3)+`}`)
}
