# ADR-0005: پشته Observability — OpenTelemetry، Prometheus، Loki، Tempo، Grafana

- وضعیت: پذیرفته‌شده
- تاریخ: 2026-12-06

## زمینه
CLAUDE.md برای MVP OpenTelemetry + Prometheus + Grafana + Loki را تعیین کرده و معیار پذیرش فاز ۰ «دیدن trace در Grafana» است. Grafana به یک backend برای ذخیره trace نیاز دارد.

## تصمیم
- **Traces:** سرویس‌ها با OTLP/HTTP مستقیم به **Grafana Tempo** (`tempo:4318`) می‌فرستند. propagation: W3C `traceparent` + baggage. Gateway هدر `traceparent` را عبور می‌دهد؛ رویدادها `trace_parent` را در envelope و header پیام حمل می‌کنند.
- **Metrics:** هر سرویس `GET /metrics` (Prometheus client) دارد؛ Prometheus آن‌ها را scrape می‌کند. Tempo از spanها متریک service-graph تولید و به Prometheus remote-write می‌کند.
- **Logs:** سرویس‌ها JSON روی stdout می‌نویسند (`ts, level, service, request_id, trace_id, correlation_id, user_id?, order_id?, msg`)؛ **Promtail** لاگ کانتینرها را از Docker می‌خواند و به **Loki** می‌فرستد. `trace_id` به‌صورت structured metadata ذخیره و در Grafana به Tempo لینک می‌شود (و برعکس: trace → logs).
- اطلاعات حساس در logger به‌صورت خودکار بر اساس نام فیلد mask می‌شود (`shared/go/mask`).
- OpenTelemetry Collector در MVP اضافه نمی‌شود (یک جزء کمتر)؛ اگر sampling پیشرفته یا چند backend لازم شد، بین سرویس‌ها و Tempo قرار می‌گیرد بدون تغییر کد (فقط endpoint).

## پیامدها
- + یک UI (Grafana) برای metrics/logs/traces با لینک دوطرفه.
- + `make smoke` معیار پذیرش فاز ۰ را خودکار بررسی می‌کند (trace در Tempo و از طریق datasource گرافانا، لاگ با همان trace_id در Loki).
- − Promtail به Docker socket دسترسی read-only دارد (فقط dev). در prod جمع‌آوری لاگ با agent پلتفرم استقرار انجام می‌شود.
