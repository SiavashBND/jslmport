# پلتفرم خدمات و تجارت ایران و افغانستان

Monorepo پلتفرم. MVP: کاربر در ایران ← خرید شارژ / بسته اینترنت برای شماره افغانستان ← پرداخت ← تأمین‌کننده ← تکمیل ← اعلان.

- راهنمای کامل و قوانین: [CLAUDE.md](CLAUDE.md)
- معماری و ADRها: [docs/architecture](docs/architecture/README.md)
- API و مدل خطا: [docs/api](docs/api/README.md) — قراردادها در [contracts/](contracts/)
- Database: [docs/database](docs/database/README.md)
- روند توسعه، CI و وضعیت: [docs/workflows](docs/workflows/README.md)

```bash
make up && make smoke
make help
```

| مسیر | محتوا |
|---|---|
| `services/` | سرویس‌ها (فعلاً `hello-service`، اسکلت فاز ۰) |
| `shared/go` | کتابخانه‌های فنی: logger، mask، apperr، middleware، otelx، idempotency، outbox، rabbitmq، httpclient، retry، money |
| `contracts/` | OpenAPI 3.1 همه سرویس‌های MVP + JSON Schema رویدادها |
| `infrastructure/` | docker-compose، Nginx، Prometheus/Grafana/Loki/Tempo، RabbitMQ |
| `scripts/` | smoke، ایزوله بودن DB، اعتبارسنجی رویدادها، seed |
