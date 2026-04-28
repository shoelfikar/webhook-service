package main

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	dokuSecret = "the-right-secret"
	dokuTime   = "2026-12-27T19:44:53+07:00"
)

// dokuKey is the private key of DOKU. It is made once, because that is slow.
var dokuKey = sync.OnceValue(func() *rsa.PrivateKey {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err)
	}
	return key
})

func publicKey(key any) string {
	der, err := x509.MarshalPKIXPublicKey(key)
	if err != nil {
		panic(err)
	}
	return base64.StdEncoding.EncodeToString(der)
}

func testDoku(t *testing.T) *dokuKeys {
	k, err := newDokuKeys("client", dokuSecret, publicKey(&dokuKey().PublicKey))
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// These have the shape of real ones from the DOKU sandbox.
func dokuVA(reference, transaction string) string {
	return `{"partnerServiceId":"   19008","customerNo":"90000211738","virtualAccountNo":"   1900890000211738","virtualAccountName":"Payment Gateway","trxId":"` + reference +
		`","paymentRequestId":"` + transaction + `","paidAmount":{"value":"10000.00","currency":"IDR"},"totalAmount":{"value":"10000.00","currency":"IDR"},"trxDateTime":"2026-12-27T19:44:14+07:00","additionalInfo":{"channel":"VIRTUAL_ACCOUNT_BCA"}}`
}

func dokuWallet(reference, transaction, status, more string) string {
	return `{"originalPartnerReferenceNo":"` + reference + `","originalReferenceNo":"doku-1","originalExternalId":"` + transaction + `","latestTransactionStatus":"` + status +
		`","transactionStatusDesc":"Success","amount":{"value":"10000.00","currency":"IDR"},"additionalInfo":{"accountType":"WALLET","channel":"EMONEY_DANA_SNAP",` + more + `"paymentType":"SALE"}}`
}

// dokuSign makes the headers of a webhook without the code of the service.
func dokuSign(path, token, body string) map[string]string {
	sum := sha256.Sum256([]byte(body))
	mac := hmac.New(sha512.New, []byte(dokuSecret))
	mac.Write([]byte("POST:" + path + ":" + token + ":" + hex.EncodeToString(sum[:]) + ":" + dokuTime))
	return map[string]string{"Authorization": "Bearer " + token, "X-TIMESTAMP": dokuTime, "X-SIGNATURE": base64.StdEncoding.EncodeToString(mac.Sum(nil))}
}

func dokuAsk(key *rsa.PrivateKey) map[string]string {
	sum := sha256.Sum256([]byte("client|" + dokuTime))
	signature, err := rsa.SignPKCS1v15(nil, key, crypto.SHA256, sum[:])
	if err != nil {
		panic(err)
	}
	return map[string]string{"X-CLIENT-KEY": "client", "X-TIMESTAMP": dokuTime, "X-SIGNATURE": base64.StdEncoding.EncodeToString(signature)}
}

func send(t *testing.T, url, body string, headers map[string]string) (int, string) {
	t.Helper()
	r, err := http.NewRequestWithContext(t.Context(), http.MethodPost, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	for name, value := range headers {
		r.Header.Set(name, value)
	}
	res, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Error(err)
		return 0, ""
	}
	defer res.Body.Close()
	answer, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(answer)
}

// getToken asks for a token as DOKU does.
func getToken(t *testing.T, base string) string {
	t.Helper()
	code, body := send(t, base+"/webhooks/doku/token", `{"grantType":"client_credentials"}`, dokuAsk(dokuKey()))
	var got struct {
		ResponseCode, AccessToken, TokenType string
		ExpiresIn                            int
	}
	if err := json.Unmarshal([]byte(body), &got); err != nil || code != 200 || got.ResponseCode != "2007300" || got.TokenType != "Bearer" || got.ExpiresIn != 900 || got.AccessToken == "" {
		t.Fatalf("got %d %s, %v", code, body, err)
	}
	return got.AccessToken
}

// noDatabase answers 503 to everything that passes its check.
func noDatabase(t *testing.T) string {
	pool, err := pgxpool.New(t.Context(), "postgres://u:hidden@127.0.0.1:1/db?sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return strings.TrimSuffix(start(t, pool), "/webhooks/xendit")
}

func TestDokuKeys(t *testing.T) {
	good := publicKey(&dokuKey().PublicKey)
	other, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	for name, tt := range map[string]struct {
		id, secret, public string
		want               string // in the error
	}{
		"no client ID": {"", "topsecret", good, "DOKU_CLIENT_ID"},
		"no secret":    {"client", "", good, "DOKU_SECRET_KEY"},
		"not base64":   {"client", "topsecret", "topsecret!", "not base64"},
		"not a key":    {"client", "topsecret", "AAAA", "not a public key"},
		"another kind": {"client", "topsecret", publicKey(&other.PublicKey), "not RSA"},
	} {
		if k, err := newDokuKeys(tt.id, tt.secret, tt.public); k != nil || err == nil || !strings.Contains(err.Error(), tt.want) || strings.Contains(err.Error(), "topsecret") {
			t.Errorf("%s: got %v, %v", name, k, err)
		}
	}
	// Without the key of DOKU there is no address, and the other providers work.
	k, err := newDokuKeys("client", "topsecret", "")
	if k != nil || err != nil {
		t.Fatalf("got %v, %v", k, err)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = serve(t.Context(), l, &receiver{xenditToken: token, doku: k}) }()
	for path, want := range map[string]int{"/webhooks/doku": 404, "/webhooks/doku/token": 404, "/webhooks/xendit": 401} {
		if code, _ := send(t, "http://"+l.Addr().String()+path, `{}`, nil); code != want {
			t.Errorf("%s: got %d", path, code)
		}
	}
}

func TestDokuToken(t *testing.T) {
	url := noDatabase(t) + "/webhooks/doku/token"
	stranger, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	change := func(name, value string) map[string]string {
		h := dokuAsk(dokuKey())
		h[name] = value
		return h
	}
	for name, h := range map[string]map[string]string{
		"nothing":          nil,
		"another key":      dokuAsk(stranger),
		"another client":   change("X-CLIENT-KEY", "other"),
		"another time":     change("X-TIMESTAMP", "2026-12-27T19:44:54+07:00"),
		"no signature":     change("X-SIGNATURE", ""),
		"a bad signature":  change("X-SIGNATURE", "!"),
		"one of a webhook": change("X-SIGNATURE", dokuSign("/webhooks/doku/token", "", "")["X-SIGNATURE"]),
	} {
		if code, body := send(t, url, `{"grantType":"client_credentials"}`, h); code != 401 || body != "" {
			t.Errorf("%s: got %d %s", name, code, body)
		}
	}
}

func TestDokuSignature(t *testing.T) {
	base := noDatabase(t)
	url := base + "/webhooks/doku"
	access := getToken(t, base)
	body := dokuWallet("ref", "key1", "00", "")
	if code, answer := send(t, url, body, dokuSign("/webhooks/doku", access, body)); code != 503 || answer != "" { // E41
		t.Fatalf("the right one: got %d %s", code, answer)
	}

	k := testDoku(t)
	now := time.Now().Unix()
	text, mac, _ := strings.Cut(access, ".")
	for name, wrong := range map[string]string{
		"no token":           "",
		"another token":      "the-wrong-token",
		"no signature in it": text + ".",
		"only a time":        text,
		"a later end":        k.token(now + 3600)[:len(text)] + "." + mac,
		"the same time":      "+" + access,
		"an ended token":     k.token(now - 1),
		"a token of another": (&dokuKeys{secret: "other"}).token(now + 900),
	} {
		// DOKU signs with the token that it sends, so the signature is right.
		if code, _ := send(t, url, body, dokuSign("/webhooks/doku", wrong, body)); code != 401 {
			t.Errorf("%s: got %d", name, code)
		}
	}
	if k.valid(k.token(now), time.Unix(now, 0)) || !k.valid(k.token(now+1), time.Unix(now, 0)) {
		t.Error("a token must end on time")
	}

	good := dokuSign("/webhooks/doku", access, body)
	for i := range body {
		changed := []byte(body)
		changed[i] ^= 1
		if code, _ := send(t, url, string(changed), good); code != 401 {
			t.Fatalf("byte %d: got %d", i, code)
		}
	}
	change := func(name, value string) map[string]string {
		h := dokuSign("/webhooks/doku", access, body)
		h[name] = value
		return h
	}
	for name, h := range map[string]map[string]string{
		"nothing":        nil,
		"another path":   dokuSign("/webhooks/doku/token", access, body),
		"another time":   change("X-TIMESTAMP", "2026-12-27T19:44:54+07:00"),
		"no time":        change("X-TIMESTAMP", ""),
		"no signature":   change("X-SIGNATURE", ""),
		"token removed":  change("Authorization", ""),
		"token changed":  change("Authorization", "Bearer "+k.token(now+800)),
		"part of it":     change("X-SIGNATURE", good["X-SIGNATURE"][:40]),
		"more than that": change("X-SIGNATURE", good["X-SIGNATURE"]+"="),
	} {
		if code, _ := send(t, url, body, h); code != 401 {
			t.Errorf("%s: got %d", name, code)
		}
	}
	// Only a signed body is read.
	if code, _ := send(t, url, `{"trxId":`, dokuSign("/webhooks/doku", access, `{"trxId":`)); code != 400 {
		t.Errorf("broken JSON: got %d", code)
	}
	if code, _ := send(t, url, strings.Repeat(" ", maxBody+1), good); code != 413 {
		t.Errorf("a large body: got %d", code)
	}
}
