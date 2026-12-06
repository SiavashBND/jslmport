package env

import (
	"testing"
	"time"
)

func TestEnv(t *testing.T) {
	t.Setenv("X_STR", "a")
	t.Setenv("X_INT", "7")
	t.Setenv("X_DUR", "3s")
	t.Setenv("X_BOOL", "true")
	if String("X_STR", "d") != "a" || String("X_NONE", "d") != "d" {
		t.Fatal("string")
	}
	if Int("X_INT", 1) != 7 || Int("X_STR", 1) != 1 {
		t.Fatal("int")
	}
	if Duration("X_DUR", 0) != 3*time.Second || !Bool("X_BOOL", false) {
		t.Fatal("dur/bool")
	}
	if _, err := Required("X_NONE"); err == nil {
		t.Fatal("required")
	}
}
