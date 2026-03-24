# webhook-service

Menerima webhook dari Xendit, Midtrans, dan DOKU, memeriksa signature atau token, menyimpannya, lalu menerbitkan `provider.events.v1`.

Repository ini adalah bagian dari Payment Orchestration Gateway dan dipasang sebagai submodule di [payment-platform](https://github.com/shoelfikar/payment-platform), yang memuat cara menjalankan seluruh sistem.

> Service ini baru berisi kerangka. Yang sudah ada hanya `GET /healthz` di port 8080.

Nanti terhubung ke: Kafka.

```bash
make test
make lint
make vuln
docker build -t webhook-service .
```
