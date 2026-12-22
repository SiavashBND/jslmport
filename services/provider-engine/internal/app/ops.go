package app

import (
	"context"
	"errors"
	"net/http"
	"net/netip"
	"strings"
	"time"

	"github.com/siavashbnd/jslmport/shared/go/nightly"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/sony/gobreaker/v2"

	"github.com/siavashbnd/jslmport/services/provider-engine/internal/domain"
	"github.com/siavashbnd/jslmport/shared/go/apperr"
)

// ---- callbacks ------------------------------------------------------------------

// HandleCallback stores a supplier callback and, when its signature is
// valid, asks the supplier for the request's status. The callback's own
// claims (succeeded, failed) are never trusted: a forged callback can at
// most trigger a status query.
func (s *Service) HandleCallback(ctx context.Context, code string, r *http.Request, remoteIP string) error {
	s.init()
	p, ok := s.Providers[code]
	if !ok {
		return apperr.NotFound("unknown supplier")
	}
	if !s.ipAllowed(code, remoteIP) {
		callbacksTotal.WithLabelValues(code, "ip_forbidden").Inc()
		s.Log.WarnContext(ctx, "supplier callback from a forbidden address", "provider", code, "remote_ip", remoteIP)
		return apperr.New(http.StatusForbidden, CodeIPForbidden, "callback source not allowed")
	}
	cb, err := p.ParseCallback(ctx, r)
	if err != nil {
		callbacksTotal.WithLabelValues(code, "malformed").Inc()
		return apperr.Validation("malformed callback", nil).Wrap(err)
	}
	if err := s.Repo.AddCallback(ctx, CallbackRecord{
		ProviderCode: code, Ref: cb.Ref, Payload: redact(cb.Raw), SignatureValid: cb.SignatureValid,
		RemoteIP: remoteIP, ReceivedAt: s.now(),
	}); err != nil {
		return err
	}
	if !cb.SignatureValid {
		callbacksTotal.WithLabelValues(code, "bad_signature").Inc()
		s.Log.WarnContext(ctx, "supplier callback with an invalid signature", "provider", code, "request_ref", cb.Ref)
		return apperr.New(http.StatusForbidden, CodeInvalidSignature, "invalid callback signature")
	}
	req, err := s.Repo.GetRequestByRef(ctx, cb.Ref)
	if err != nil {
		return err
	}
	if req == nil || req.ProviderCode != code {
		callbacksTotal.WithLabelValues(code, "unknown_ref").Inc()
		return nil // acknowledged; nothing of ours to update
	}
	callbacksTotal.WithLabelValues(code, "ok").Inc()
	if req.Status.Open() && req.Status != domain.RequestPending {
		return s.poll(ctx, *req)
	}
	return nil
}

func (s *Service) ipAllowed(code, ip string) bool {
	nets, ok := s.CallbackAllowlist[code]
	if !ok || len(nets) == 0 {
		return true
	}
	a, err := netip.ParseAddr(strings.TrimSpace(ip))
	if err != nil {
		return false
	}
	for _, n := range nets {
		if n.Contains(a.Unmap()) {
			return true
		}
	}
	return false
}

// ---- health -------------------------------------------------------------------

type ProviderHealth struct {
	ProviderCode    string    `json:"provider_code"`
	Healthy         bool      `json:"healthy"`
	CircuitState    string    `json:"circuit_state"`
	SuccessRatio10m *float64  `json:"success_ratio_10m"`
	LastError       *string   `json:"last_error"`
	CheckedAt       time.Time `json:"checked_at"`
}

func (s *Service) CheckHealth(ctx context.Context) {
	s.init()
	for code, p := range s.Providers {
		cctx, cancel := context.WithTimeout(ctx, s.cfg.CallTimeout)
		err := p.Health(cctx)
		cancel()
		h := HealthRecord{ProviderCode: code, Healthy: err == nil, CheckedAt: s.now()}
		if err != nil {
			msg := err.Error()
			h.LastError = &msg
			s.Log.WarnContext(ctx, "supplier health check failed", "provider", code, "error", err)
		}
		healthGauge.WithLabelValues(code).Set(map[bool]float64{true: 1, false: 0}[h.Healthy])
		if err := s.Repo.SetHealth(ctx, h); err != nil && ctx.Err() == nil {
			s.Log.ErrorContext(ctx, "store supplier health", "error", err)
		}
	}
}

func (s *Service) RunHealth(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		s.CheckHealth(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (s *Service) Health(ctx context.Context) ([]ProviderHealth, error) {
	s.init()
	recs, err := s.Repo.Health(ctx)
	if err != nil {
		return nil, err
	}
	out := []ProviderHealth{}
	for _, h := range recs {
		b, ok := s.breakers[h.ProviderCode]
		if !ok {
			continue
		}
		ratio, err := s.Repo.SuccessRatio(ctx, h.ProviderCode, s.now().Add(-10*time.Minute))
		if err != nil {
			return nil, err
		}
		state := map[gobreaker.State]string{gobreaker.StateClosed: "closed", gobreaker.StateOpen: "open", gobreaker.StateHalfOpen: "half_open"}[b.State()]
		out = append(out, ProviderHealth{ProviderCode: h.ProviderCode, Healthy: h.Healthy, CircuitState: state,
			SuccessRatio10m: ratio, LastError: h.LastError, CheckedAt: h.CheckedAt})
	}
	return out, nil
}

// ---- reconciliation -----------------------------------------------------------

var (
	recoMismatches = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "provider_reconciliation_mismatches_total", Help: "Differences between our records and the supplier's, by kind.",
	}, []string{"provider", "kind"})
	recoLastRun = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "provider_reconciliation_last_run_timestamp_seconds", Help: "When the last reconciliation finished.",
	})
	recoErrors = promauto.NewCounter(prometheus.CounterOpts{
		Name: "provider_reconciliation_errors_total", Help: "Requests reconciliation could not check (supplier did not answer).",
	})
)

// Mismatch kinds. Every one is an alert: a person looks at it.
const (
	KindStatus      = "status_differs"   // our final status differs from the supplier's
	KindAmount      = "amount_differs"   // delivered amount differs from the order
	KindUnresolved  = "unresolved"       // still open at reconciliation time
	KindReview      = "needs_review"     // held for review and not yet resolved
	KindPhantom     = "unexpected_topup" // supplier topped up what we recorded as never sent / failed
	KindMissingThem = "missing_at_supplier"
)

// Reconcile compares every request sent in [from, to) with the supplier's
// own record. It changes nothing: differences are stored (append-only),
// counted and alerted on, and resolved by a person.
func (s *Service) Reconcile(ctx context.Context, from, to time.Time, trigger, by string) (RecoRun, error) {
	s.init()
	run := RecoRun{WindowFrom: from, WindowTo: to, Trigger: trigger, StartedBy: by, StartedAt: s.now()}
	id, err := s.Repo.StartRun(ctx, run)
	if err != nil {
		return RecoRun{}, err
	}
	run.ID = id
	reqs, err := s.Repo.RequestsCreatedBetween(ctx, from, to)
	if err != nil {
		return run, err
	}
	for _, r := range reqs {
		kind, theirs, details, err := s.compare(ctx, r)
		run.Checked++
		if err != nil {
			run.Errors++
			recoErrors.Inc()
			s.Log.WarnContext(ctx, "reconciliation could not check a request", "request_ref", r.RequestRef, "error", err)
			continue
		}
		if kind == "" {
			continue
		}
		run.Mismatches++
		recoMismatches.WithLabelValues(r.ProviderCode, kind).Inc()
		s.Log.ErrorContext(ctx, "reconciliation mismatch", "request_ref", r.RequestRef, "provider", r.ProviderCode,
			"kind", kind, "ours", r.Status, "theirs", theirs)
		if err := s.Repo.AddMismatch(ctx, Mismatch{RunID: id, RequestID: r.ID, RequestRef: r.RequestRef,
			ProviderCode: r.ProviderCode, Kind: kind, Ours: string(r.Status), Theirs: theirs, Details: details,
			CreatedAt: s.now()}); err != nil {
			return run, err
		}
	}
	now := s.now()
	run.FinishedAt = &now
	recoLastRun.Set(float64(now.Unix()))
	return run, s.Repo.FinishRun(ctx, id, run.Checked, run.Mismatches, run.Errors, now)
}

func (s *Service) compare(ctx context.Context, r domain.Request) (kind, theirs string, details map[string]any, err error) {
	if r.Status == domain.RequestPending {
		return "", "", nil, nil // not sent yet
	}
	p, ok := s.Providers[r.ProviderCode]
	if !ok {
		return "", "", nil, errors.New("supplier not configured")
	}
	cctx, cancel := context.WithTimeout(ctx, s.cfg.CallTimeout)
	res, err := p.GetOrderStatus(cctx, r.RequestRef)
	cancel()
	if err != nil {
		return "", "", nil, err
	}
	theirs = string(res.State)
	details = map[string]any{}
	if res.Delivered != nil {
		details["their_amount"] = res.Delivered.Amount
	}
	if r.DeliveredAmount != nil {
		details["our_amount"] = *r.DeliveredAmount
	}
	switch r.Status {
	case domain.RequestSucceeded:
		if res.State != domain.ResultSucceeded {
			return KindStatus, theirs, details, nil
		}
		if res.Delivered == nil || r.DeliveredAmount == nil || res.Delivered.Amount != *r.DeliveredAmount {
			return KindAmount, theirs, details, nil
		}
		return "", theirs, nil, nil
	case domain.RequestFailed:
		switch res.State {
		case domain.ResultSucceeded:
			// The most dangerous case: the customer got the top-up but the
			// order may be refunded. Must be stopped by a person.
			return KindPhantom, theirs, details, nil
		case domain.ResultProcessing:
			return KindStatus, theirs, details, nil
		}
		return "", theirs, nil, nil
	case domain.RequestNeedsReview:
		return KindReview, theirs, details, nil
	}
	if res.State == domain.ResultNotFound && r.Status == domain.RequestSent {
		return KindMissingThem, theirs, details, nil
	}
	return KindUnresolved, theirs, details, nil
}

// RunNightly reconciles the previous UTC day once a day from hour:00 UTC,
// and catches up nights missed while the service was down (up to
// nightly.CatchUpDays). The unique scheduled-run index makes it safe on
// many replicas.
func (s *Service) RunNightly(ctx context.Context, hour int) {
	// After a restart, report when the last run finished (not "never").
	if runs, err := s.Repo.Runs(ctx, 20); err == nil {
		for _, r := range runs {
			if r.FinishedAt != nil {
				recoLastRun.Set(float64(r.FinishedAt.Unix()))
				break
			}
		}
	}
	nightly.Run(ctx, s.now, hour, func(ctx context.Context, from, to time.Time) bool {
		run, err := s.Reconcile(ctx, from, to, "schedule", "system")
		switch {
		case errors.Is(err, ErrDuplicate):
			return true // already run (another replica, or before a restart)
		case err != nil:
			s.Log.Error("nightly reconciliation", "from", from, "error", err)
			return false // tried again next minute
		}
		s.Log.Info("nightly reconciliation finished", "from", from, "run_id", run.ID, "checked", run.Checked,
			"mismatches", run.Mismatches, "errors", run.Errors)
		return true
	})
}

func (s *Service) Runs(ctx context.Context, limit int) ([]RecoRun, error) {
	return s.Repo.Runs(ctx, limit)
}

func (s *Service) RunMismatches(ctx context.Context, id int64) ([]Mismatch, error) {
	return s.Repo.Mismatches(ctx, id)
}
