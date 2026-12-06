// Package shared holds small, technical-only Go libraries shared by the
// platform services: logging, tracing, HTTP middleware, the error model,
// idempotency, transactional outbox, RabbitMQ consumer/publisher and an HTTP
// client with retries.
//
// Rule: NO business logic lives here. Anything domain specific belongs to the
// service that owns it.
package shared
