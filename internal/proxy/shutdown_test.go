package proxy

import (
	"net"
	"net/http"
	"os"
	"sync"
	"testing"
	"time"
)

func newTestListener(t *testing.T) net.Listener {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	return l
}

// El apagado elegante drena la request en vuelo antes de volver: si la
// senal llega con un handler dormido, Shutdown espera (hasta timeout) a
// que termine. Sin drain, la respuesta se cortaria a mitad.
func TestWaitForShutdownDrainsInFlight(t *testing.T) {
	completed := make(chan struct{})
	var once sync.Once
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(400 * time.Millisecond)
		once.Do(func() { close(completed) })
	})}
	listener := newTestListener(t)
	go func() { _ = srv.Serve(listener) }()

	stop := make(chan os.Signal, 1)
	done := make(chan struct{})
	go func() {
		WaitForShutdown(srv, 5*time.Second, stop)
		close(done)
	}()

	// Request en vuelo contra el servidor real.
	go func() {
		client := &http.Client{Timeout: 5 * time.Second}
		resp, err := client.Get("http://" + listener.Addr().String() + "/")
		if err == nil {
			_ = resp.Body.Close()
		}
	}()

	time.Sleep(120 * time.Millisecond) // deja la request entrar en vuelo
	stop <- os.Interrupt

	select {
	case <-done:
		// Shutdown volvio: la request debio completarse antes (drain).
		select {
		case <-completed:
			// correcto: la respuesta termino dentro del drain.
		default:
			t.Fatalf("Shutdown volvio sin drenar la request en vuelo")
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("WaitForShutdown no volvio (timeout del drain)")
	}
}
