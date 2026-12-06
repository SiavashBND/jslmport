// Package rabbitmq provides the confirmed publisher used by the outbox relay,
// queue topology (main queue + delayed retry queue + DLQ) and an idempotent
// consumer backed by the processed_events table.
package rabbitmq

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"

	"github.com/siavashbnd/jslmport/shared/go/events"
	"github.com/siavashbnd/jslmport/shared/go/outbox"
)

// Conn is a lazily (re)connecting AMQP connection.
type Conn struct {
	URL  string
	mu   sync.Mutex
	conn *amqp.Connection
}

func NewConn(url string) *Conn { return &Conn{URL: url} }

// Get returns a live connection, dialing when needed.
func (c *Conn) Get() (*amqp.Connection, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.conn != nil && !c.conn.IsClosed() {
		return c.conn, nil
	}
	conn, err := amqp.DialConfig(c.URL, amqp.Config{Heartbeat: 10 * time.Second, Properties: amqp.Table{"connection_name": "platform"}})
	if err != nil {
		return nil, err
	}
	c.conn = conn
	return conn, nil
}

// Ping is a readiness check.
func (c *Conn) Ping(context.Context) error {
	conn, err := c.Get()
	if err != nil {
		return err
	}
	ch, err := conn.Channel()
	if err != nil {
		return err
	}
	return ch.Close()
}

func (c *Conn) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.conn != nil {
		return c.conn.Close()
	}
	return nil
}

// DeclareExchange declares the durable platform.events topic exchange.
func DeclareExchange(ch *amqp.Channel) error {
	return ch.ExchangeDeclare(events.Exchange, "topic", true, false, false, false, nil)
}

// QueueSpec describes a consumer queue and its bindings.
type QueueSpec struct {
	Name        string
	RoutingKeys []string      // bindings on platform.events
	RetryDelay  time.Duration // delay before a failed message is redelivered; default 10s
}

// DeclareQueue declares <name>, <name>.retry (TTL, dead-letters back to
// <name>) and <name>.dlq, and binds <name> to the routing keys.
func DeclareQueue(ch *amqp.Channel, s QueueSpec) error {
	if s.RetryDelay == 0 {
		s.RetryDelay = 10 * time.Second
	}
	if err := DeclareExchange(ch); err != nil {
		return err
	}
	if _, err := ch.QueueDeclare(s.Name, true, false, false, false, amqp.Table{"x-queue-type": "quorum"}); err != nil {
		return fmt.Errorf("declare %s: %w", s.Name, err)
	}
	if _, err := ch.QueueDeclare(s.Name+".retry", true, false, false, false, amqp.Table{
		"x-queue-type":              "quorum",
		"x-message-ttl":             s.RetryDelay.Milliseconds(),
		"x-dead-letter-exchange":    "",
		"x-dead-letter-routing-key": s.Name,
	}); err != nil {
		return fmt.Errorf("declare %s.retry: %w", s.Name, err)
	}
	if _, err := ch.QueueDeclare(s.Name+".dlq", true, false, false, false, amqp.Table{"x-queue-type": "quorum"}); err != nil {
		return fmt.Errorf("declare %s.dlq: %w", s.Name, err)
	}
	for _, rk := range s.RoutingKeys {
		if err := ch.QueueBind(s.Name, rk, events.Exchange, false, nil); err != nil {
			return fmt.Errorf("bind %s to %s: %w", s.Name, rk, err)
		}
	}
	return nil
}

// Publisher publishes to platform.events with publisher confirms.
type Publisher struct {
	Conn    *Conn
	Timeout time.Duration // confirm timeout; default 5s

	mu sync.Mutex
	ch *amqp.Channel
}

var _ outbox.Publisher = (*Publisher)(nil)

func (p *Publisher) channel() (*amqp.Channel, error) {
	if p.ch != nil && !p.ch.IsClosed() {
		return p.ch, nil
	}
	conn, err := p.Conn.Get()
	if err != nil {
		return nil, err
	}
	ch, err := conn.Channel()
	if err != nil {
		return nil, err
	}
	if err := ch.Confirm(false); err != nil {
		_ = ch.Close()
		return nil, err
	}
	if err := DeclareExchange(ch); err != nil {
		_ = ch.Close()
		return nil, err
	}
	p.ch = ch
	return ch, nil
}

// Publish sends a persistent message and waits for the broker's confirm.
func (p *Publisher) Publish(ctx context.Context, m outbox.Message) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	timeout := p.Timeout
	if timeout == 0 {
		timeout = 5 * time.Second
	}
	ch, err := p.channel()
	if err != nil {
		return err
	}
	headers := amqp.Table{}
	if m.TraceParent != "" {
		headers["traceparent"] = m.TraceParent
	}
	pctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	conf, err := ch.PublishWithDeferredConfirmWithContext(pctx, events.Exchange, m.RoutingKey, true, false, amqp.Publishing{
		ContentType:  "application/json",
		DeliveryMode: amqp.Persistent,
		MessageId:    m.ID,
		Type:         m.EventType,
		Timestamp:    time.Now().UTC(),
		Headers:      headers,
		Body:         m.Body,
	})
	if err != nil {
		p.ch = nil
		return err
	}
	ok, err := conf.WaitContext(pctx)
	if err != nil {
		p.ch = nil
		return err
	}
	if !ok {
		return errors.New("rabbitmq: message nacked by broker")
	}
	return nil
}
