package app

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/siavashbnd/jslmport/services/identity-service/internal/domain"
	"github.com/siavashbnd/jslmport/shared/go/events"
	"github.com/siavashbnd/jslmport/shared/go/ratelimit"
)

// ---- OTP store ------------------------------------------------------------

type otpEntry struct {
	hash     string
	attempts int
	expires  time.Time
}

type fakeOTP struct {
	mu  sync.Mutex
	m   map[string]*otpEntry
	now func() time.Time
}

func (f *fakeOTP) Save(_ context.Context, phone, hash string, ttl time.Duration) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.m[phone] = &otpEntry{hash: hash, expires: f.now().Add(ttl)}
	return nil
}

func (f *fakeOTP) Check(_ context.Context, phone, hash string, max int) (domain.OTPCheck, int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	e, ok := f.m[phone]
	if !ok || f.now().After(e.expires) {
		return domain.OTPExpired, 0, nil
	}
	e.attempts++
	if e.hash == hash {
		delete(f.m, phone)
		return domain.OTPValid, e.attempts, nil
	}
	if e.attempts >= max {
		delete(f.m, phone)
		return domain.OTPLocked, e.attempts, nil
	}
	return domain.OTPInvalid, e.attempts, nil
}

// ---- rate limiter -----------------------------------------------------------

type fakeLimiter struct {
	mu   sync.Mutex
	hits map[string][]time.Time
	now  func() time.Time
}

func (f *fakeLimiter) Allow(_ context.Context, subject string, limits ...ratelimit.Limit) (ratelimit.Result, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, l := range limits {
		k := l.Name + subject
		var recent []time.Time
		for _, t := range f.hits[k] {
			if f.now().Sub(t) < l.Window {
				recent = append(recent, t)
			}
		}
		recent = append(recent, f.now())
		f.hits[k] = recent
		if len(recent) > l.Max {
			return ratelimit.Result{Limit: l, RetryAfter: l.Window - f.now().Sub(recent[0])}, nil
		}
	}
	return ratelimit.Result{Allowed: true}, nil
}

type fakeLocks struct {
	mu  sync.Mutex
	m   map[string]time.Time
	now func() time.Time
}

func (f *fakeLocks) Lock(_ context.Context, key string, ttl time.Duration) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.m[key] = f.now().Add(ttl)
	return nil
}

func (f *fakeLocks) LockedFor(_ context.Context, key string) (time.Duration, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if d := f.m[key].Sub(f.now()); d > 0 {
		return d, nil
	}
	return 0, nil
}

// ---- SMS / revocations / tokens ---------------------------------------------

type fakeSMS struct {
	mu   sync.Mutex
	sent map[string]string
	fail bool
}

func (f *fakeSMS) Send(_ context.Context, phone, text string) error {
	if f.fail {
		return fmt.Errorf("provider down")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent[phone] = text
	return nil
}

func (f *fakeSMS) code(phone string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	t := f.sent[phone]
	for i := 0; i+6 <= len(t); i++ {
		c := t[i : i+6]
		if isDigits(c) {
			return c
		}
	}
	return ""
}

func isDigits(s string) bool {
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

type fakeRevocations struct{ m sync.Map }

func (f *fakeRevocations) Revoke(_ context.Context, sid string, _ time.Duration) error {
	f.m.Store(sid, true)
	return nil
}
func (f *fakeRevocations) IsRevoked(_ context.Context, sid string) (bool, error) {
	_, ok := f.m.Load(sid)
	return ok, nil
}

type fakeTokens struct{}

func (fakeTokens) IssueAccess(u domain.User, sid uuid.UUID, roles []string) (AccessToken, error) {
	return AccessToken{Token: "access:" + u.ID.String() + ":" + sid.String() + ":" + fmt.Sprint(roles), ExpiresIn: 15 * time.Minute}, nil
}

// ---- repository --------------------------------------------------------------

type outboxRow struct {
	rk  string
	env events.Envelope
}

type repoState struct {
	users     map[uuid.UUID]domain.User
	roles     map[uuid.UUID][]string
	devices   map[string]domain.Device
	sessions  map[uuid.UUID]*domain.Session
	refresh   map[string]*domain.RefreshToken
	profiles  map[uuid.UUID]domain.Profile
	addresses []domain.Address
	outbox    []outboxRow
}

func (s *repoState) clone() *repoState {
	c := &repoState{
		users: map[uuid.UUID]domain.User{}, roles: map[uuid.UUID][]string{}, devices: map[string]domain.Device{},
		sessions: map[uuid.UUID]*domain.Session{}, refresh: map[string]*domain.RefreshToken{},
		profiles: map[uuid.UUID]domain.Profile{}, addresses: slices.Clone(s.addresses), outbox: slices.Clone(s.outbox),
	}
	for k, v := range s.users {
		c.users[k] = v
	}
	for k, v := range s.roles {
		c.roles[k] = slices.Clone(v)
	}
	for k, v := range s.devices {
		c.devices[k] = v
	}
	for k, v := range s.sessions {
		cp := *v
		c.sessions[k] = &cp
	}
	for k, v := range s.refresh {
		cp := *v
		c.refresh[k] = &cp
	}
	for k, v := range s.profiles {
		c.profiles[k] = v
	}
	return c
}

// fakeRepo implements Repository with copy-on-write transactions.
type fakeRepo struct {
	mu  sync.Mutex
	st  *repoState
	now func() time.Time
}

func newFakeRepo(now func() time.Time) *fakeRepo {
	return &fakeRepo{st: (&repoState{}).clone(), now: now}
}

type txView struct {
	st  *repoState
	now func() time.Time
}

func (*fakeRepo) ListUsers(context.Context, *UserCursor, int) ([]domain.User, error) { return nil, nil }

func (*txView) ListUsers(context.Context, *UserCursor, int) ([]domain.User, error) { return nil, nil }

func (r *fakeRepo) Tx(ctx context.Context, fn func(TxRepo) error) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	work := r.st.clone()
	if err := fn(&txView{st: work, now: r.now}); err != nil {
		return err
	}
	r.st = work
	return nil
}

func (r *fakeRepo) view() *txView { return &txView{st: r.st, now: r.now} }

// Non-transactional calls go straight to the committed state.
func (r *fakeRepo) UserByPhone(ctx context.Context, p string) (*domain.User, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.view().UserByPhone(ctx, p)
}
func (r *fakeRepo) UserByID(ctx context.Context, id uuid.UUID) (*domain.User, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.view().UserByID(ctx, id)
}
func (r *fakeRepo) CreateUser(ctx context.Context, u domain.User) error {
	return r.Tx(ctx, func(t TxRepo) error { return t.CreateUser(ctx, u) })
}
func (r *fakeRepo) AssignRole(ctx context.Context, id uuid.UUID, role string) error {
	return r.Tx(ctx, func(t TxRepo) error { return t.AssignRole(ctx, id, role) })
}
func (r *fakeRepo) RolesAndPermissions(ctx context.Context, id uuid.UUID) ([]string, []string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.view().RolesAndPermissions(ctx, id)
}
func (r *fakeRepo) UpsertDevice(ctx context.Context, id uuid.UUID, in domain.DeviceInput) (d domain.Device, err error) {
	err = r.Tx(ctx, func(t TxRepo) error { d, err = t.UpsertDevice(ctx, id, in); return err })
	return
}
func (r *fakeRepo) CreateSession(ctx context.Context, s domain.Session, h string) error {
	return r.Tx(ctx, func(t TxRepo) error { return t.CreateSession(ctx, s, h) })
}
func (r *fakeRepo) RefreshTokenForUpdate(ctx context.Context, h string) (*domain.RefreshToken, *domain.Session, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.view().RefreshTokenForUpdate(ctx, h)
}
func (r *fakeRepo) MarkRefreshUsed(ctx context.Context, h string) error {
	return r.Tx(ctx, func(t TxRepo) error { return t.MarkRefreshUsed(ctx, h) })
}
func (r *fakeRepo) RotateRefresh(ctx context.Context, sid uuid.UUID, h string, exp time.Time) error {
	return r.Tx(ctx, func(t TxRepo) error { return t.RotateRefresh(ctx, sid, h, exp) })
}
func (r *fakeRepo) RevokeSession(ctx context.Context, sid uuid.UUID, reason string) error {
	return r.Tx(ctx, func(t TxRepo) error { return t.RevokeSession(ctx, sid, reason) })
}
func (r *fakeRepo) GetProfile(ctx context.Context, id uuid.UUID) (*domain.Profile, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.view().GetProfile(ctx, id)
}
func (r *fakeRepo) SaveProfile(ctx context.Context, p domain.Profile) error {
	return r.Tx(ctx, func(t TxRepo) error { return t.SaveProfile(ctx, p) })
}
func (r *fakeRepo) ListAddresses(ctx context.Context, id uuid.UUID) ([]domain.Address, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.view().ListAddresses(ctx, id)
}
func (r *fakeRepo) CountAddresses(ctx context.Context, id uuid.UUID) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.view().CountAddresses(ctx, id)
}
func (r *fakeRepo) CreateAddress(ctx context.Context, a domain.Address) error {
	return r.Tx(ctx, func(t TxRepo) error { return t.CreateAddress(ctx, a) })
}
func (r *fakeRepo) Enqueue(ctx context.Context, rk string, e events.Envelope) error {
	return r.Tx(ctx, func(t TxRepo) error { return t.Enqueue(ctx, rk, e) })
}

func (t *txView) UserByPhone(_ context.Context, p string) (*domain.User, error) {
	for _, u := range t.st.users {
		if u.Phone == p {
			return &u, nil
		}
	}
	return nil, nil
}
func (t *txView) UserByID(_ context.Context, id uuid.UUID) (*domain.User, error) {
	if u, ok := t.st.users[id]; ok {
		return &u, nil
	}
	return nil, nil
}
func (t *txView) CreateUser(_ context.Context, u domain.User) error {
	t.st.users[u.ID] = u
	return nil
}
func (t *txView) AssignRole(_ context.Context, id uuid.UUID, role string) error {
	t.st.roles[id] = append(t.st.roles[id], role)
	return nil
}
func (t *txView) RolesAndPermissions(_ context.Context, id uuid.UUID) ([]string, []string, error) {
	return slices.Clone(t.st.roles[id]), []string{"orders:create"}, nil
}
func (t *txView) UpsertDevice(_ context.Context, uid uuid.UUID, in domain.DeviceInput) (domain.Device, error) {
	k := uid.String() + in.DeviceID
	d, ok := t.st.devices[k]
	if !ok {
		d = domain.Device{ID: uuid.New(), UserID: uid, DeviceID: in.DeviceID}
	}
	d.Name, d.Platform = in.Name, in.Platform
	t.st.devices[k] = d
	return d, nil
}
func (t *txView) CreateSession(_ context.Context, s domain.Session, h string) error {
	t.st.sessions[s.ID] = &s
	t.st.refresh[h] = &domain.RefreshToken{Hash: h, SessionID: s.ID, ExpiresAt: s.ExpiresAt}
	return nil
}
func (t *txView) RefreshTokenForUpdate(_ context.Context, h string) (*domain.RefreshToken, *domain.Session, error) {
	tok, ok := t.st.refresh[h]
	if !ok {
		return nil, nil, nil
	}
	tc, sc := *tok, *t.st.sessions[tok.SessionID]
	return &tc, &sc, nil
}
func (t *txView) MarkRefreshUsed(_ context.Context, h string) error {
	n := t.now()
	t.st.refresh[h].UsedAt = &n
	return nil
}
func (t *txView) RotateRefresh(_ context.Context, sid uuid.UUID, h string, exp time.Time) error {
	t.st.refresh[h] = &domain.RefreshToken{Hash: h, SessionID: sid, ExpiresAt: exp}
	t.st.sessions[sid].ExpiresAt = exp
	return nil
}
func (t *txView) RevokeSession(_ context.Context, sid uuid.UUID, _ string) error {
	if s, ok := t.st.sessions[sid]; ok && s.RevokedAt == nil {
		n := t.now()
		s.RevokedAt = &n
	}
	return nil
}
func (t *txView) GetProfile(_ context.Context, id uuid.UUID) (*domain.Profile, error) {
	if p, ok := t.st.profiles[id]; ok {
		return &p, nil
	}
	return nil, nil
}
func (t *txView) SaveProfile(_ context.Context, p domain.Profile) error {
	t.st.profiles[p.UserID] = p
	return nil
}
func (t *txView) ListAddresses(_ context.Context, id uuid.UUID) ([]domain.Address, error) {
	var out []domain.Address
	for _, a := range t.st.addresses {
		if a.UserID == id {
			out = append(out, a)
		}
	}
	return out, nil
}
func (t *txView) CountAddresses(ctx context.Context, id uuid.UUID) (int, error) {
	l, _ := t.ListAddresses(ctx, id)
	return len(l), nil
}
func (t *txView) CreateAddress(_ context.Context, a domain.Address) error {
	t.st.addresses = append(t.st.addresses, a)
	return nil
}
func (t *txView) Enqueue(_ context.Context, rk string, e events.Envelope) error {
	t.st.outbox = append(t.st.outbox, outboxRow{rk, e})
	return nil
}

func (r *fakeRepo) userCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.st.users)
}
