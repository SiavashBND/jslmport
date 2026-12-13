// Package redisstore keeps OTP codes and session revocations in Redis.
package redisstore

import (
	"context"
	"errors"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/siavashbnd/jslmport/services/identity-service/internal/domain"
)

// OTPStore: hash `otp:{phone}` with fields h (code hash) and a (attempts).
type OTPStore struct{ Client *redis.Client }

func otpKey(phone string) string { return "otp:" + phone }

func (s OTPStore) Save(ctx context.Context, phone, hash string, ttl time.Duration) error {
	_, err := s.Client.TxPipelined(ctx, func(p redis.Pipeliner) error {
		p.Del(ctx, otpKey(phone))
		p.HSet(ctx, otpKey(phone), "h", hash, "a", 0)
		p.PExpire(ctx, otpKey(phone), ttl)
		return nil
	})
	return err
}

// The whole check runs atomically in Redis, so two concurrent correct
// submissions cannot both succeed and attempts cannot be under-counted.
var checkScript = redis.NewScript(`
local h = redis.call('HGET', KEYS[1], 'h')
if not h then return {0, 0} end
local a = redis.call('HINCRBY', KEYS[1], 'a', 1)
if h == ARGV[1] then redis.call('DEL', KEYS[1]); return {1, a} end
if a >= tonumber(ARGV[2]) then redis.call('DEL', KEYS[1]); return {3, a} end
return {2, a}
`)

func (s OTPStore) Check(ctx context.Context, phone, hash string, maxAttempts int) (domain.OTPCheck, int, error) {
	res, err := checkScript.Run(ctx, s.Client, []string{otpKey(phone)}, hash, maxAttempts).Int64Slice()
	if err != nil {
		return domain.OTPExpired, 0, err
	}
	results := map[int64]domain.OTPCheck{0: domain.OTPExpired, 1: domain.OTPValid, 2: domain.OTPInvalid, 3: domain.OTPLocked}
	r, ok := results[res[0]]
	if !ok {
		return domain.OTPExpired, 0, errors.New("unexpected otp script result")
	}
	return r, int(res[1]), nil
}

// Revocations: `revoked:sid:{id}` lives as long as an access token can.
type Revocations struct{ Client *redis.Client }

func (r Revocations) Revoke(ctx context.Context, sid string, ttl time.Duration) error {
	return r.Client.Set(ctx, "revoked:sid:"+sid, 1, ttl).Err()
}

func (r Revocations) IsRevoked(ctx context.Context, sid string) (bool, error) {
	n, err := r.Client.Exists(ctx, "revoked:sid:"+sid).Result()
	return n == 1, err
}

// Locks: `lock:{key}` with a TTL.
type Locks struct{ Client *redis.Client }

func (l Locks) Lock(ctx context.Context, key string, ttl time.Duration) error {
	return l.Client.Set(ctx, "lock:"+key, 1, ttl).Err()
}

func (l Locks) LockedFor(ctx context.Context, key string) (time.Duration, error) {
	d, err := l.Client.PTTL(ctx, "lock:"+key).Result()
	if err != nil {
		return 0, err
	}
	if d < 0 {
		return 0, nil
	}
	return d, nil
}
