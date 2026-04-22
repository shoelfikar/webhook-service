# webhook-service

Menerima webhook dari Xendit, Midtrans, dan DOKU, memeriksa signature atau token, menyimpannya, lalu menerbitkan `provider.events.v1`.

Repository ini adalah bagian dari Payment Orchestration Gateway dan dipasang sebagai submodule di [payment-platform](https://github.com/shoelfikar/payment-platform), yang memuat cara menjalankan seluruh sistem.

> Service ini sedang dibangun. Yang sudah ada adalah webhook Xendit, webhook pembayaran Midtrans, dan webhook DOKU untuk VA, DANA, dan ShopeePay.

`POST /webhooks/xendit` memeriksa header `x-callback-token`, menyimpan isi webhook apa adanya, lalu mengirim event ke topik Kafka `provider.events.v1`. Webhook dan event-nya disimpan dalam satu transaksi, jadi event tetap terkirim walaupun Kafka sedang mati.

Event itu hanya memuat `reference_id`, tanpa status dan jumlah. Xendit tidak menandatangani isi webhook, sehingga `payment-service` mengambil status dan jumlahnya dari API Xendit.

`POST /webhooks/midtrans` memeriksa `signature_key`, yaitu SHA-512 dari `order_id`, `status_code`, `gross_amount`, dan `MIDTRANS_SIGNATURE_KEY`. Status dan ID transaksi tidak ikut dilindungi, jadi keduanya hanya dipakai untuk menentukan apa yang ditanyakan ke API Midtrans. ID transaksi ikut dikirim di event, karena satu `order_id` bisa punya beberapa transaksi dan pencarian lewat `order_id` hanya memberi yang terakhir. Webhook `pending` disimpan tanpa event. Tanpa `MIDTRANS_SIGNATURE_KEY`, alamat ini dijawab 404.

`POST /webhooks/doku` memeriksa signature [HMAC-SHA512](https://docs.doku.com/developers/get-started-with-doku-api/signature-component/snap/symmetric-signature.md) atas path, token, seluruh isi, dan waktu, dengan `DOKU_SECRET_KEY`. Path-nya harus sama dengan alamat yang ditulis di dashboard DOKU, jadi proxy tidak boleh mengubahnya. Webhook yang memuat `partnerRefundNo` atau `refundNo` diperlakukan sebagai refund, walaupun isinya selebihnya sama dengan webhook lunas. Status di dalamnya hanya dicatat di log, karena sandbox DOKU juga mengirim `00` untuk pembayaran yang tidak dibayar.

`POST /webhooks/doku/token` adalah Token URL di dashboard DOKU. DOKU meminta token di sini sebelum tiap webhook, dan tidak mengirim webhook jika alamatnya kosong. Permintaannya diperiksa dengan `DOKU_CLIENT_ID` dan `DOKU_PUBLIC_KEY`, yaitu DOKU Public Key dari dashboard dalam satu baris base64. Token berlaku 15 menit dan memuat waktu habisnya sendiri, jadi tidak disimpan di database. Tanpa `DOKU_PUBLIC_KEY`, kedua alamat DOKU dijawab 404. Jika kunci itu diisi, `DOKU_CLIENT_ID` dan `DOKU_SECRET_KEY` juga wajib.

| Keadaan | Jawaban |
|---|---|
| Tersimpan, atau sudah pernah diterima | 200 |
| Token atau signature salah atau tidak ada | 401, dan tidak disimpan |
| Isi bukan JSON yang dikenal | 400 |
| Isi lebih dari 1 MB | 413 |
| Database tidak tersedia | 503, supaya provider mengirim ulang |

`XENDIT_WEBHOOK_TOKEN` adalah token dari dashboard Xendit, dan service tidak mulai tanpa token itu. `KAFKA_BROKERS` adalah alamat Kafka, misalnya `kafka:9092`.

`DATABASE_URL` harus menunjuk ke database `payment_webhook` dengan user bernama sama. Saat mulai, service menjalankan berkas baru di `migrations/`. Database dan user-nya dibuat oleh `make databases` di payment-platform.

`OTEL_EXPORTER_OTLP_ENDPOINT` adalah alamat penerima trace, misalnya `http://jaeger:4317`. Jika kosong, trace tidak dikirim, tetapi log tetap memuat `trace_id`.

Uji penyimpanan memakai Postgres di container, dan dilewati jika Docker tidak ada.

```bash
make test
make lint
make vuln
docker build -t webhook-service .
```
