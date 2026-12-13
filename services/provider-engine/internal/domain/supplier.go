// Package domain holds supplier orders, the requests sent to suppliers and
// the rules that keep a top-up from ever being sent twice (ADR-0012). It has
// no database, HTTP or supplier dependencies.
package domain

import (
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/siavashbnd/jslmport/shared/go/money"
)

// RequestStatus is the state of one request to one supplier.
type RequestStatus string

const (
	// Pending: recorded, not handed to the supplier yet.
	RequestPending RequestStatus = "pending"
	// Sent: marked before the call. If the answer never arrives (crash,
	// timeout) the request may or may not have been executed.
	RequestSent RequestStatus = "sent"
	// Processing: the supplier accepted it and will finish later.
	RequestProcessing RequestStatus = "processing"
	// Unknown: we cannot tell whether it was executed. Only a definitive
	// status answer from the supplier ends this; nothing is re-sent or
	// refunded meanwhile.
	RequestUnknown RequestStatus = "unknown"
	// NeedsReview: the supplier reports a top-up that does not match what was
	// ordered (for example another amount). A person decides.
	RequestNeedsReview RequestStatus = "needs_review"
	RequestSucceeded   RequestStatus = "succeeded"
	// Failed: definitively not executed (the supplier said so, or the
	// request provably never left this service).
	RequestFailed RequestStatus = "failed"
)

var requestTransitions = map[RequestStatus][]RequestStatus{
	RequestPending:    {RequestSent, RequestFailed},
	RequestSent:       {RequestProcessing, RequestUnknown, RequestSucceeded, RequestFailed, RequestNeedsReview},
	RequestProcessing: {RequestProcessing, RequestUnknown, RequestSucceeded, RequestFailed, RequestNeedsReview},
	RequestUnknown:    {RequestProcessing, RequestUnknown, RequestSucceeded, RequestFailed, RequestNeedsReview},
}

func CanMove(from, to RequestStatus) bool {
	for _, s := range requestTransitions[from] {
		if s == to {
			return true
		}
	}
	return false
}

// Live reports whether a request can still turn into a top-up.
func (s RequestStatus) Live() bool { return s != RequestFailed }

// Open reports whether the outcome is not known yet.
func (s RequestStatus) Open() bool {
	return s == RequestPending || s == RequestSent || s == RequestProcessing || s == RequestUnknown
}

// OrderStatus is the supplier order's status, derived from its latest request.
type OrderStatus string

const (
	OrderAccepted    OrderStatus = "accepted"
	OrderProcessing  OrderStatus = "processing"
	OrderUnknown     OrderStatus = "unknown"
	OrderNeedsReview OrderStatus = "needs_review"
	OrderSucceeded   OrderStatus = "succeeded"
	OrderFailed      OrderStatus = "failed"
)

func OrderStatusOf(s RequestStatus) OrderStatus {
	switch s {
	case RequestPending:
		return OrderAccepted
	case RequestSent, RequestProcessing:
		return OrderProcessing
	case RequestUnknown:
		return OrderUnknown
	case RequestNeedsReview:
		return OrderNeedsReview
	case RequestSucceeded:
		return OrderSucceeded
	}
	return OrderFailed
}

// ErrorCode is the normalized supplier error (CLAUDE.md §2.6). Raw supplier
// errors never leave this service.
type ErrorCode string

const (
	ErrInvalidMSISDN       ErrorCode = "INVALID_MSISDN"
	ErrOperatorUnavailable ErrorCode = "OPERATOR_UNAVAILABLE"
	ErrInsufficientBalance ErrorCode = "INSUFFICIENT_PROVIDER_BALANCE"
	ErrProductUnavailable  ErrorCode = "PRODUCT_UNAVAILABLE"
	ErrTimeout             ErrorCode = "TIMEOUT"
	ErrDuplicate           ErrorCode = "DUPLICATE"
	ErrUnknown             ErrorCode = "UNKNOWN"
)

// SupplierError is a normalized error. Retryable says a later manual retry
// may succeed; it never triggers an automatic one.
type SupplierError struct {
	Code      ErrorCode `json:"code"`
	Retryable bool      `json:"retryable"`
	Message   string    `json:"message,omitempty"`
}

type Order struct {
	ID                uuid.UUID
	OrderID           uuid.UUID
	ProductID         uuid.UUID
	OperatorCode      string
	RecipientMSISDN   string
	FaceValue         money.Money
	Status            OrderStatus
	ProviderCode      *string
	ProviderReference *string
	Error             *SupplierError
	CorrelationID     string
	RequestHash       string
	Version           int
	CreatedAt         time.Time
	UpdatedAt         time.Time
}

type Request struct {
	ID                uuid.UUID
	SupplierOrderID   uuid.UUID
	OrderID           uuid.UUID
	ProviderCode      string
	ProviderSKU       string
	Attempt           int
	RequestRef        string
	Status            RequestStatus
	NotSent           bool
	ProviderReference *string
	Error             *SupplierError
	DeliveredAmount   *int64
	Raw               map[string]any
	LatencyMS         *int
	RequestedBy       string
	Version           int
	Polls             int
	NotFoundCount     int
	NextPollAt        *time.Time
	EscalatedAt       *time.Time
	SentAt            *time.Time
	CompletedAt       *time.Time
	CreatedAt         time.Time
	UpdatedAt         time.Time
}

var (
	ErrInvalidTransition = errors.New("invalid supplier request transition")
	// ErrLiveRequest: a request that may still top up exists; nothing new may be sent.
	ErrLiveRequest = errors.New("a request for this order is still open or succeeded")
	// ErrAutomaticRetry: a new request after a failure needs a person.
	ErrAutomaticRetry  = errors.New("a failed top-up is never retried automatically")
	ErrTooManyAttempts = errors.New("attempt limit reached")
)

// MaxAttempts caps manual retries per order.
const MaxAttempts = 5

// CanStartRequest decides whether a new request may be created for an
// order that already has prev. The first request is automatic; any further
// one must be a manual retry by an admin, and only after every earlier
// request definitively failed.
func CanStartRequest(prev []Request, manual bool) error {
	for _, r := range prev {
		if r.Status.Live() {
			return ErrLiveRequest
		}
	}
	if len(prev) > 0 && !manual {
		return ErrAutomaticRetry
	}
	if len(prev) >= MaxAttempts {
		return ErrTooManyAttempts
	}
	return nil
}

// RequestRef is the idempotency reference sent to the supplier: unique per
// order and attempt, stable across restarts.
func RequestRef(orderID uuid.UUID, attempt int) string {
	return fmt.Sprintf("TP-%s-%d", orderID.String(), attempt)
}

func (r *Request) move(to RequestStatus, now time.Time) error {
	if !CanMove(r.Status, to) {
		return fmt.Errorf("%w: %s -> %s", ErrInvalidTransition, r.Status, to)
	}
	r.Status, r.UpdatedAt = to, now
	if to == RequestSucceeded || to == RequestFailed || to == RequestNeedsReview {
		r.CompletedAt, r.NextPollAt = &now, nil
	}
	return nil
}

// MarkSent records that the call to the supplier is about to happen.
func (r *Request) MarkSent(now time.Time) error {
	if err := r.move(RequestSent, now); err != nil {
		return err
	}
	r.SentAt = &now
	return nil
}

// FailNotSent closes a request that never reached the supplier.
func (r *Request) FailNotSent(e SupplierError, now time.Time) error {
	if r.Status != RequestPending && r.Status != RequestSent {
		return fmt.Errorf("%w: not-sent failure from %s", ErrInvalidTransition, r.Status)
	}
	r.Status, r.UpdatedAt, r.CompletedAt, r.NotSent, r.Error = RequestFailed, now, &now, true, &e
	return nil
}

// Result is what a supplier said about a request.
type Result struct {
	State     ResultState
	Reference string
	// Delivered is the face value the supplier says it topped up.
	Delivered *money.Money
	Error     *SupplierError
	Raw       map[string]any
}

type ResultState string

const (
	ResultSucceeded  ResultState = "succeeded"
	ResultFailed     ResultState = "failed"
	ResultProcessing ResultState = "processing"
	// ResultNotFound: the supplier has no record of the reference.
	ResultNotFound ResultState = "not_found"
)

// NotFoundRule: "the supplier has no record" counts as a definitive
// failure only after several answers spread over time, because a supplier
// may index new requests with a delay.
type NotFoundRule struct {
	Times  int
	Within time.Duration // minimum time since the request was sent
}

var DefaultNotFoundRule = NotFoundRule{Times: 3, Within: 10 * time.Minute}

// Apply moves the request according to a definitive or interim result and
// reports whether it reached a final status. A success that does not match
// the ordered face value goes to review, never to "succeeded".
func (r *Request) Apply(res Result, face money.Money, rule NotFoundRule, now time.Time) error {
	if res.Raw != nil {
		r.Raw = res.Raw
	}
	if res.Reference != "" {
		ref := res.Reference
		r.ProviderReference = &ref
	}
	switch res.State {
	case ResultSucceeded:
		if res.Delivered == nil || *res.Delivered != face {
			if res.Delivered != nil {
				d := res.Delivered.Amount
				r.DeliveredAmount = &d
			}
			r.Error = &SupplierError{Code: ErrUnknown, Message: "supplier reported a top-up that does not match the order"}
			return r.move(RequestNeedsReview, now)
		}
		d := res.Delivered.Amount
		r.DeliveredAmount, r.Error = &d, nil
		return r.move(RequestSucceeded, now)
	case ResultFailed:
		e := SupplierError{Code: ErrUnknown}
		if res.Error != nil {
			e = *res.Error
		}
		r.Error = &e
		return r.move(RequestFailed, now)
	case ResultProcessing:
		return r.move(RequestProcessing, now)
	case ResultNotFound:
		r.NotFoundCount++
		if r.SentAt != nil && r.NotFoundCount >= rule.Times && now.Sub(*r.SentAt) >= rule.Within {
			r.Error = &SupplierError{Code: ErrUnknown, Retryable: true, Message: "the supplier has no record of the request"}
			return r.move(RequestFailed, now)
		}
		return r.move(RequestUnknown, now)
	}
	return fmt.Errorf("unknown result state %q", res.State)
}

// MarkUnknown records that the outcome could not be learned.
func (r *Request) MarkUnknown(now time.Time) error { return r.move(RequestUnknown, now) }

// NextPoll is the backoff before asking the supplier again: 10s doubling up
// to 10 minutes.
func NextPoll(polls int) time.Duration {
	d := 10 * time.Second
	for i := 0; i < polls && d < 10*time.Minute; i++ {
		d *= 2
	}
	return min(d, 10*time.Minute)
}
