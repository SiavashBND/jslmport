// Package sms contains SMS adapters. MVP: a mock that keeps messages in Redis
// for 10 minutes so dev tools and E2E tests can read the code. The real
// Iranian SMS provider adapter is added in M1.11.
package sms

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	"github.com/redis/go-redis/v9"
)

// Message as stored by the mock.
type Message struct {
	Phone  string    `json:"phone"`
	Text   string    `json:"text"`
	SentAt time.Time `json:"sent_at"`
}

// Mock never sends anything. It is refused in production by config.
type Mock struct {
	Client *redis.Client
	Log    *slog.Logger
}

func inboxKey(phone string) string { return "dev:sms:" + phone }

func (m Mock) Send(ctx context.Context, phone, text string) error {
	b, err := json.Marshal(Message{Phone: phone, Text: text, SentAt: time.Now().UTC()})
	if err != nil {
		return err
	}
	if err := m.Client.Set(ctx, inboxKey(phone), b, 10*time.Minute).Err(); err != nil {
		return err
	}
	m.Log.InfoContext(ctx, "mock sms stored (not sent)", "phone", phone) // text holds the code: never logged
	return nil
}

// Last returns the last message sent to phone (dev only).
func (m Mock) Last(ctx context.Context, phone string) (*Message, error) {
	b, err := m.Client.Get(ctx, inboxKey(phone)).Bytes()
	if errors.Is(err, redis.Nil) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var msg Message
	return &msg, json.Unmarshal(b, &msg)
}
