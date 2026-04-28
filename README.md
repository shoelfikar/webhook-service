# webhook-service

Receives the webhooks of Xendit, Midtrans, and DOKU. The service checks the sender, stores the webhook, and publishes an event to the Kafka topic `provider.events.v1`. To run the whole system, start at [payment-platform](https://github.com/shoelfikar/payment-platform).

A webhook only starts a check. Its event tells `payment-service` which payment or refund to look at, without a status or an amount. `payment-service` reads both from the API of the provider.

## Endpoints

| Endpoint | How the service checks the sender |
|---|---|
| `POST /webhooks/xendit` | The header `x-callback-token` must be equal to `XENDIT_WEBHOOK_TOKEN` |
| `POST /webhooks/midtrans` | `signature_key` must be the SHA-512 of `order_id`, `status_code`, `gross_amount`, and `MIDTRANS_SIGNATURE_KEY` |
| `POST /webhooks/doku` | `X-Signature` must be the HMAC-SHA512 of the path, the token, the body, and the time, with `DOKU_SECRET_KEY` |
| `POST /webhooks/doku/token` | `X-Signature` must be an RSA signature that fits `DOKU_PUBLIC_KEY` |

Every endpoint answers in the same way:

| Status | Reason |
|---|---|
| 200 | The webhook is stored, or it was already stored |
| 400 | The body is not the JSON that the service expects |
| 401 | The token or the signature is missing or wrong. The service does not store the webhook |
| 413 | The body is larger than 1 MiB |
| 503 | The database is not available. The provider sends the webhook again |

The service writes the webhook and its event in one transaction. If Kafka is down, the event stays in the database until Kafka is back.

## Xendit

Xendit does not sign the body of a webhook. The token proves only who sent it, so the event has only the `reference_id`.

## Midtrans

The signature of Midtrans does not protect the status or the ID of the transaction. The service uses them only to choose what `payment-service` asks the Midtrans API.

A webhook with the status `pending` is stored without an event, because the answer to the create request already told more.

## DOKU

DOKU asks for a token before each webhook. If the **Token URL** in the DOKU dashboard is empty, DOKU sends no webhook at all. Set it to `/webhooks/doku/token` at your public address.

- A token is valid for 15 minutes.
- The signature covers the path. A proxy in front of this service must not change the path.
- A webhook with `partnerRefundNo` or `refundNo` is about a refund. The rest of it looks like the webhook of a payment.
- The status in the webhook goes only to the log. The DOKU sandbox also reports success for payments that nobody paid.

The webhooks for virtual accounts, DANA, and ShopeePay were received from the sandbox. DOKU sent none for OVO in our tests.

## Configuration

| Variable | Content |
|---|---|
| `XENDIT_WEBHOOK_TOKEN` | The webhook verification token from the Xendit dashboard. The service does not start without it |
| `MIDTRANS_SIGNATURE_KEY` | The signature key from the Midtrans dashboard. Without it, the Midtrans endpoint answers 404 |
| `DOKU_PUBLIC_KEY` | The public key of DOKU from its dashboard, as one line of base64. Without it, both DOKU endpoints answer 404 |
| `DOKU_CLIENT_ID`, `DOKU_SECRET_KEY` | The credentials from the DOKU dashboard. The service needs them when `DOKU_PUBLIC_KEY` is set |
| `KAFKA_BROKERS` | The address of Kafka, such as `kafka:9092` |
| `DATABASE_URL` | The address of the database `payment_webhook`, with the user of the same name |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | The receiver of the traces, such as `http://jaeger:4317`. If it is empty, no trace is sent |

The service applies new files in `migrations/` when it starts. `make databases` in payment-platform creates the database and the user.

## Develop

Some tests start Postgres in a container. Without Docker, those tests are skipped.

```bash
make test
make lint
make vuln
docker build -t webhook-service .
```
