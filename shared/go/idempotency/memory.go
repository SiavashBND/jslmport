package idempotency

import (
	"context"
	"sync"
	"time"
)

// MemoryStore is an in-process Store for tests and local tools.
type MemoryStore struct {
	mu   sync.Mutex
	recs map[string]*memRec
	now  func() time.Time
}

type memRec struct {
	Record
	expires time.Time
}

func NewMemoryStore() *MemoryStore {
	return &MemoryStore{recs: map[string]*memRec{}, now: time.Now}
}

func (m *MemoryStore) Reserve(_ context.Context, scope, key, hash string, ttl time.Duration) (*Record, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	id := scope + "\x00" + key
	if r, ok := m.recs[id]; ok && m.now().Before(r.expires) {
		c := r.Record
		return &c, nil
	}
	m.recs[id] = &memRec{Record: Record{Scope: scope, Key: key, RequestHash: hash, CreatedAt: m.now()}, expires: m.now().Add(ttl)}
	return nil, nil
}

func (m *MemoryStore) Complete(_ context.Context, scope, key string, status int, ct string, body []byte, ttl time.Duration) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.recs[scope+"\x00"+key]
	if !ok {
		return ErrNotReserved
	}
	r.Completed, r.StatusCode, r.ContentType = true, status, ct
	r.Body = append([]byte(nil), body...)
	r.expires = m.now().Add(ttl)
	return nil
}

func (m *MemoryStore) Release(_ context.Context, scope, key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	id := scope + "\x00" + key
	if r, ok := m.recs[id]; ok && !r.Completed {
		delete(m.recs, id)
	}
	return nil
}

func (m *MemoryStore) Get(_ context.Context, scope, key string) (*Record, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if r, ok := m.recs[scope+"\x00"+key]; ok && m.now().Before(r.expires) {
		c := r.Record
		return &c, nil
	}
	return nil, nil
}
