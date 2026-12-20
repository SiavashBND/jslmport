package config

import (
	"testing"
	"time"
)

func TestLoad(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://x")
	t.Setenv("RABBITMQ_URL", "amqp://x")
	c, err := Load()
	if err != nil || c.SMSProvider != "mock" || c.UnderReviewDelay != 10*time.Minute || c.MaxAttempts != 8 ||
		len(c.SMSLanguages) != 1 || c.SMSLanguages[0] != "en" || c.SupportPhone != DefaultSupportPhone {
		t.Fatalf("%+v %v", c, err)
	}
	for k, v := range map[string]string{
		"ENVIRONMENT": "prod", "SMS_PROVIDER": "acme", "UNDER_REVIEW_SMS_DELAY": "48h",
		"SEND_INTERVAL": "1ms", "SMS_MAX_ATTEMPTS": "0", "SMS_MAX_AGE": "1m",
		"SMS_LANGUAGES": "en,de", "SUPPORT_PHONE": " ",
	} {
		t.Run(k, func(t *testing.T) {
			t.Setenv(k, v)
			if _, err := Load(); err == nil {
				t.Fatalf("%s=%s accepted", k, v)
			}
		})
	}
	t.Setenv("SMS_LANGUAGES", " fa, en ,")
	if c, err := Load(); err != nil || len(c.SMSLanguages) != 2 || c.SMSLanguages[0] != "fa" {
		t.Fatalf("languages %v %v", c.SMSLanguages, err)
	}
	t.Setenv("SMS_LANGUAGES", ",")
	if _, err := Load(); err == nil {
		t.Fatal("no SMS language accepted")
	}
	t.Setenv("SMS_LANGUAGES", "en")
	t.Setenv("DATABASE_URL", "")
	if _, err := Load(); err == nil {
		t.Fatal("no database accepted")
	}
}
