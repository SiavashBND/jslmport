package mask

import "testing"

func TestPhone(t *testing.T) {
	cases := map[string]string{
		"+989121234567": "+98912***4567",
		"+93791234567":  "+93791***4567",
		"12345":         "***2345",
		"123":           "***",
		"":              "",
	}
	for in, want := range cases {
		if got := Phone(in); got != want {
			t.Errorf("Phone(%q)=%q want %q", in, got, want)
		}
	}
}

func TestCard(t *testing.T) {
	if got := Card("6037-9911-2345-6789"); got != "603799******6789" {
		t.Fatalf("got %q", got)
	}
	if got := Card("123"); got != redacted {
		t.Fatalf("got %q", got)
	}
}

func TestValueAndMap(t *testing.T) {
	if Value("Authorization", "Bearer abc") != redacted {
		t.Fatal("authorization not masked")
	}
	if Value("provider_api_key", "k") != redacted {
		t.Fatal("api key not masked")
	}
	if Value("name", "Ali") != "Ali" {
		t.Fatal("name masked")
	}
	m := Map(map[string]any{
		"msisdn": "+93791234567",
		"nested": map[string]any{"token": "t", "ok": 1},
		"list":   []any{map[string]any{"password": "p"}},
		"pin":    1234,
	})
	if m["msisdn"] != "+93791***4567" || m["nested"].(map[string]any)["token"] != redacted ||
		m["list"].([]any)[0].(map[string]any)["password"] != redacted || m["pin"] != redacted {
		t.Fatalf("unexpected %v", m)
	}
}
