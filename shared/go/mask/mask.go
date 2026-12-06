// Package mask redacts sensitive values before they reach logs.
package mask

import (
	"strings"
	"unicode"
)

const redacted = "[REDACTED]"

// Phone masks an E.164 phone number keeping the country/operator prefix and
// the last four digits: +989121234567 -> +98912***4567.
func Phone(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	r := []rune(p)
	switch {
	case len(r) >= 11:
		return string(r[:6]) + "***" + string(r[len(r)-4:])
	case len(r) > 4:
		return "***" + string(r[len(r)-4:])
	default:
		return "***"
	}
}

// Card masks a card number (PAN) keeping the first six and last four digits.
func Card(pan string) string {
	digits := make([]rune, 0, len(pan))
	for _, c := range pan {
		if unicode.IsDigit(c) {
			digits = append(digits, c)
		}
	}
	if len(digits) < 10 {
		return redacted
	}
	return string(digits[:6]) + strings.Repeat("*", len(digits)-10) + string(digits[len(digits)-4:])
}

// Secret fully redacts tokens, passwords and API keys.
func Secret(string) string { return redacted }

// sensitiveKeys are attribute/field names that are masked automatically.
var phoneKeys = map[string]bool{"phone": true, "phone_e164": true, "msisdn": true, "recipient_msisdn": true, "mobile": true}

var secretKeys = []string{"password", "secret", "token", "api_key", "apikey", "authorization", "otp", "code_hash", "cvv", "cvv2", "pin"}

var cardKeys = map[string]bool{"card": true, "card_number": true, "pan": true}

// Value masks v according to the field name key. It returns v unchanged when
// the key is not considered sensitive.
func Value(key, v string) string {
	k := strings.ToLower(key)
	if phoneKeys[k] {
		return Phone(v)
	}
	if cardKeys[k] {
		return Card(v)
	}
	for _, s := range secretKeys {
		if strings.Contains(k, s) {
			return redacted
		}
	}
	return v
}

// IsSensitive reports whether a field name is masked by Value.
func IsSensitive(key string) bool {
	return Value(key, "x-probe-value") != "x-probe-value"
}

// Map returns a deep copy of m with sensitive fields masked. Useful for
// redacting raw provider/gateway payloads before storing or logging them.
func Map(m map[string]any) map[string]any {
	if m == nil {
		return nil
	}
	out := make(map[string]any, len(m))
	for k, v := range m {
		switch t := v.(type) {
		case string:
			out[k] = Value(k, t)
		case map[string]any:
			out[k] = Map(t)
		case []any:
			arr := make([]any, len(t))
			for i, e := range t {
				if mm, ok := e.(map[string]any); ok {
					arr[i] = Map(mm)
				} else if s, ok := e.(string); ok {
					arr[i] = Value(k, s)
				} else {
					arr[i] = e
				}
			}
			out[k] = arr
		default:
			if IsSensitive(k) && v != nil {
				out[k] = redacted
			} else {
				out[k] = v
			}
		}
	}
	return out
}
