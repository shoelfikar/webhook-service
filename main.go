package main

import (
	"context"
	"embed"
	"errors"
	"log"
	"net"
	"net/http"
	"os/signal"
	"syscall"
	"time"

	"github.com/shoelfikar/payment-shared/kit/db"
	"github.com/shoelfikar/payment-shared/kit/telemetry"
)

//go:embed migrations
var migrations embed.FS

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	flush, err := telemetry.Start(ctx, "webhook-service")
	if err != nil {
		log.Fatal(err)
	}
	defer flush()
	pool, err := db.Open(ctx, migrations)
	if err != nil {
		log.Fatal(err)
	}
	defer pool.Close()
	l, err := net.Listen("tcp", ":8080")
	if err != nil {
		log.Fatal(err)
	}
	if err := serve(ctx, l); err != nil {
		log.Fatal(err)
	}
}

// serve runs until ctx ends, then lets open requests finish.
func serve(ctx context.Context, l net.Listener) error {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(http.ResponseWriter, *http.Request) {})
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}

	failed := make(chan error, 1)
	go func() { failed <- srv.Serve(l) }()
	select {
	case err := <-failed:
		return err
	case <-ctx.Done():
	}
	// Docker kills the container ten seconds after it asks it to stop.
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		return err
	}
	if err := <-failed; !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
