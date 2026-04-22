package main

import (
	"cmp"
	"crypto"
	"crypto/hmac"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"go.opentelemetry.io/otel"

	commonv1 "github.com/shoelfikar/payment-shared/gen/common/v1"
	providerv1 "github.com/shoelfikar/payment-shared/gen/provider/v1"
)

// dokuTokenLife is how long DOKU may use a token. It asks for a new one before
// every webhook.
const dokuTokenLife = 15 * time.Minute

// dokuKeys checks what DOKU sends.
type dokuKeys struct {
	clientID, secret string
	public           *rsa.PublicKey
}

// newDokuKeys takes the public key of DOKU as base64, which is its PEM file
// without the first and last line. It returns nil without that key.
func newDokuKeys(clientID, secret, public string) (*dokuKeys, error) {
	if public == "" {
		return nil, nil
	}
	// With an empty secret, anyone could sign a webhook.
	if clientID == "" || secret == "" {
		return nil, errors.New("DOKU_PUBLIC_KEY also needs DOKU_CLIENT_ID and DOKU_SECRET_KEY")
	}
	der, err := base64.StdEncoding.DecodeString(public)
	if err != nil {
		return nil, errors.New("DOKU_PUBLIC_KEY is not base64")
	}
	parsed, err := x509.ParsePKIXPublicKey(der)
	if err != nil {
		return nil, errors.New("DOKU_PUBLIC_KEY is not a public key")
	}
	key, ok := parsed.(*rsa.PublicKey)
	if !ok {
		return nil, errors.New("DOKU_PUBLIC_KEY is not RSA")
	}
	return &dokuKeys{clientID, secret, key}, nil
}

// asked is true if DOKU signed a request for a token. An old request can be sent
// again, but a token is worth nothing without the secret.
// https://docs.doku.com/developers/get-started-with-doku-api/signature-component/snap/asymmetric-signature.md
func (k *dokuKeys) asked(h http.Header) bool {
	signature, err := base64.StdEncoding.DecodeString(h.Get("X-Signature"))
	sum := sha256.Sum256([]byte(k.clientID + "|" + h.Get("X-Timestamp")))
	return err == nil && h.Get("X-Client-Key") == k.clientID && rsa.VerifyPKCS1v15(k.public, crypto.SHA256, sum[:], signature) == nil
}

// token holds the time when it ends, so nothing has to be stored.
func (k *dokuKeys) token(ends int64) string {
	mac := hmac.New(sha256.New, []byte(k.secret))
	// The secret also signs our requests to DOKU, and none of them starts so.
	fmt.Fprintf(mac, "webhook token %d", ends)
	return strconv.FormatInt(ends, 10) + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func (k *dokuKeys) valid(token string, now time.Time) bool {
	text, _, _ := strings.Cut(token, ".")
	ends, err := strconv.ParseInt(text, 10, 64)
	return err == nil && hmac.Equal([]byte(k.token(ends)), []byte(token)) && now.Unix() < ends
}

// signed is true if the signature fits the whole body, the path and the token.
// https://docs.doku.com/developers/get-started-with-doku-api/signature-component/snap/symmetric-signature.md
func (k *dokuKeys) signed(path, token, timestamp, signature string, body []byte) bool {
	mac := hmac.New(sha512.New, []byte(k.secret))
	fmt.Fprintf(mac, "POST:%s:%s:%x:%s", path, token, sha256.Sum256(body), timestamp)
	return hmac.Equal([]byte(base64.StdEncoding.EncodeToString(mac.Sum(nil))), []byte(signature))
}

// dokuToken answers the request that DOKU sends before every webhook. Without an
// answer, DOKU sends no webhook at all.
func (s *receiver) dokuToken(w http.ResponseWriter, r *http.Request) {
	ctx, span := otel.Tracer("webhook-service").Start(r.Context(), r.Pattern)
	defer span.End()
	if !s.doku.asked(r.Header) {
		slog.WarnContext(ctx, "refused to give a token for webhooks", "provider", "DOKU")
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	fmt.Fprintf(w, `{"responseCode":"2007300","responseMessage":"Successful","accessToken":%q,"tokenType":"Bearer","expiresIn":%d}`,
		s.doku.token(time.Now().Add(dokuTokenLife).Unix()), int(dokuTokenLife.Seconds()))
}

// dokuWebhook answers 200 as soon as the webhook is stored. The signature covers
// the whole body, but the sandbox also signs that an unpaid payment is a success
// (E96). So the status is only for the log.
// https://docs.doku.com/developers/get-started-with-doku-api/notification/http-notification-sample-for-snap.md
func (s *receiver) dokuWebhook(w http.ResponseWriter, r *http.Request) {
	ctx, span := otel.Tracer("webhook-service").Start(r.Context(), r.Pattern)
	defer span.End()
	body, ok := read(ctx, w, r)
	if !ok {
		return
	}
	token, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !s.doku.signed(r.URL.Path, token, r.Header.Get("X-Timestamp"), r.Header.Get("X-Signature"), body) || !s.doku.valid(token, time.Now()) {
		slog.WarnContext(ctx, "refused a webhook with a wrong signature or token", "provider", "DOKU")
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	var in struct {
		// For a virtual account, which has no status because it is always paid.
		VAReferenceID   string `json:"trxId"`
		VATransactionID string `json:"paymentRequestId"`
		// For a wallet.
		ReferenceID   string `json:"originalPartnerReferenceNo"`
		TransactionID string `json:"originalExternalId"`
		Status        string `json:"latestTransactionStatus"`
		Info          struct {
			RefundReferenceID string `json:"partnerRefundNo"`
			RefundID          string `json:"refundNo"`
		} `json:"additionalInfo"`
	}
	if !parse(ctx, w, body, &in) {
		return
	}
	event := cmp.Or(in.Status, "paid")
	e := &providerv1.WebhookReceived{
		Provider: commonv1.Provider_PROVIDER_DOKU, Subject: providerv1.WebhookSubject_WEBHOOK_SUBJECT_PAYMENT,
		ReferenceId: cmp.Or(in.VAReferenceID, in.ReferenceID), ProviderTransactionId: cmp.Or(in.VATransactionID, in.TransactionID),
	}
	// The rest of it looks like the webhook of a payment (E52).
	if in.Info.RefundReferenceID != "" || in.Info.RefundID != "" {
		event = "refund " + event
		e.Subject, e.ReferenceId = providerv1.WebhookSubject_WEBHOOK_SUBJECT_REFUND, in.Info.RefundReferenceID
	}
	if s.keep(ctx, w, event, body, e) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"responseCode":"2000000","responseMessage":"Successful"}`)
	}
}
