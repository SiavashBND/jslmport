package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"github.com/siavashbnd/jslmport/services/order-service/internal/domain"
	"github.com/siavashbnd/jslmport/shared/go/apperr"
	"github.com/siavashbnd/jslmport/shared/go/money"
	"github.com/siavashbnd/jslmport/shared/go/reqctx"
)

// Fraud controls (ADR-0011). Every limit is checked twice: once cheaply
// before the quote is consumed, and once more inside the transaction that
// stores the order, under per-user and per-recipient locks, so parallel
// requests cannot slip past a cap together.

const (
	CodeDailyLimit       = "DAILY_LIMIT_REACHED"
	CodeOrderRateLimited = "ORDER_RATE_LIMITED"
	// CodeOrderRefused is deliberately vague: the user is not told which rule
	// (blocklist, many accounts for one number) refused them.
	CodeOrderRefused       = "ORDER_REFUSED"
	CodeSameAdmin          = "SAME_ADMIN_NOT_ALLOWED"
	CodeOrderNotHeld       = "ORDER_NOT_HELD"
	CodePaidAmountUnknown  = "PAID_AMOUNT_UNKNOWN"
	CodeHoldNeedsRefund    = "HOLD_NEEDS_REFUND"
	CodeNoPendingApproval  = "NO_PENDING_REFUND_REQUEST"
	CodeApprovalPending    = "REFUND_REQUEST_ALREADY_PENDING"
	CodeAuditChainBroken   = "AUDIT_CHAIN_BROKEN"
	CodePaymentStillOpen   = "PAYMENT_STILL_OPEN"
	CodePaymentNotCanceled = "PAYMENT_PREVENTS_CANCEL"
)

// RiskLimits are rolling 24-hour caps plus a short-window velocity rule.
type RiskLimits struct {
	// Currency orders are paid in; UserDailyAmount is in its smallest unit.
	// An order in any other currency is refused, so the amount cap can never be skipped.
	Currency             string
	UserDailyOrders      int   // orders per user per 24h
	UserDailyAmount      int64 // per user per 24h (all orders, paid or not)
	RecipientDailyOrders int   // orders per recipient number per 24h
	// RecipientDailyUsers: distinct accounts topping up one number in 24h.
	// More than this is the "many accounts, one target" pattern.
	RecipientDailyUsers int
	BurstOrders         int           // orders per user within BurstWindow
	BurstWindow         time.Duration // e.g. 5 minutes
}

// DefaultRiskLimits are the sample values until the business sets them.
func DefaultRiskLimits() RiskLimits {
	return RiskLimits{
		Currency:        money.IRR,
		UserDailyOrders: 10, UserDailyAmount: 50_000_000, // 5,000,000 toman
		RecipientDailyOrders: 5, RecipientDailyUsers: 3,
		BurstOrders: 3, BurstWindow: 5 * time.Minute,
	}
}

func (l RiskLimits) withDefaults() RiskLimits {
	d := DefaultRiskLimits()
	if l.Currency == "" {
		l.Currency = d.Currency
	}
	if l.UserDailyOrders <= 0 {
		l.UserDailyOrders = d.UserDailyOrders
	}
	if l.UserDailyAmount <= 0 {
		l.UserDailyAmount = d.UserDailyAmount
	}
	if l.RecipientDailyOrders <= 0 {
		l.RecipientDailyOrders = d.RecipientDailyOrders
	}
	if l.RecipientDailyUsers <= 0 {
		l.RecipientDailyUsers = d.RecipientDailyUsers
	}
	if l.BurstOrders <= 0 {
		l.BurstOrders = d.BurstOrders
	}
	if l.BurstWindow <= 0 {
		l.BurstWindow = d.BurstWindow
	}
	return l
}

// RiskStats are the counts a new order is judged against.
type RiskStats struct {
	UserOrders      int   // by this user in the last 24h
	UserAmount      int64 // their total pay amount (IRR) in the last 24h
	UserBurst       int   // by this user within the burst window
	RecipientOrders int   // for this number in the last 24h (any user)
	RecipientUsers  int   // other users who ordered for this number in 24h
}

// RiskQuery selects the window for RiskStats.
type RiskQuery struct {
	UserID     uuid.UUID
	MSISDN     string
	Since      time.Time
	BurstSince time.Time
}

// RiskEvent is a refused or suspicious attempt.
type RiskEvent struct {
	Rule            string
	UserID          *uuid.UUID
	RecipientMSISDN string
	OrderID         *uuid.UUID
	Details         map[string]any
	CreatedAt       time.Time
}

var riskRefusals = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "order_risk_refusals_total", Help: "Order attempts refused by fraud controls, by rule.",
}, []string{"rule"})

var paymentConflicts = promauto.NewCounter(prometheus.CounterOpts{
	Name: "order_payment_conflicts_total",
	Help: "Unpaid-timeout found an order whose payment succeeded or is held for review (never cancelled).",
})

// riskError is a refusal with the rule that caused it (for the risk log).
type riskError struct {
	rule    string
	details map[string]any
	err     *apperr.Error
}

func (e *riskError) Error() string { return e.err.Error() }
func (e *riskError) Unwrap() error { return e.err }

func refused(rule string, details map[string]any) *riskError {
	return &riskError{rule: rule, details: details,
		err: apperr.New(http.StatusForbidden, CodeOrderRefused, "this order cannot be placed; contact support")}
}

// dailyLimit refuses with the cap that was hit. details.max is the configured
// cap (orders, or display units for user_amount: toman, euro) so the app's text shows the number
// in force without a text change when the cap is changed.
func dailyLimit(rule, limit string, maxValue int64, details map[string]any) *riskError {
	return &riskError{rule: rule, details: details,
		err: apperr.BusinessRule(CodeDailyLimit, "daily order limit reached").
			WithDetails(map[string]any{"limit": limit, "max": maxValue})}
}

// Judge applies the limits to stats for an order of amount (in l.Currency).
func (l RiskLimits) Judge(st RiskStats, amount money.Money) error {
	l = l.withDefaults()
	switch {
	case st.UserBurst >= l.BurstOrders:
		return &riskError{rule: "user_burst", details: map[string]any{"count": st.UserBurst},
			err: apperr.New(http.StatusTooManyRequests, CodeOrderRateLimited, "too many orders in a short time; wait a few minutes").
				WithDetails(map[string]any{"retry_after": int(l.BurstWindow.Seconds())})}
	case st.RecipientUsers >= l.RecipientDailyUsers:
		return refused("recipient_many_accounts", map[string]any{"other_users": st.RecipientUsers})
	case st.UserOrders >= l.UserDailyOrders:
		return dailyLimit("user_daily_orders", "user_orders", int64(l.UserDailyOrders), map[string]any{"count": st.UserOrders})
	case amount.Currency != l.Currency:
		return refused("currency_not_accepted", map[string]any{"currency": amount.Currency, "accepted": l.Currency})
	case st.UserAmount+amount.Amount > l.UserDailyAmount:
		div, _ := money.DisplayDivisor(l.Currency) // l.Currency is validated at startup
		return dailyLimit("user_daily_amount", "user_amount", l.UserDailyAmount/max(div, 1), map[string]any{"total": st.UserAmount, "order": amount.Amount})
	case st.RecipientOrders >= l.RecipientDailyOrders:
		return dailyLimit("recipient_daily_orders", "recipient_orders", int64(l.RecipientDailyOrders), map[string]any{"count": st.RecipientOrders})
	}
	return nil
}

func (s *Service) riskQuery(user uuid.UUID, msisdn string) RiskQuery {
	now := s.now()
	l := s.Risk.withDefaults()
	return RiskQuery{UserID: user, MSISDN: msisdn, Since: now.Add(-24 * time.Hour), BurstSince: now.Add(-l.BurstWindow)}
}

// checkBlocked refuses blocked users and recipient numbers.
func (s *Service) checkBlocked(ctx context.Context, user uuid.UUID, msisdn string) error {
	for _, k := range []struct{ kind, value string }{{BlockUser, user.String()}, {BlockMSISDN, msisdn}} {
		b, err := s.Repo.ActiveBlock(ctx, k.kind, k.value, s.now())
		if err != nil {
			return err
		}
		if b != nil {
			return refused("blocklist_"+k.kind, map[string]any{"block_id": b.ID})
		}
	}
	return nil
}

// precheck runs the blocklist and the limits before the quote is consumed.
func (s *Service) precheck(ctx context.Context, user uuid.UUID, msisdn string, amount money.Money) error {
	if err := s.checkBlocked(ctx, user, msisdn); err != nil {
		return err
	}
	st, err := s.Repo.RiskStats(ctx, s.riskQuery(user, msisdn))
	if err != nil {
		return err
	}
	return s.Risk.Judge(st, amount)
}

// riskRefusal logs a refused attempt and returns the error for the client.
func (s *Service) riskRefusal(ctx context.Context, user uuid.UUID, msisdn string, err error) error {
	var re *riskError
	if !errors.As(err, &re) {
		return err
	}
	riskRefusals.WithLabelValues(re.rule).Inc()
	ev := RiskEvent{Rule: re.rule, UserID: &user, RecipientMSISDN: msisdn, Details: re.details, CreatedAt: s.now()}
	if werr := s.Repo.RecordRisk(ctx, ev); werr != nil {
		s.Log.ErrorContext(ctx, "could not record risk event", "error", werr)
	}
	s.Log.WarnContext(ctx, "order refused by fraud controls", "rule", re.rule)
	return re.err
}

// ---- blocklist ----------------------------------------------------------------

const (
	BlockUser   = "user"
	BlockMSISDN = "msisdn"
)

type BlockEntry struct {
	ID        int64      `json:"id"`
	Kind      string     `json:"kind"`
	Value     string     `json:"value"`
	Action    string     `json:"action"`
	Reason    string     `json:"reason"`
	ActorID   string     `json:"actor_id"`
	ExpiresAt *time.Time `json:"expires_at"`
	CreatedAt time.Time  `json:"created_at"`
}

// Admin identifies who does an admin action and from where.
type Admin struct {
	ID       string // the person (from the admin panel)
	Via      string // the calling service account
	ClientIP string
}

func validateBlockTarget(kind, value string) error {
	switch kind {
	case BlockUser:
		if _, err := uuid.Parse(value); err != nil {
			return apperr.Validation("invalid user id", map[string]any{"value": "uuid"})
		}
	case BlockMSISDN:
		if err := domain.ValidateRecipient(value); err != nil {
			return apperr.Validation("invalid number", map[string]any{"value": err.Error()})
		}
	default:
		return apperr.Validation("invalid kind", map[string]any{"kind": "user or msisdn"})
	}
	return nil
}

// SetBlock blocks (block=true) or unblocks a user or recipient number and
// writes the audit entry in the same transaction.
func (s *Service) SetBlock(ctx context.Context, a Admin, kind, value, reason string, block bool, expiresAt *time.Time) (BlockEntry, error) {
	if err := validateBlockTarget(kind, value); err != nil {
		return BlockEntry{}, err
	}
	now := s.now()
	if expiresAt != nil && !expiresAt.After(now) {
		return BlockEntry{}, apperr.Validation("expires_at must be in the future", map[string]any{"expires_at": "future"})
	}
	prev, err := s.Repo.ActiveBlock(ctx, kind, value, now)
	if err != nil {
		return BlockEntry{}, err
	}
	action := map[bool]string{true: "block", false: "unblock"}[block]
	if !block && prev == nil {
		return BlockEntry{}, apperr.NotFound("not blocked")
	}
	e := BlockEntry{Kind: kind, Value: value, Action: action, Reason: reason, ActorID: a.ID, ExpiresAt: expiresAt, CreatedAt: now}
	audit := s.audit(ctx, a, "blocklist."+action, kind, value, reason, prev, e)
	id, err := s.Repo.AddBlock(ctx, e, audit)
	if err != nil {
		return BlockEntry{}, err
	}
	e.ID = id
	s.Log.InfoContext(ctx, "blocklist changed", "action", action, "kind", kind, "actor_id", a.ID)
	return e, nil
}

// ---- audit ----------------------------------------------------------------------

// AuditEntry is one admin action. Hash covers every field and PrevHash.
type AuditEntry struct {
	ID         int64           `json:"id"`
	Action     string          `json:"action"`
	TargetType string          `json:"target_type"`
	TargetID   string          `json:"target_id"`
	ActorID    string          `json:"actor_id"`
	Via        string          `json:"via"`
	ClientIP   string          `json:"client_ip,omitempty"`
	RequestID  string          `json:"request_id,omitempty"`
	Reason     string          `json:"reason"`
	Before     json.RawMessage `json:"before,omitempty"`
	After      json.RawMessage `json:"after,omitempty"`
	CreatedAt  time.Time       `json:"created_at"`
	PrevHash   string          `json:"prev_hash"`
	Hash       string          `json:"hash"`
}

// GenesisHash is the PrevHash of the first entry.
var GenesisHash = strings.Repeat("0", 64)

func (s *Service) audit(ctx context.Context, a Admin, action, targetType, targetID, reason string, before, after any) *AuditEntry {
	return &AuditEntry{
		Action: action, TargetType: targetType, TargetID: targetID, ActorID: a.ID, Via: a.Via, ClientIP: a.ClientIP,
		RequestID: reqctx.RequestID(ctx), Reason: reason, Before: rawJSON(before), After: rawJSON(after), CreatedAt: s.now(),
	}
}

func rawJSON(v any) json.RawMessage {
	if v == nil {
		return nil
	}
	if p, ok := v.(*BlockEntry); ok && p == nil {
		return nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	return b
}

// Seal sets ID, PrevHash and Hash; the repository calls it under the chain lock.
func (e *AuditEntry) Seal(id int64, prevHash string) {
	e.ID, e.PrevHash = id, prevHash
	e.Hash = e.ComputeHash()
}

// ComputeHash is sha256 over a canonical encoding of the entry.
func (e *AuditEntry) ComputeHash() string {
	h := sha256.New()
	for _, f := range []string{
		strconv.FormatInt(e.ID, 10), e.Action, e.TargetType, e.TargetID, e.ActorID, e.Via, e.ClientIP, e.RequestID,
		e.Reason, canonical(e.Before), canonical(e.After), e.CreatedAt.UTC().Format(time.RFC3339Nano), e.PrevHash,
	} {
		h.Write([]byte(strconv.Itoa(len(f))))
		h.Write([]byte{':'})
		h.Write([]byte(f))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// canonical re-encodes JSON so jsonb's key reordering does not change the hash.
func canonical(b json.RawMessage) string {
	if len(b) == 0 {
		return ""
	}
	var v any
	if err := json.Unmarshal(b, &v); err != nil {
		return string(b)
	}
	out, _ := json.Marshal(v) // map keys are sorted
	return string(out)
}

// AuditVerification is the result of checking the whole chain.
type AuditVerification struct {
	Entries  int    `json:"entries"`
	OK       bool   `json:"ok"`
	BrokenAt *int64 `json:"broken_at"`
	Problem  string `json:"problem,omitempty"`
}

// VerifyAudit walks the chain from the first entry and reports the first
// entry that was changed, removed or inserted out of order.
func (s *Service) VerifyAudit(ctx context.Context) (AuditVerification, error) {
	var res AuditVerification
	prev, want := GenesisHash, int64(1)
	err := s.Repo.WalkAudit(ctx, func(e AuditEntry) bool {
		res.Entries++
		problem := ""
		switch {
		case e.ID != want:
			problem = fmt.Sprintf("entry %d missing", want)
		case e.PrevHash != prev:
			problem = "previous hash does not match"
		case e.ComputeHash() != e.Hash:
			problem = "content changed"
		}
		if problem != "" {
			id := e.ID
			res.BrokenAt, res.Problem = &id, problem
			return false
		}
		prev, want = e.Hash, e.ID+1
		return true
	})
	if err != nil {
		return res, err
	}
	res.OK = res.BrokenAt == nil
	if !res.OK {
		s.Log.ErrorContext(ctx, "admin audit chain broken", "at", *res.BrokenAt, "problem", res.Problem)
	}
	return res, nil
}

// ---- refunds with two-person approval --------------------------------------------

// Kinds of two-person request.
const (
	ApprovalRefund      = "refund"
	ApprovalReleaseHold = "release_hold"
)

// RefundApproval is a two-person request: a refund, or (M1.9) the release
// of a held order.
type RefundApproval struct {
	ID           uuid.UUID  `json:"id"`
	Kind         string     `json:"kind"`
	OrderID      uuid.UUID  `json:"order_id"`
	RequestedBy  string     `json:"requested_by"`
	Reason       string     `json:"reason"`
	Status       string     `json:"status"`
	DecidedBy    *string    `json:"decided_by"`
	DecisionNote *string    `json:"decision_note"`
	CreatedAt    time.Time  `json:"created_at"`
	DecidedAt    *time.Time `json:"decided_at"`
}

// HeldPaymentReview is the hold reason of an order whose payment the bank
// captured in a way that does not match the locked price (payment-service
// holds it as needs_review). Its only way out is a two-person refund of
// what the bank captured; the order is never topped up.
const HeldPaymentReview = "payment_needs_review"

func heldForPayment(o domain.Order) bool {
	return o.Status == domain.StatusAwaitingPayment && o.HeldReason != nil && *o.HeldReason == HeldPaymentReview
}

// capturedForRefund asks payment-service, at request and again at approval,
// what the bank captured for a held payment. Without a confirmed amount
// (e.g. a receipt that already paid another order) nothing is refunded
// from here: finance settles it with the bank.
func (s *Service) capturedForRefund(ctx context.Context, o domain.Order) (money.Money, error) {
	if o.PaymentID == nil || s.Payments == nil {
		return money.Money{}, apperr.BusinessRule(CodeNoPayment, "order has no payment to refund")
	}
	pi, err := s.Payments.GetIntent(ctx, *o.PaymentID)
	if err != nil {
		return money.Money{}, s.peerError(err, CodePaymentUnavailable, "payment")
	}
	if pi.Status != "needs_review" || pi.PaidAmount == nil || pi.PaidAmount.Amount <= 0 ||
		pi.PaidAmount.Currency != o.PayAmount.Currency {
		return money.Money{}, apperr.BusinessRule(CodePaidAmountUnknown,
			"the bank did not confirm a captured amount for this payment; settle it with the bank").
			WithDetails(map[string]any{"payment_status": pi.Status, "review_reason": pi.ReviewReason})
	}
	return *pi.PaidAmount, nil
}

// RequestRefund records a refund request; nothing moves until a second,
// different admin approves it. It covers a failed top-up (SupplierFailed)
// and a payment held because the bank captured another amount.
func (s *Service) RequestRefund(ctx context.Context, id uuid.UUID, a Admin, reason string) (RefundApproval, error) {
	o, err := s.Get(ctx, id, nil)
	if err != nil {
		return RefundApproval{}, err
	}
	if heldForPayment(o) {
		captured, err := s.capturedForRefund(ctx, o)
		if err != nil {
			return RefundApproval{}, err
		}
		ra := RefundApproval{ID: uuid.Must(uuid.NewV7()), Kind: ApprovalRefund, OrderID: id, RequestedBy: a.ID, Reason: reason,
			Status: "pending", CreatedAt: s.now()}
		audit := s.audit(ctx, a, "refund.requested", "order", id.String(), reason,
			map[string]any{"status": o.Status, "held_reason": *o.HeldReason, "locked": o.PayAmount, "captured": captured}, ra)
		if err := s.Repo.CreateRefundApproval(ctx, ra, audit); err != nil {
			if errors.Is(err, ErrDuplicate) {
				return RefundApproval{}, apperr.New(http.StatusConflict, CodeApprovalPending, "a refund request for this order is already waiting for approval")
			}
			return RefundApproval{}, err
		}
		return ra, nil
	}
	if err := domain.CheckTransition(o.Status, domain.StatusRefundPending, domain.ActorAdmin); err != nil {
		return RefundApproval{}, apperr.InvalidTransition(string(o.Status), string(domain.StatusRefundPending)).
			WithDetails(map[string]any{"from": o.Status, "to": domain.StatusRefundPending})
	}
	if o.PaymentID == nil {
		return RefundApproval{}, apperr.BusinessRule(CodeNoPayment, "order has no payment to refund")
	}
	if o.HeldReason != nil {
		return RefundApproval{}, apperr.New(http.StatusConflict, CodeOrderHeld, "the order is held for review").
			WithDetails(map[string]any{"reason": *o.HeldReason})
	}
	ra := RefundApproval{ID: uuid.Must(uuid.NewV7()), Kind: ApprovalRefund, OrderID: id, RequestedBy: a.ID, Reason: reason, Status: "pending", CreatedAt: s.now()}
	audit := s.audit(ctx, a, "refund.requested", "order", id.String(), reason, map[string]any{"status": o.Status}, ra)
	if err := s.Repo.CreateRefundApproval(ctx, ra, audit); err != nil {
		if errors.Is(err, ErrDuplicate) {
			return RefundApproval{}, apperr.New(http.StatusConflict, CodeApprovalPending, "a refund request for this order is already waiting for approval")
		}
		return RefundApproval{}, err
	}
	return ra, nil
}

// DecideRefund approves (moving the order to RefundPending and emitting
// RefundRequested) or rejects the pending request. The approver must not be
// the requester; the database enforces it too.
func (s *Service) DecideRefund(ctx context.Context, id uuid.UUID, a Admin, approve bool, note string) (domain.Order, RefundApproval, error) {
	ra, err := s.Repo.PendingRefundApproval(ctx, id)
	if err != nil {
		return domain.Order{}, RefundApproval{}, err
	}
	if ra == nil {
		return domain.Order{}, RefundApproval{}, apperr.BusinessRule(CodeNoPendingApproval, "no refund request is waiting for approval")
	}
	if strings.EqualFold(strings.TrimSpace(ra.RequestedBy), strings.TrimSpace(a.ID)) {
		return domain.Order{}, RefundApproval{}, apperr.New(http.StatusForbidden, CodeSameAdmin, "the admin who requested a refund cannot approve it")
	}
	now := s.now()
	decided := *ra
	decided.Status, decided.DecidedBy, decided.DecisionNote, decided.DecidedAt = "rejected", &a.ID, &note, &now
	if !approve {
		audit := s.audit(ctx, a, "refund.rejected", "order", id.String(), note, ra, decided)
		if err := s.Repo.DecideRefundApproval(ctx, decided, audit); err != nil {
			return domain.Order{}, RefundApproval{}, err
		}
		o, err := s.Get(ctx, id, nil)
		return o, decided, err
	}
	decided.Status = "approved"
	reason := ra.Reason + " (approved by " + a.ID + ")"
	if cur, err := s.Get(ctx, id, nil); err == nil && heldForPayment(cur) {
		return s.refundHeldPayment(ctx, cur, a, ra, decided, reason, note)
	}
	o, err := s.transitionWith(ctx, id, nil,
		domain.Change{To: domain.StatusRefundPending, Actor: domain.ActorAdmin, ActorID: a.ID, Reason: reason},
		s.refundEvent(ctx, ra.Reason, domain.ActorAdmin),
		func(before, after domain.Order) SaveExtras {
			return SaveExtras{
				Audit: s.audit(ctx, a, "refund.approved", "order", id.String(), note,
					map[string]any{"status": before.Status, "request": ra}, map[string]any{"status": after.Status}),
				Approval: &decided,
			}
		})
	if err != nil {
		return domain.Order{}, RefundApproval{}, err
	}
	return o, decided, nil
}

// refundHeldPayment is the approved refund of a payment held for review:
// the captured amount is checked again with payment-service, the order goes
// AwaitingPayment → PaymentFailed with the hold lifted, and RefundRequested
// asks for exactly what the bank captured, all in one transaction.
func (s *Service) refundHeldPayment(ctx context.Context, o domain.Order, a Admin, ra *RefundApproval, decided RefundApproval,
	reason, note string) (domain.Order, RefundApproval, error) {
	captured, err := s.capturedForRefund(ctx, o)
	if err != nil {
		return domain.Order{}, RefundApproval{}, err
	}
	out, err := s.transitionCore(ctx, o.ID, nil,
		domain.Change{To: domain.StatusPaymentFailed, Actor: domain.ActorAdmin, ActorID: a.ID,
			Reason: "the bank captured another amount than the price; " + reason},
		func(x *domain.Order) { x.HeldReason, x.HeldAt = nil, nil },
		func(x domain.Order) ([]Event, error) {
			ev, err := s.event(ctx, x, "RefundRequested", map[string]any{
				"refund_ref": "refund-" + x.ID.String(), "order_id": x.ID, "payment_id": *x.PaymentID,
				"user_id": x.UserID, "amount": captured, "reason": ra.Reason, "actor": domain.ActorAdmin,
			})
			return []Event{ev}, err
		},
		func(before, after domain.Order) SaveExtras {
			return SaveExtras{
				Audit: s.audit(ctx, a, "refund.approved", "order", o.ID.String(), note,
					map[string]any{"status": before.Status, "held_reason": HeldPaymentReview, "locked": before.PayAmount, "request": ra},
					map[string]any{"status": after.Status, "refund": captured}),
				Approval: &decided,
			}
		}, HeldPaymentReview)
	if err != nil {
		return domain.Order{}, RefundApproval{}, err
	}
	s.Log.WarnContext(ctx, "held payment refunded by two admins", "order_id", o.ID, "requested_by", ra.RequestedBy,
		"approved_by", a.ID, "refund", captured.Amount)
	return out, decided, nil
}

// ---- releasing held orders, two-person (M1.9) ------------------------------------

// ApprovalQuery filters ListApprovals.
type ApprovalQuery struct {
	Status, Kind string
	OrderID      *uuid.UUID
	Cursor       *uuid.UUID
	Limit        int
}

func (s *Service) ListApprovals(ctx context.Context, q ApprovalQuery) ([]RefundApproval, error) {
	return s.Repo.ListApprovals(ctx, q)
}

// RequestHoldRelease records a request to release a held order. Nothing
// changes until a second, different admin approves it. Releasing only lifts
// the stop: the order then follows its normal rules again (a paid order is
// sent to the supplier, a failed one can be retried or refunded), so two
// people must agree that the reason for the hold is resolved.
func (s *Service) RequestHoldRelease(ctx context.Context, id uuid.UUID, a Admin, reason string) (RefundApproval, error) {
	o, err := s.Get(ctx, id, nil)
	if err != nil {
		return RefundApproval{}, err
	}
	if o.HeldReason == nil {
		return RefundApproval{}, apperr.BusinessRule(CodeOrderNotHeld, "the order is not held")
	}
	if *o.HeldReason == HeldPaymentReview {
		// Released, it could be cancelled with the buyer's money still at the
		// bank: its only way out is the two-person refund.
		return RefundApproval{}, apperr.BusinessRule(CodeHoldNeedsRefund,
			"the bank holds money that does not match the price: request a refund instead of a release")
	}
	ra := RefundApproval{ID: uuid.Must(uuid.NewV7()), Kind: ApprovalReleaseHold, OrderID: id, RequestedBy: a.ID,
		Reason: reason, Status: "pending", CreatedAt: s.now()}
	audit := s.audit(ctx, a, "hold.release_requested", "order", id.String(), reason,
		map[string]any{"status": o.Status, "held_reason": *o.HeldReason}, ra)
	if err := s.Repo.CreateRefundApproval(ctx, ra, audit); err != nil {
		if errors.Is(err, ErrDuplicate) {
			return RefundApproval{}, apperr.New(http.StatusConflict, CodeApprovalPending, "a release request for this order is already waiting for approval")
		}
		return RefundApproval{}, err
	}
	return ra, nil
}

// DecideHoldRelease approves (lifting the hold) or rejects the pending
// release request. The approver must not be the requester.
func (s *Service) DecideHoldRelease(ctx context.Context, id uuid.UUID, a Admin, approve bool, note string) (domain.Order, RefundApproval, error) {
	ra, err := s.Repo.PendingApproval(ctx, id, ApprovalReleaseHold)
	if err != nil {
		return domain.Order{}, RefundApproval{}, err
	}
	if ra == nil {
		return domain.Order{}, RefundApproval{}, apperr.BusinessRule(CodeNoPendingApproval, "no release request is waiting for approval")
	}
	if strings.EqualFold(strings.TrimSpace(ra.RequestedBy), strings.TrimSpace(a.ID)) {
		return domain.Order{}, RefundApproval{}, apperr.New(http.StatusForbidden, CodeSameAdmin, "the admin who requested the release cannot approve it")
	}
	now := s.now()
	decided := *ra
	decided.Status, decided.DecidedBy, decided.DecisionNote, decided.DecidedAt = "rejected", &a.ID, &note, &now
	if !approve {
		audit := s.audit(ctx, a, "hold.release_rejected", "order", id.String(), note, ra, decided)
		if err := s.Repo.DecideRefundApproval(ctx, decided, audit); err != nil {
			return domain.Order{}, RefundApproval{}, err
		}
		o, err := s.Get(ctx, id, nil)
		return o, decided, err
	}
	decided.Status = "approved"
	var out domain.Order
	err = s.updateSaga(ctx, id, func(o *domain.Order) (bool, []Event, SaveExtras, error) {
		if o.HeldReason == nil {
			return false, nil, SaveExtras{}, apperr.BusinessRule(CodeOrderNotHeld, "the order is not held")
		}
		before := map[string]any{"status": o.Status, "held_reason": *o.HeldReason, "held_at": o.HeldAt, "request": ra}
		o.HeldReason, o.HeldAt = nil, nil
		out = *o
		return true, nil, SaveExtras{
			Audit:    s.audit(ctx, a, "hold.released", "order", id.String(), note, before, map[string]any{"status": o.Status, "held_reason": nil}),
			Approval: &decided,
		}, nil
	})
	if err != nil {
		return domain.Order{}, RefundApproval{}, err
	}
	s.Log.WarnContext(ctx, "held order released by two admins", "order_id", id, "requested_by", ra.RequestedBy, "approved_by", a.ID)
	return out, decided, nil
}

// ---- unpaid timeout, payment-aware ------------------------------------------------

// cancelUnpaid cancels an order left unpaid, but only after asking
// payment-service: an order whose payment went through (or is held for
// review) is never cancelled, and one whose payment is still open waits.
func (s *Service) cancelUnpaid(ctx context.Context, id uuid.UUID) (bool, error) {
	o, err := s.Get(ctx, id, nil)
	if err != nil {
		return false, err
	}
	if o.PaymentID != nil && s.Payments != nil {
		pi, err := s.Payments.GetIntent(ctx, *o.PaymentID)
		if err != nil {
			return false, fmt.Errorf("payment status: %w", err)
		}
		switch pi.Status {
		case "failed", "expired":
		case "created", "redirected":
			return false, nil // payment-service's verify job closes it first
		case "needs_review":
			// The bank captured money that does not match the price: hold the
			// order so it shows in the panel; two people decide (refund).
			paymentConflicts.Inc()
			return false, s.hold(ctx, o.ID, HeldPaymentReview, map[string]any{
				"payment_id": pi.ID, "review_reason": pi.ReviewReason, "paid_amount": pi.PaidAmount, "locked": o.PayAmount})
		default: // succeeded, refunds: money moved
			paymentConflicts.Inc()
			_ = s.Repo.RecordRisk(ctx, RiskEvent{Rule: "unpaid_timeout_payment_" + pi.Status, UserID: &o.UserID,
				RecipientMSISDN: o.RecipientMSISDN, OrderID: &o.ID, Details: map[string]any{"payment_id": pi.ID}, CreatedAt: s.now()})
			s.Log.ErrorContext(ctx, "unpaid timeout reached but the payment is not open; order kept for review",
				"order_id", o.ID, "payment_id", pi.ID, "payment_status", pi.Status)
			return false, nil
		}
	}
	_, err = s.Cancel(ctx, id, nil, domain.ActorSystem, "", "unpaid for 30 minutes")
	if err != nil {
		if apperr.From(err).Code == apperr.CodeInvalidTransition {
			return false, nil // moved on meanwhile
		}
		return false, err
	}
	return true, nil
}
