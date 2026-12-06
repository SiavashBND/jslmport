package domain

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"math/big"
	"strings"
)

// GenerateOTP returns a uniformly random numeric code of the given length.
func GenerateOTP(length int) (string, error) {
	var b strings.Builder
	for i := 0; i < length; i++ {
		n, err := rand.Int(rand.Reader, big.NewInt(10))
		if err != nil {
			return "", err
		}
		b.WriteByte("0123456789"[n.Int64()])
	}
	return b.String(), nil
}

// HashOTP binds the code to the phone with a server-side pepper; only this
// hash is ever stored.
func HashOTP(pepper []byte, phone, code string) string {
	m := hmac.New(sha256.New, pepper)
	m.Write([]byte(phone))
	m.Write([]byte{0})
	m.Write([]byte(code))
	return hex.EncodeToString(m.Sum(nil))
}

// OTPCheck is the outcome of a verification attempt.
type OTPCheck int

const (
	OTPExpired OTPCheck = iota // no code (never sent, expired or consumed)
	OTPValid                   // correct; the code is consumed
	OTPInvalid                 // wrong; attempts remain
	OTPLocked                  // wrong and no attempts left; the code is deleted
)
