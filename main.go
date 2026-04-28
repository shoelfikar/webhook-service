package main

import (
	"context"
	"embed"
	"errors"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/shoelfikar/payment-shared/kit/db"
	"github.com/shoelfikar/payment-shared/kit/events"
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
	token := os.Getenv("XENDIT_WEBHOOK_TOKEN")
	if token == "" {
		log.Fatal("XENDIT_WEBHOOK_TOKEN is empty")
	}
	doku, err := newDokuKeys(os.Getenv("DOKU_CLIENT_ID"), os.Getenv("DOKU_SECRET_KEY"), os.Getenv("DOKU_PUBLIC_KEY"))
	if err != nil {
		log.Fatal(err)
	}
	pool, err := db.Open(ctx, migrations)
	if err != nil {
		log.Fatal(err)
	}
	defer pool.Close()
	l, err := net.Listen("tcp", ":8080")
	if err != nil {
		log.Fatal(err)
	}
	stopped := make(chan error, 2)
	go func() {
		stopped <- serve(ctx, l, &receiver{db: pool, xenditToken: token, midtransKey: os.Getenv("MIDTRANS_SIGNATURE_KEY"), doku: doku})
	}()
	go func() { stopped <- events.Relay(ctx, pool) }()
	for range cap(stopped) {
		if err := <-stopped; err != nil {
			log.Fatal(err)
		}
	}
}

// serve runs until ctx ends, then lets open requests finish.
func serve(ctx context.Context, l net.Listener, s *receiver) error {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(http.ResponseWriter, *http.Request) {})
	mux.HandleFunc("POST /webhooks/xendit", s.xendit)
	if s.midtransKey != "" {
		mux.HandleFunc("POST /webhooks/midtrans", s.midtrans)
	}
	if s.doku != nil {
		mux.HandleFunc("POST /webhooks/doku", s.dokuWebhook)
		mux.HandleFunc("POST /webhooks/doku/token", s.dokuToken)
	}
	srv := &http.Server{Handler: mux, ReadTimeout: 10 * time.Second}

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
