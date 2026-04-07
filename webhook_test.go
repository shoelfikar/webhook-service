package main

import (
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"
	"google.golang.org/protobuf/proto"

	commonv1 "github.com/shoelfikar/payment-shared/gen/common/v1"
	providerv1 "github.com/shoelfikar/payment-shared/gen/provider/v1"
	"github.com/shoelfikar/payment-shared/kit/db"
	"github.com/shoelfikar/payment-shared/kit/events"
)

const token = "the-right-token"

// webhook has the shape of a real one from the Xendit sandbox.
func webhook(event, reference string) string {
	return `{"created":"2026-12-27T09:10:58.849Z","business_id":"b","event":"` + event + `","api_version":"v3","data":{"payment_id":"py-1","reference_id":"` + reference + `","payment_request_id":"pr-1","request_amount":10000,"channel_code":"QRIS","status":"SUCCEEDED"}}`
}

func start(t *testing.T, pool *pgxpool.Pool) string {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = serve(t.Context(), l, &receiver{db: pool, xenditToken: token}) }()
	return "http://" + l.Addr().String() + "/webhooks/xendit"
}

func post(t *testing.T, url, body string, tokens ...string) int {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, url, strings.NewReader(body))
	r.RequestURI = ""
	r.Header["X-Callback-Token"] = tokens
	res, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Error(err)
		return 0
	}
	defer res.Body.Close()
	return res.StatusCode
}

// TestWebhooks needs Docker. It is skipped only if there is none and
// DOCKER_HOST does not ask for one.
func TestWebhooks(t *testing.T) {
	if os.Getenv("DOCKER_HOST") == "" {
		testcontainers.SkipIfProviderIsNotHealthy(t)
	}
	c, err := postgres.Run(t.Context(), "postgres:17.5-alpine", postgres.BasicWaitStrategies(), testcontainers.WithCmdArgs("-c", "fsync=off"))
	testcontainers.CleanupContainer(t, c)
	if err != nil {
		t.Fatal(err)
	}
	address, err := c.ConnectionString(t.Context(), "sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("DATABASE_URL", address)
	pool, err := db.Open(t.Context(), migrations)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	url := start(t, pool)
	// stored counts the webhooks and the events that wait for Kafka.
	stored := func(t *testing.T, webhooks, waiting int) {
		t.Helper()
		var w, o int
		if err := pool.QueryRow(t.Context(), `SELECT (SELECT count(*) FROM webhooks), (SELECT count(*) FROM outbox)`).Scan(&w, &o); err != nil {
			t.Fatal(err)
		}
		if w != webhooks || o != waiting {
			t.Errorf("%d webhooks and %d events are stored, want %d and %d", w, o, webhooks, waiting)
		}
	}
	clean := func(t *testing.T) {
		if _, err := pool.Exec(t.Context(), `TRUNCATE webhooks, outbox`); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("E40 a wrong token stores nothing", func(t *testing.T) {
		for name, tokens := range map[string][]string{"none": nil, "empty": {""}, "wrong": {"the-wrong-token"}, "prefix": {token[:5]}, "two": {token, token}} {
			if code := post(t, url, webhook("payment.capture", "ref"), tokens...); code != 401 {
				t.Errorf("%s: got %d", name, code)
			}
		}
		stored(t, 0, 0)
	})

	t.Run("a payment webhook becomes one event", func(t *testing.T) {
		clean(t)
		for event, subject := range map[string]providerv1.WebhookSubject{
			"payment.capture":        providerv1.WebhookSubject_WEBHOOK_SUBJECT_PAYMENT,
			"payment_request.expiry": providerv1.WebhookSubject_WEBHOOK_SUBJECT_PAYMENT,
			"refund.succeeded":       providerv1.WebhookSubject_WEBHOOK_SUBJECT_REFUND,
		} {
			body := webhook(event, event)
			if code := post(t, url, body, token); code != 200 {
				t.Fatalf("%s: got %d", event, code)
			}
			var id, topic string
			var value, raw []byte
			if err := pool.QueryRow(t.Context(), `SELECT event_id, topic, value FROM outbox WHERE key = $1`, event).Scan(&id, &topic, &value); err != nil {
				t.Fatal(err)
			}
			var got providerv1.WebhookReceived
			if err := proto.Unmarshal(value, &got); err != nil {
				t.Fatal(err)
			}
			if topic != events.ProviderEvents || id == "" || got.GetEventId() != id || got.GetReferenceId() != event || got.GetSubject() != subject ||
				got.GetProvider() != commonv1.Provider_PROVIDER_XENDIT || !got.GetReceivedAt().IsValid() {
				t.Errorf("event = %v on %s", &got, topic)
			}
			if err := pool.QueryRow(t.Context(), `SELECT body FROM webhooks WHERE event = $1`, event).Scan(&raw); err != nil || string(raw) != body {
				t.Errorf("stored %s, %v", raw, err)
			}
		}
	})

	t.Run("E43 and E45 the same webhook counts once", func(t *testing.T) {
		clean(t)
		var wg sync.WaitGroup
		for range 20 {
			wg.Go(func() {
				if code := post(t, url, webhook("payment.capture", "same"), token); code != 200 {
					t.Errorf("got %d", code)
				}
			})
		}
		wg.Wait()
		stored(t, 1, 1)
		post(t, url, webhook("payment.capture", "other"), token)
		stored(t, 2, 2)
	})

	t.Run("a webhook that we cannot use is kept without an event", func(t *testing.T) {
		clean(t)
		for _, body := range []string{webhook("payout.succeeded", "ref"), webhook("payment.capture", ""), webhook("payment.capture", strings.Repeat("x", 256)), `{}`} {
			if code := post(t, url, body, token); code != 200 {
				t.Errorf("got %d for %.80s", code, body)
			}
		}
		stored(t, 4, 0)
	})

	t.Run("a broken webhook is refused", func(t *testing.T) {
		clean(t)
		if code := post(t, url, `{"event":`, token); code != 400 {
			t.Errorf("got %d for broken JSON", code)
		}
		if code := post(t, url, strings.Repeat(" ", maxBody+1), token); code != 413 {
			t.Errorf("got %d for a large body", code)
		}
		stored(t, 0, 0)
	})

	t.Run("a webhook without its event is not stored", func(t *testing.T) {
		clean(t)
		if _, err := pool.Exec(t.Context(), `ALTER TABLE outbox RENAME TO gone`); err != nil {
			t.Fatal(err)
		}
		if code := post(t, url, webhook("payment.capture", "ref"), token); code != 503 {
			t.Errorf("got %d", code)
		}
		if _, err := pool.Exec(t.Context(), `ALTER TABLE gone RENAME TO outbox`); err != nil {
			t.Fatal(err)
		}
		stored(t, 0, 0)
		// The provider sends it again.
		if code := post(t, url, webhook("payment.capture", "ref"), token); code != 200 {
			t.Errorf("got %d", code)
		}
		stored(t, 1, 1)
	})
}

func TestNoDatabase(t *testing.T) {
	// The token and the address of the database must not reach the logs.
	var logs lockedBuffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	pool, err := pgxpool.New(t.Context(), "postgres://u:hidden@127.0.0.1:1/db?sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	url := start(t, pool)
	if code := post(t, url, webhook("payment.capture", "ref"), token); code != 503 { // E41
		t.Errorf("got %d", code)
	}
	if code := post(t, url, webhook("payment.capture", "ref"), "sent-token"); code != 401 {
		t.Errorf("got %d", code)
	}
	for _, secret := range []string{token, "sent-token", "hidden", "payment_request_id"} {
		if strings.Contains(logs.String(), secret) {
			t.Errorf("the log has %q", secret)
		}
	}
	for path, want := range map[string]int{"/webhooks/other": 404, "/webhooks/xendit": 405} {
		res, err := http.Get(strings.TrimSuffix(url, "/webhooks/xendit") + path)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, res.Body)
		res.Body.Close()
		if res.StatusCode != want {
			t.Errorf("GET %s: got %d", path, res.StatusCode)
		}
	}
}

type lockedBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}
