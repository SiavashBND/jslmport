// Package sms holds the SMS providers. Only the mock exists until a real
// Iranian SMS provider is contracted (M1.11); the service refuses to start
// with the mock in prod.
package sms

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/siavashbnd/jslmport/services/notification-service/internal/app"
)

// Message is what the mock "delivered" (dev inbox).
type Message struct {
	ID     string    `json:"id"`
	To     string    `json:"to"`
	Text   string    `json:"text"`
	Ref    string    `json:"ref"`
	SentAt time.Time `json:"sent_at"`
}

// Mock keeps the last messages per number in memory and simulates failures
// by the last four digits of the number:
//
//	…9990  the number is invalid (permanent)
//	…9991  the provider is down for the first 2 attempts of each message
type Mock struct {
	mu     sync.Mutex
	byTo   map[string][]Message
	byRef  map[string]string // ref -> id: a resent ref is not delivered twice
	tries  map[string]int
	nextID int
	Now    func() time.Time
}

var _ app.SMSSender = (*Mock)(nil)

func NewMock() *Mock {
	return &Mock{byTo: map[string][]Message{}, byRef: map[string]string{}, tries: map[string]int{}}
}

// ErrUnavailable is the mock's transient failure.
var ErrUnavailable = errors.New("mock sms: provider unavailable")

func (m *Mock) Send(ctx context.Context, s app.SMS) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if id, ok := m.byRef[s.Ref]; ok && s.Ref != "" {
		return id, nil
	}
	switch {
	case strings.HasSuffix(s.To, "9990"):
		return "", fmt.Errorf("%w: mock sms: invalid number", app.ErrPermanent)
	case strings.HasSuffix(s.To, "9991"):
		m.tries[s.Ref]++
		if m.tries[s.Ref] <= 2 {
			return "", ErrUnavailable
		}
	}
	now := time.Now().UTC()
	if m.Now != nil {
		now = m.Now()
	}
	m.nextID++
	id := fmt.Sprintf("mock-%d", m.nextID)
	list := append(m.byTo[s.To], Message{ID: id, To: s.To, Text: s.Text, Ref: s.Ref, SentAt: now})
	if len(list) > 50 {
		list = list[len(list)-50:]
	}
	m.byTo[s.To] = list
	if s.Ref != "" {
		m.byRef[s.Ref] = id
	}
	return id, nil
}

// Inbox returns the messages sent to a number, oldest first.
func (m *Mock) Inbox(to string) []Message {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]Message(nil), m.byTo[to]...)
}
