package main

import (
	"context"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.opentelemetry.io/otel"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	commonv1 "github.com/shoelfikar/payment-shared/gen/common/v1"
	providerv1 "github.com/shoelfikar/payment-shared/gen/provider/v1"
	"github.com/shoelfikar/payment-shared/kit/events"
	"github.com/shoelfikar/payment-shared/kit/telemetry"
)

const (
	maxBody      = 1 << 20
	maxID        = 255
	storeTimeout = 5 * time.Second
)

type receiver struct {
	db *pgxpool.Pool
	// xenditToken must not be empty, or a request without a token would pass.
	xenditToken string
	// midtransKey must not be empty either, or anyone could sign a webhook.
	midtransKey string
	doku        *dokuKeys
}

// xendit answers 200 as soon as the webhook is stored. It does not look at what
// the webhook says about the payment, because Xendit does not sign the body.
func (s *receiver) xendit(w http.ResponseWriter, r *http.Request) {
	ctx, span := otel.Tracer("webhook-service").Start(r.Context(), r.Pattern)
	defer span.End()
	token := r.Header.Values("X-Callback-Token")
	if len(token) != 1 || subtle.ConstantTimeCompare([]byte(token[0]), []byte(s.xenditToken)) != 1 {
		// shortcut: a log line instead of a metric, until there are metrics in F6
		slog.WarnContext(ctx, "refused a webhook with a wrong token", "provider", "XENDIT")
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	var in struct {
		Event string `json:"event"`
		Data  struct {
			ReferenceID string `json:"reference_id"`
		} `json:"data"`
	}
	body, ok := read(ctx, w, r)
	if !ok || !parse(ctx, w, body, &in) {
		return
	}
	e := &providerv1.WebhookReceived{Provider: commonv1.Provider_PROVIDER_XENDIT, ReferenceId: in.Data.ReferenceID, Subject: xenditSubject(in.Event)}
	s.keep(ctx, w, in.Event, body, e)
}

// midtrans answers 200 as soon as the webhook is stored. The signature covers
// the reference, the code and the amount, but neither the status nor the ID of
// the transaction.
// https://docs.midtrans.com/docs/https-notification-webhooks
func (s *receiver) midtrans(w http.ResponseWriter, r *http.Request) {
	ctx, span := otel.Tracer("webhook-service").Start(r.Context(), r.Pattern)
	defer span.End()
	var in struct {
		ReferenceID   string `json:"order_id"`
		Code          string `json:"status_code"`
		Amount        string `json:"gross_amount"`
		Signature     string `json:"signature_key"`
		TransactionID string `json:"transaction_id"`
		Status        string `json:"transaction_status"`
	}
	body, ok := read(ctx, w, r)
	if !ok || !parse(ctx, w, body, &in) {
		return
	}
	sum := sha512.Sum512([]byte(in.ReferenceID + in.Code + in.Amount + s.midtransKey))
	if subtle.ConstantTimeCompare([]byte(hex.EncodeToString(sum[:])), []byte(in.Signature)) != 1 {
		slog.WarnContext(ctx, "refused a webhook with a wrong signature", "provider", "MIDTRANS")
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	e := &providerv1.WebhookReceived{
		Provider: commonv1.Provider_PROVIDER_MIDTRANS, ReferenceId: in.ReferenceID, ProviderTransactionId: in.TransactionID,
		Subject: providerv1.WebhookSubject_WEBHOOK_SUBJECT_PAYMENT,
	}
	// Midtrans sends this right after our create, whose answer tells more.
	if in.Status == "pending" {
		e.Subject = providerv1.WebhookSubject_WEBHOOK_SUBJECT_UNSPECIFIED
	}
	s.keep(ctx, w, in.Status, body, e)
}

// read returns the body. If it cannot, it answers the request and returns false.
func read(ctx context.Context, w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		slog.WarnContext(ctx, "cannot read a webhook", "err", err)
		code := http.StatusBadRequest
		if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
			code = http.StatusRequestEntityTooLarge
		}
		w.WriteHeader(code)
		return nil, false
	}
	return body, true
}

// parse puts the JSON of a webhook in into. If it cannot, it answers the request
// and returns false.
func parse(ctx context.Context, w http.ResponseWriter, body []byte, into any) bool {
	err := json.Unmarshal(body, into)
	if err != nil {
		slog.WarnContext(ctx, "a webhook is not the JSON that we expect", "err", err)
		w.WriteHeader(http.StatusBadRequest)
	}
	return err == nil
}

// keep stores the webhook. If it cannot, it answers the request and returns
// false.
func (s *receiver) keep(ctx context.Context, w http.ResponseWriter, event string, body []byte, e *providerv1.WebhookReceived) bool {
	err := s.store(ctx, event, body, e)
	if err != nil {
		slog.ErrorContext(ctx, "cannot store a webhook", "err", err)
		// The provider sends it again.
		w.WriteHeader(http.StatusServiceUnavailable)
	}
	return err == nil
}

func xenditSubject(event string) providerv1.WebhookSubject {
	switch kind, _, _ := strings.Cut(event, "."); kind {
	case "payment", "payment_request":
		return providerv1.WebhookSubject_WEBHOOK_SUBJECT_PAYMENT
	case "refund":
		return providerv1.WebhookSubject_WEBHOOK_SUBJECT_REFUND
	}
	return providerv1.WebhookSubject_WEBHOOK_SUBJECT_UNSPECIFIED
}

// store keeps the webhook and writes its event in one transaction. A webhook
// that is already there changes nothing.
func (s *receiver) store(ctx context.Context, event string, body []byte, e *providerv1.WebhookReceived) error {
	ctx, cancel := context.WithTimeout(ctx, storeTimeout)
	defer cancel()
	ctx = telemetry.With(ctx, "reference_id", e.GetReferenceId())
	provider := strings.TrimPrefix(e.GetProvider().String(), "PROVIDER_")
	sum := sha256.Sum256(body)
	return pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		var id string
		var received time.Time
		err := tx.QueryRow(ctx, `INSERT INTO webhooks (provider, sha256, body, event) VALUES ($1, $2, $3, $4)
			ON CONFLICT (provider, sha256) DO NOTHING RETURNING id, received_at`, provider, sum[:], body, event).Scan(&id, &received)
		if errors.Is(err, pgx.ErrNoRows) {
			slog.InfoContext(ctx, "webhook came again", "provider", provider, "event", event)
			return nil
		}
		if err != nil {
			return err
		}
		// Another answer than 200 would only make the provider send it again.
		if e.GetSubject() == providerv1.WebhookSubject_WEBHOOK_SUBJECT_UNSPECIFIED || e.GetReferenceId() == "" || max(len(e.GetReferenceId()), len(e.GetProviderTransactionId())) > maxID {
			level := slog.LevelWarn
			if event == "pending" {
				level = slog.LevelInfo // every payment at Midtrans has one
			}
			slog.Log(ctx, level, "webhook is stored but starts nothing", "provider", provider, "event", event, "webhook_id", id)
			return nil
		}
		e.EventId, e.ReceivedAt = id, timestamppb.New(received)
		value, err := proto.Marshal(e)
		if err != nil {
			return err
		}
		slog.InfoContext(ctx, "webhook stored", "provider", provider, "event", event, "event_id", id)
		return events.Write(ctx, tx, events.Event{ID: id, Topic: events.ProviderEvents, Key: e.GetReferenceId(), Value: value})
	})
}
