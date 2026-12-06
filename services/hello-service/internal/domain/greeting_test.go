package domain

import (
	"errors"
	"strings"
	"testing"
)

func TestGreet(t *testing.T) {
	tests := []struct {
		name, in, want string
		err            error
	}{
		{"empty", "", "Hello, world!", nil},
		{"trim", "  Ali ", "Hello, Ali!", nil},
		{"persian", "سیاوش", "Hello, سیاوش!", nil},
		{"too long", strings.Repeat("a", 65), "", ErrNameTooLong},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g, err := Greet(tt.in)
			if !errors.Is(err, tt.err) || g.Message != tt.want {
				t.Fatalf("got %q,%v want %q,%v", g.Message, err, tt.want, tt.err)
			}
		})
	}
}
