package proxy

// Apagado elegante: al recibir la senal, deja de aceptar conexiones nuevas
// y drena las requests en vuelo (SSE incluido) hasta `timeout`. Sin esto,
// un Ctrl+C cortaba las respuestas a medio servir - requests de pago
// desperdiciadas y harnesses viendo conexiones rotas.
//
// `stop` inyectable para tests multiplataforma (en main llega de
// signal.Notify).

import (
	"context"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
)

func WaitForShutdown(srv *http.Server, timeout time.Duration, stop <-chan os.Signal) {
	if stop == nil {
		ch := make(chan os.Signal, 1)
		signal.Notify(ch, os.Interrupt, syscall.SIGTERM)
		stop = ch
	}
	<-stop
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	_ = srv.Shutdown(ctx)
}
