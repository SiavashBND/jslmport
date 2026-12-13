package app

import (
	"net/http"

	"github.com/siavashbnd/jslmport/shared/go/apperr"
)

// Domain error codes exposed by identity-service.
var (
	ErrInvalidPhone        = apperr.Validation("invalid mobile number", map[string]any{"field": "phone"})
	ErrCountryNotSupported = apperr.BusinessRule("COUNTRY_NOT_SUPPORTED", "phone numbers of this country are not supported")
	ErrOTPExpired          = apperr.BusinessRule("OTP_EXPIRED", "code expired or not requested; request a new code")
	ErrOTPInvalid          = apperr.BusinessRule("OTP_INVALID", "the code is not correct")
	ErrOTPAttemptsExceeded = apperr.BusinessRule("OTP_ATTEMPTS_EXCEEDED", "too many wrong attempts; request a new code")
	ErrUserBlocked         = apperr.New(http.StatusForbidden, "USER_BLOCKED", "this account is blocked")
	ErrInvalidRefreshToken = apperr.New(http.StatusUnauthorized, "INVALID_REFRESH_TOKEN", "refresh token is invalid or expired")
	ErrRefreshTokenReused  = apperr.New(http.StatusUnauthorized, "REFRESH_TOKEN_REUSED", "refresh token was already used; session revoked")
	ErrTemporarilyLocked   = apperr.New(http.StatusTooManyRequests, "LOGIN_TEMPORARILY_LOCKED", "too many wrong codes; try again later")
	ErrRegistrationLimited = apperr.New(http.StatusTooManyRequests, "REGISTRATION_LIMITED", "too many new accounts from this device or network")
	ErrTooManyAddresses    = apperr.BusinessRule("TOO_MANY_ADDRESSES", "address limit reached")
)
