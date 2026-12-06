package app

import (
	"errors"

	"github.com/siavashbnd/jslmport/services/catalog-service/internal/domain"
	"github.com/siavashbnd/jslmport/shared/go/apperr"
)

// Catalog error codes (CLAUDE.md §5).
const (
	CodeOperatorNotDetected = "OPERATOR_NOT_DETECTED"
	CodeOperatorNotFound    = "OPERATOR_NOT_FOUND"
	CodeCategoryNotFound    = "CATEGORY_NOT_FOUND"
)

// ErrDuplicateCode is returned by repositories when a product code is taken.
var ErrDuplicateCode = errors.New("duplicate product code")

func errProductNotFound() *apperr.Error { return apperr.NotFound("product not found") }

func errOperatorNotDetected() *apperr.Error {
	return apperr.BusinessRule(CodeOperatorNotDetected, "no active operator serves this number")
}

func errInvalidMSISDN() *apperr.Error {
	return apperr.Validation("invalid recipient number", map[string]any{"msisdn": "must be an Afghan mobile number, e.g. +93791234567"})
}

// fieldErrors converts domain validation errors to a 400 response.
func fieldErrors(err error) error {
	var fe domain.FieldErrors
	if errors.As(err, &fe) {
		details := make(map[string]any, len(fe))
		for k, v := range fe {
			details[k] = v
		}
		return apperr.Validation("invalid product", details)
	}
	return err
}

func errDuplicateCode() *apperr.Error {
	return apperr.Conflict("a product with this code already exists")
}
