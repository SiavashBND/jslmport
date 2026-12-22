# Event contracts

All domain events are published on the **`platform.events`** topic exchange,
wrapped in the standard envelope ([`envelope.json`](envelope.json)), via the
transactional outbox. Consumers must be idempotent (`processed_events`).

* Routing key: `<service>.<event_in_snake_case>`.
* Each consumer queue has `<queue>.retry` (delayed redelivery, 3 attempts) and `<queue>.dlq`.
* `trace_parent` and `correlation_id` link the event to the originating request.
* Breaking payload changes get a new `event_version` and a new schema file (`*.v2.json`);
  producers publish both versions during migration.
* Financial events (`Payment*`, `Refund*`) carry a unique id, amount, currency and
  reference so that the Phase 2 ledger can be rebuilt by replaying them.

| Event | Producer | Routing key | Consumers | Schema |
|---|---|---|---|---|
| `UserRegistered` | identity-service | `identity.user_registered` | — (کد ورود را identity خودش می‌فرستد) | [`user_registered.v1.json`](user_registered.v1.json) |
| `OrderCreated` | order-service | `order.order_created` | — (future reporting) | [`order_created.v1.json`](order_created.v1.json) |
| `PaymentSucceeded` | payment-service | `payment.payment_succeeded` | order, notification | [`payment_succeeded.v1.json`](payment_succeeded.v1.json) |
| `PaymentFailed` | payment-service | `payment.payment_failed` | order, notification | [`payment_failed.v1.json`](payment_failed.v1.json) |
| `PaymentHeldForReview` | payment-service | `payment.payment_held_for_review` | order | [`payment_held_for_review.v1.json`](payment_held_for_review.v1.json) |
| `OrderProcessing` | order-service | `order.order_processing` | — (پیامک «پرداخت موفق» همین را می‌گوید) | [`order_processing.v1.json`](order_processing.v1.json) |
| `SupplierOrderCreated` | provider-engine | `provider.supplier_order_created` | order | [`supplier_order_created.v1.json`](supplier_order_created.v1.json) |
| `SupplierOrderSucceeded` | provider-engine | `provider.supplier_order_succeeded` | order | [`supplier_order_succeeded.v1.json`](supplier_order_succeeded.v1.json) |
| `SupplierOrderFailed` | provider-engine | `provider.supplier_order_failed` | order | [`supplier_order_failed.v1.json`](supplier_order_failed.v1.json) |
| `SupplierOrderUnderReview` | provider-engine | `provider.supplier_order_under_review` | order, notification (با تأخیر) | [`supplier_order_under_review.v1.json`](supplier_order_under_review.v1.json) |
| `OrderCompleted` | order-service | `order.order_completed` | notification | [`order_completed.v1.json`](order_completed.v1.json) |
| `RefundRequested` | order-service | `order.refund_requested` | payment, notification | [`refund_requested.v1.json`](refund_requested.v1.json) |
| `RefundCompleted` | payment-service | `payment.refund_completed` | order, notification | [`refund_completed.v1.json`](refund_completed.v1.json) |

Examples live in [`examples/`](examples/) and are validated in CI:

```bash
python3 scripts/validate_event_schemas.py
```
