package proxy

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Quiet: ninguna escritura a disco por request (despliegues embebidos sin
// volumen persistente). El routing sigue funcionando igual.
func TestQuietLogSkipsDisk(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "q.jsonl")
	s2 := New(Config{Mock: true, LogPath: logPath, AgentsDir: "test-agents-none", Quiet: true})
	for i := 0; i < 3; i++ {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"auto","messages":[{"role":"user","content":"hola"}]}`))
		rec := httptest.NewRecorder()
		s2.Handler().ServeHTTP(rec, req)
		if rec.Code != 200 {
			t.Fatalf("quiet debio rutear, code=%d body=%s", rec.Code, rec.Body.String())
		}
	}
	if _, err := os.Stat(logPath); !os.IsNotExist(err) {
		t.Fatalf("quiet escribio el log: %v", err)
	}
}

// Paridad: sin Quiet el log se escribe (comportamiento previo intacto).
func TestNonQuietLogWrites(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "n.jsonl")
	s := New(Config{Mock: true, LogPath: logPath, AgentsDir: "test-agents-none"})
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"auto","messages":[{"role":"user","content":"hola"}]}`))
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("request fallo: code=%d", rec.Code)
	}
	if _, err := os.Stat(logPath); err != nil {
		t.Fatalf("sin quiet el log debio existir: %v", err)
	}
}
