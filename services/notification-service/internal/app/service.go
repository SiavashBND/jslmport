// Package app queues notifications from events and sends them.
//
// The consumer only records that a message is due (in the same transaction
// as processed_events). A separate sender picks due rows, asks order-service
// whether the message is still true, asks identity-service where and in
// which language to send it, renders it and hands it to the SMS provider.
// A failure anywhere after the queueing never loses the message: it is
// retried with backoff, and given up only after MaxAttempts (with an alert).
package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"github.com/siavashbnd/jslmport/services/notification-service/internal/domain"
	"github.com/siavashbnd/jslmport/services/notification-service/internal/templates"
	"github.com/siavashbnd/jslmport/shared/go/apperr"
	"github.com/siavashbnd/jslmport/shared/go/events"
	"github.com/siavashbnd/jslmport/shared/go/mask"
	"github.com/siavashbnd/jslmport/shared/go/money"
	"github.com/siavashbnd/jslmport/shared/go/reqctx"
)

// ErrForeignEvent: an event this service must not act on (wrong producer,
// unknown type, missing order). The consumer dead-letters it.
var ErrForeignEvent = errors.New("foreign event")

// Repository stores notifications. Enqueue joins the consumer's transaction
// (carried by ctx).
type Repository interface {
	// Enqueue inserts n; false when one already exists for the event or for
	// the same order and template.
	Enqueue(ctx context.Context, n domain.Notification) (bool, error)
	// WithDue locks the next due notification and calls fn with it; the
	// changes fn makes are saved in the same transaction. false: none due.
	WithDue(ctx context.Context, now time.Time, fn func(n *domain.Notification) error) (bool, error)
	List(ctx context.Context, f ListFilter) ([]domain.Notification, string, error)
	Backlog(ctx context.Context, now time.Time) (pending int, oldestDue time.Duration, err error)
}

type ListFilter struct {
	UserID  *uuid.UUID
	OrderID *uuid.UUID
	Cursor  string
	Limit   int
}

// Orders reads an order from order-service (scope orders:read).
type Orders interface {
	Get(ctx context.Context, id uuid.UUID) (domain.Order, error)
}

// Contacts reads a user's number and language from identity-service.
type Contacts interface {
	Contact(ctx context.Context, userID uuid.UUID) (domain.Contact, error)
}

// SMS is a text message to send. Ref is the notification id: a provider
// that supports it drops a second message with the same ref.
type SMS struct {
	To   string
	Text string
	Ref  string
}

// SMSSender sends SMS. ErrPermanent (wrapped) means retrying cannot help.
type SMSSender interface {
	Send(ctx context.Context, m SMS) (providerRef string, err error)
}

// ErrPermanent marks a send that will never succeed (invalid number…).
var ErrPermanent = errors.New("permanent SMS failure")

type Service struct {
	Repo      Repository
	Orders    Orders
	Contacts  Contacts
	Sender    SMSSender
	Templates templates.Set
	Log       *slog.Logger
	Now       func() time.Time

	SupportPhone string
	// SMSLanguages: languages SMS is sent in (default only en).
	SMSLanguages     []string
	UnderReviewDelay time.Duration // default 10 minutes
	MaxAttempts      int           // default 8
	MaxAge           time.Duration // older than this when due: skipped (default 24h)
}

var (
	notificationsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "notifications_total", Help: "Notifications by template and result (queued, duplicate, sent, skipped, retry, failed).",
	}, []string{"template", "result"})
	skippedTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "notifications_skipped_total", Help: "Notifications not sent, by template and reason.",
	}, []string{"template", "reason"})
	smsParts = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "notification_sms_parts_total", Help: "SMS parts sent, by template and language (billing).",
	}, []string{"template", "language"})
	criticalTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "notification_critical_total", Help: "Messages refused because order and event disagree (user or amount).",
	}, []string{"kind"})
	pendingGauge = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "notification_pending", Help: "Notifications waiting to be sent (including those not yet due).",
	})
	oldestDueGauge = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "notification_oldest_due_seconds", Help: "How long the oldest due notification has been waiting.",
	})
)

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

func (s *Service) maxAttempts() int {
	if s.MaxAttempts > 0 {
		return s.MaxAttempts
	}
	return 8
}

// eventPayload holds the fields any of the triggering events may carry.
type eventPayload struct {
	OrderID uuid.UUID    `json:"order_id"`
	UserID  *uuid.UUID   `json:"user_id"`
	Amount  *money.Money `json:"amount"`
}

// HandleEvent queues the notification an event calls for.
func (s *Service) HandleEvent(ctx context.Context, env events.Envelope) error {
	tr, ok := domain.Triggers[env.EventType]
	if !ok {
		return fmt.Errorf("%w: %s is not a notification trigger", ErrForeignEvent, env.EventType)
	}
	if env.Producer != tr.Producer {
		return fmt.Errorf("%w: %s from %q, expected %q", ErrForeignEvent, env.EventType, env.Producer, tr.Producer)
	}
	var p eventPayload
	if err := json.Unmarshal(env.Payload, &p); err != nil {
		return fmt.Errorf("%w: payload: %w", ErrForeignEvent, err)
	}
	if p.OrderID == uuid.Nil {
		return fmt.Errorf("%w: %s without order_id", ErrForeignEvent, env.EventType)
	}
	now := s.now()
	due := now
	if tr.Delayed {
		delay := s.UnderReviewDelay
		if delay <= 0 {
			delay = 10 * time.Minute
		}
		due = env.OccurredAt.UTC().Add(delay)
	}
	n := domain.Notification{
		ID: uuid.Must(uuid.NewV7()), EventID: env.EventID, EventType: env.EventType, OrderID: p.OrderID, UserID: p.UserID,
		Channel: domain.ChannelSMS, Template: tr.Template, Amount: p.Amount, CorrelationID: env.CorrelationID,
		Status: domain.StatusPending, SendAfter: due, NextAttemptAt: due, CreatedAt: now, UpdatedAt: now,
	}
	created, err := s.Repo.Enqueue(ctx, n)
	if err != nil {
		return err
	}
	result := "queued"
	if !created {
		result = "duplicate"
	}
	notificationsTotal.WithLabelValues(string(tr.Template), result).Inc()
	s.Log.InfoContext(reqctx.WithOrderID(ctx, p.OrderID.String()), "notification "+result,
		"template", tr.Template, "event_type", env.EventType, "send_after", due)
	return nil
}

// SendDue sends up to limit due notifications; it returns how many it handled.
func (s *Service) SendDue(ctx context.Context, limit int) (int, error) {
	done := 0
	for done < limit {
		found, err := s.Repo.WithDue(ctx, s.now(), func(n *domain.Notification) error {
			s.process(ctx, n)
			return nil
		})
		if err != nil {
			return done, err
		}
		if !found {
			break
		}
		done++
	}
	return done, nil
}

// process decides, renders and sends one notification, updating n.
func (s *Service) process(ctx context.Context, n *domain.Notification) {
	now := s.now()
	ctx = reqctx.WithOrderID(ctx, n.OrderID.String())
	if n.CorrelationID != "" {
		ctx = reqctx.WithCorrelationID(ctx, n.CorrelationID)
	}
	n.UpdatedAt = now
	maxAge := s.MaxAge
	if maxAge <= 0 {
		maxAge = 24 * time.Hour
	}
	if now.Sub(n.SendAfter) > maxAge {
		s.skip(ctx, n, domain.SkipTooLate)
		return
	}
	o, err := s.Orders.Get(ctx, n.OrderID)
	if err != nil {
		s.retry(ctx, n, "order-service", err)
		return
	}
	if reason := domain.Decide(*n, o); reason != "" {
		if reason == domain.SkipWrongUser || reason == domain.SkipAmountDiffers {
			criticalTotal.WithLabelValues(reason).Inc()
			s.Log.ErrorContext(ctx, "notification refused: event and order disagree", "template", n.Template, "reason", reason)
		}
		s.skip(ctx, n, reason)
		return
	}
	c, err := s.Contacts.Contact(ctx, o.UserID)
	if err != nil {
		s.retry(ctx, n, "identity-service", err)
		return
	}
	switch {
	case c.UserID != o.UserID:
		criticalTotal.WithLabelValues(domain.SkipWrongUser).Inc()
		s.skip(ctx, n, domain.SkipWrongUser)
		return
	case c.Status != "active":
		s.skip(ctx, n, domain.SkipUserInactive)
		return
	case !c.SMSEnabled:
		s.skip(ctx, n, domain.SkipOptedOut)
		return
	}
	lang := domain.SMSLanguage(c.Language, s.SMSLanguages)
	text, err := s.render(*n, o, lang)
	if err != nil {
		s.fail(ctx, n, err)
		return
	}
	ref, err := s.Sender.Send(ctx, SMS{To: c.Phone, Text: text, Ref: n.ID.String()})
	if err != nil {
		if errors.Is(err, ErrPermanent) {
			s.fail(ctx, n, err)
			return
		}
		s.retry(ctx, n, "sms", err)
		return
	}
	n.Attempts++
	n.Status, n.Language, n.Parts, n.ProviderRef, n.LastError = domain.StatusSent, lang, domain.Parts(text), ref, ""
	n.SentAt = &now
	notificationsTotal.WithLabelValues(string(n.Template), "sent").Inc()
	smsParts.WithLabelValues(string(n.Template), lang).Add(float64(n.Parts))
	s.Log.InfoContext(ctx, "sms sent", "template", n.Template, "language", lang, "parts", n.Parts,
		"to", mask.Phone(c.Phone), "attempt", n.Attempts)
}

func (s *Service) render(n domain.Notification, o domain.Order, lang string) (string, error) {
	tpl, ok := s.Templates.Text(n.Template, lang)
	if !ok {
		return "", fmt.Errorf("%w: no %s text for %s", domain.ErrRender, lang, n.Template)
	}
	vars, err := domain.Vars(n, o, lang, s.SupportPhone, s.Templates.Currency)
	if err != nil {
		return "", err
	}
	return domain.Render(tpl, vars)
}

func (s *Service) skip(ctx context.Context, n *domain.Notification, reason string) {
	n.Status, n.SkipReason = domain.StatusSkipped, reason
	notificationsTotal.WithLabelValues(string(n.Template), "skipped").Inc()
	skippedTotal.WithLabelValues(string(n.Template), reason).Inc()
	s.Log.InfoContext(ctx, "notification skipped", "template", n.Template, "reason", reason)
}

func (s *Service) fail(ctx context.Context, n *domain.Notification, err error) {
	n.Attempts++
	n.Status, n.LastError = domain.StatusFailed, truncate(err.Error())
	notificationsTotal.WithLabelValues(string(n.Template), "failed").Inc()
	s.Log.ErrorContext(ctx, "notification failed", "template", n.Template, "attempts", n.Attempts, "error", n.LastError)
}

// retry schedules another attempt, or gives up after MaxAttempts. A 404
// from order-service is not transient: the order does not exist.
func (s *Service) retry(ctx context.Context, n *domain.Notification, peer string, err error) {
	if ae := apperr.From(err); ae.Status == http.StatusNotFound {
		s.fail(ctx, n, fmt.Errorf("%s: %w", peer, err))
		return
	}
	if n.Attempts+1 >= s.maxAttempts() {
		s.fail(ctx, n, fmt.Errorf("%s: %w", peer, err))
		return
	}
	n.Attempts++
	n.LastError = truncate(peer + ": " + err.Error())
	n.NextAttemptAt = s.now().Add(domain.Backoff(n.Attempts))
	notificationsTotal.WithLabelValues(string(n.Template), "retry").Inc()
	s.Log.WarnContext(ctx, "notification will be retried", "template", n.Template, "attempt", n.Attempts,
		"next_attempt_at", n.NextAttemptAt, "error", n.LastError)
}

func truncate(s string) string {
	if r := []rune(s); len(r) > 500 {
		return string(r[:500])
	}
	return s
}

// RunSender sends due notifications every interval until ctx ends.
func (s *Service) RunSender(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		if _, err := s.SendDue(ctx, 50); err != nil && ctx.Err() == nil {
			s.Log.ErrorContext(ctx, "sender", "error", err)
		}
		if pending, oldest, err := s.Repo.Backlog(ctx, s.now()); err == nil {
			pendingGauge.Set(float64(pending))
			oldestDueGauge.Set(oldest.Seconds())
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// List serves the admin panel (read-only).
func (s *Service) List(ctx context.Context, f ListFilter) ([]domain.Notification, string, error) {
	if f.Limit <= 0 || f.Limit > 100 {
		f.Limit = 50
	}
	return s.Repo.List(ctx, f)
}
