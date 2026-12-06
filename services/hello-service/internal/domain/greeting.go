// Package domain holds the (trivial) business rules of the hello service.
// It has no dependency on HTTP, DB or brokers.
package domain

import (
	"errors"
	"strings"
	"unicode/utf8"
)

var ErrNameTooLong = errors.New("name must be at most 64 characters")

type Greeting struct {
	Message string `json:"message"`
}

// Greet builds a greeting; an empty name greets the world.
func Greet(name string) (Greeting, error) {
	name = strings.TrimSpace(name)
	if utf8.RuneCountInString(name) > 64 {
		return Greeting{}, ErrNameTooLong
	}
	if name == "" {
		name = "world"
	}
	return Greeting{Message: "Hello, " + name + "!"}, nil
}
