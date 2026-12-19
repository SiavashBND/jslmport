package config

import (
	"testing"
	"time"
)

func TestLoad(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://x")
	t.Setenv("RABBITMQ_URL", "amqp://x")
	c, err := Load()
	if err != nil || c.SMSProvider != "mock" || c.UnderReviewDelay != 10*time.Minute || c.MaxAttempts != 8 {
		t.Fatalf("%+v %v", c, err)
	}
	for k, v := range map[string]string{
		"ENVIRONMENT": "prod", "SMS_PROVIDER": "acme", "UNDER_REVIEW_SMS_DELAY": "48h",
		"SEND_INTERVAL": "1ms", "SMS_MAX_ATTEMPTS": "0", "SMS_MAX_AGE": "1m",
	} {
		t.Run(k, func(t *testing.T) {
			t.Setenv(k, v)
			if _, err := Load(); err == nil {
				t.Fatalf("%s=%s accepted", k, v)
			}
		})
	}
	t.Setenv("DATABASE_URL", "")
	if _, err := Load(); err == nil {
		t.Fatal("no database accepted")
	}
}
