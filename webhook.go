package main

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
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
	maxReference = 255
	storeTimeout = 5 * time.Second
)

type receiver struct {
	db *pgxpool.Pool
	// xenditToken must not be empty, or a request without a token would pass.
	xenditToken string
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
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		slog.WarnContext(ctx, "cannot read a webhook", "err", err)
		code := http.StatusBadRequest
		if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
			code = http.StatusRequestEntityTooLarge
		}
		w.WriteHeader(code)
		return
	}
	var in struct {
		Event string `json:"event"`
		Data  struct {
			ReferenceID string `json:"reference_id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &in); err != nil {
		slog.WarnContext(ctx, "a webhook is not the JSON that we expect", "err", err)
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	e := &providerv1.WebhookReceived{Provider: commonv1.Provider_PROVIDER_XENDIT, ReferenceId: in.Data.ReferenceID, Subject: xenditSubject(in.Event)}
	if err := s.store(ctx, in.Event, body, e); err != nil {
		slog.ErrorContext(ctx, "cannot store a webhook", "err", err)
		// The provider sends it again.
		w.WriteHeader(http.StatusServiceUnavailable)
	}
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
		if e.GetSubject() == providerv1.WebhookSubject_WEBHOOK_SUBJECT_UNSPECIFIED || e.GetReferenceId() == "" || len(e.GetReferenceId()) > maxReference {
			slog.WarnContext(ctx, "webhook is stored but starts nothing", "provider", provider, "event", event, "webhook_id", id)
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
