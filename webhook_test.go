package main

import (
	"crypto/sha512"
	"fmt"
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

const (
	token       = "the-right-token"
	midtransKey = "the-right-key"
)

// webhook has the shape of a real one from the Xendit sandbox.
func webhook(event, reference string) string {
	return `{"created":"2026-12-27T09:10:58.849Z","business_id":"b","event":"` + event + `","api_version":"v3","data":{"payment_id":"py-1","reference_id":"` + reference + `","payment_request_id":"pr-1","request_amount":10000,"channel_code":"QRIS","status":"SUCCEEDED"}}`
}

// notice has the shape of a real one from the Midtrans sandbox. The signature
// is of this reference, code and amount.
func notice(reference, code, amount, transaction, status string) string {
	sum := sha512.Sum512([]byte(reference + code + amount + midtransKey))
	return fmt.Sprintf(`{"va_numbers":[{"va_number":"51791826801297381755084","bank":"bca"}],"transaction_time":"2026-12-27 15:47:01","transaction_status":%q,"transaction_id":%q,"status_message":"midtrans payment notification","status_code":%q,"signature_key":"%x","payment_type":"bank_transfer","order_id":%q,"gross_amount":%q,"currency":"IDR"}`,
		status, transaction, code, sum, reference, amount)
}

func start(t *testing.T, pool *pgxpool.Pool) string {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &receiver{db: pool, xenditToken: token, midtransKey: midtransKey, doku: testDoku(t)}
	go func() { _ = serve(t.Context(), l, s) }()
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

	midtrans := strings.TrimSuffix(url, "xendit") + "midtrans"
	t.Run("E40 a Midtrans webhook with a wrong signature stores nothing", func(t *testing.T) {
		clean(t)
		good := notice("ref", "200", "10000.00", "tx-1", "settlement")
		signature := good[strings.Index(good, `"signature_key":"`)+17:][:128]
		for name, change := range map[string][2]string{
			"reference":       {`"order_id":"ref"`, `"order_id":"ref2"`},
			"code":            {`"status_code":"200"`, `"status_code":"201"`},
			"amount":          {"10000.00", "1.00"},
			"signature":       {signature, strings.Repeat("0", 128)},
			"empty signature": {signature, ""},
			"no signature":    {"signature_key", "other"},
			"part of it":      {signature, signature[:64]},
			"second key":      {`"currency"`, `"order_id":"ref2","currency"`},
		} {
			body := strings.Replace(good, change[0], change[1], 1)
			if body == good {
				t.Fatalf("%s: nothing changed", name)
			}
			if code := post(t, midtrans, body); code != 401 {
				t.Errorf("%s: got %d", name, code)
			}
		}
		if code := post(t, midtrans, `{}`, token); code != 401 {
			t.Errorf("the token of Xendit: got %d", code)
		}
		if code := post(t, midtrans, `{"order_id":`); code != 400 {
			t.Errorf("broken JSON: got %d", code)
		}
		stored(t, 0, 0)
	})

	t.Run("a Midtrans webhook becomes one event", func(t *testing.T) {
		clean(t)
		// E37: the same reference can have two payments.
		for i, transaction := range []string{"tx-1", "tx-2"} {
			body := notice("ref", "200", "10000.00", transaction, "settlement")
			for range 2 {
				if code := post(t, midtrans, body); code != 200 {
					t.Fatalf("got %d", code)
				}
			}
			stored(t, i+1, i+1)
			var value []byte
			if err := pool.QueryRow(t.Context(), `SELECT value FROM outbox WHERE key = 'ref' ORDER BY id DESC LIMIT 1`).Scan(&value); err != nil {
				t.Fatal(err)
			}
			var got providerv1.WebhookReceived
			if err := proto.Unmarshal(value, &got); err != nil {
				t.Fatal(err)
			}
			if got.GetProvider() != commonv1.Provider_PROVIDER_MIDTRANS || got.GetReferenceId() != "ref" || got.GetProviderTransactionId() != transaction ||
				got.GetSubject() != providerv1.WebhookSubject_WEBHOOK_SUBJECT_PAYMENT {
				t.Errorf("event = %v", &got)
			}
		}
		for i, body := range []string{
			notice("ref", "201", "10000.00", "tx-1", "pending"),
			notice("", "200", "10000.00", "tx-1", "settlement"),
			notice("ref", "200", "10000.00", strings.Repeat("x", 256), "settlement"),
		} {
			if code := post(t, midtrans, body); code != 200 {
				t.Errorf("got %d for %.80s", code, body)
			}
			stored(t, 3+i, 2)
		}
	})

	t.Run("a DOKU webhook becomes one event", func(t *testing.T) {
		clean(t)
		base := strings.TrimSuffix(url, "/webhooks/xendit")
		doku := func(body string) {
			t.Helper()
			code, answer := send(t, base+"/webhooks/doku", body, dokuSign("/webhooks/doku", getToken(t, base), body))
			if code != 200 || answer != `{"responseCode":"2000000","responseMessage":"Successful"}` {
				t.Errorf("got %d %s for %.80s", code, answer, body)
			}
		}
		const refund = `"refundNo":"doku-2","partnerRefundNo":"refund-1","refundAmount":{"value":"1000.00","currency":"IDR"},`
		events := 0
		for _, tt := range []struct {
			name, body, reference, transaction, event string
			subject                                   providerv1.WebhookSubject
		}{
			{"VA", dokuVA("ref-va", "key1"), "ref-va", "key1", "paid", providerv1.WebhookSubject_WEBHOOK_SUBJECT_PAYMENT},
			{"E37 VA with the same reference", dokuVA("ref-va", "key2"), "ref-va", "key2", "paid", providerv1.WebhookSubject_WEBHOOK_SUBJECT_PAYMENT},
			{"wallet", dokuWallet("ref-w", "key3", "00", ""), "ref-w", "key3", "00", providerv1.WebhookSubject_WEBHOOK_SUBJECT_PAYMENT},
			{"failed wallet", dokuWallet("ref-f", "key4", "06", ""), "ref-f", "key4", "06", providerv1.WebhookSubject_WEBHOOK_SUBJECT_PAYMENT},
			{"E52 refund", dokuWallet("ref-w", "key3", "00", refund), "refund-1", "key3", "refund 00", providerv1.WebhookSubject_WEBHOOK_SUBJECT_REFUND},
		} {
			for range 2 { // E45
				doku(tt.body)
			}
			events++
			stored(t, events, events)
			var event string
			var value []byte
			if err := pool.QueryRow(t.Context(), `SELECT event, value FROM outbox o JOIN webhooks w ON w.id::text = event_id ORDER BY o.id DESC LIMIT 1`).Scan(&event, &value); err != nil {
				t.Fatal(err)
			}
			var got providerv1.WebhookReceived
			if err := proto.Unmarshal(value, &got); err != nil {
				t.Fatal(err)
			}
			if got.GetProvider() != commonv1.Provider_PROVIDER_DOKU || got.GetReferenceId() != tt.reference || got.GetProviderTransactionId() != tt.transaction ||
				got.GetSubject() != tt.subject || event != tt.event {
				t.Errorf("%s: event %q = %v", tt.name, event, &got)
			}
		}
		// The second is a refund that was not made here.
		for i, body := range []string{`{}`, dokuWallet("ref-w", "key3", "00", `"refundNo":"doku-3",`), dokuVA("", "key5")} {
			doku(body)
			stored(t, events+i+1, events)
		}
		const broken = `{"trxId":"ref-va"`
		if code, _ := send(t, base+"/webhooks/doku", broken, dokuSign("/webhooks/doku", getToken(t, base), broken)); code != 400 {
			t.Errorf("broken JSON: got %d", code)
		}
		stored(t, events+3, events)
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
	midtrans := strings.TrimSuffix(url, "xendit") + "midtrans"
	if code := post(t, midtrans, notice("ref", "200", "10000.00", "tx-1", "settlement")); code != 503 { // E41
		t.Errorf("Midtrans: got %d", code)
	}
	if code := post(t, midtrans, `{"signature_key":"sent-signature"}`); code != 401 {
		t.Errorf("Midtrans: got %d", code)
	}
	base := strings.TrimSuffix(url, "/webhooks/xendit")
	access := getToken(t, base)
	for _, reference := range []string{"ref", "changed"} {
		send(t, base+"/webhooks/doku", dokuVA(reference, "key1"), dokuSign("/webhooks/doku", access, dokuVA("ref", "key1")))
	}
	send(t, base+"/webhooks/doku/token", `{}`, map[string]string{"X-SIGNATURE": "sent-signature"})
	for _, secret := range []string{dokuSecret, access, "1900890000211738", token, "sent-token", "hidden", "payment_request_id", midtransKey, "sent-signature", "51791826801297381755084"} {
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

// Without a key, everybody could sign a webhook.
func TestNoMidtransKey(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = serve(t.Context(), l, &receiver{xenditToken: token}) }()
	if code := post(t, "http://"+l.Addr().String()+"/webhooks/midtrans", `{}`); code != 404 {
		t.Errorf("got %d", code)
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
