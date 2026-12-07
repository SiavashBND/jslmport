// Package contracttest validates real HTTP responses against the OpenAPI
// contracts in contracts/openapi (CLAUDE.md §8, contract tests). Test-only.
package contracttest

import (
	"bytes"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/pb33f/libopenapi"
	validator "github.com/pb33f/libopenapi-validator"
	"github.com/pb33f/libopenapi/datamodel"
)

// Contract checks responses against one service's OpenAPI document.
type Contract struct{ v validator.Validator }

// Load finds contracts/openapi/<file> by walking up from the working
// directory, so tests can live at any depth in a service.
func Load(t *testing.T, file string) *Contract {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		cand := filepath.Join(dir, "contracts", "openapi")
		if _, err := os.Stat(filepath.Join(cand, file)); err == nil {
			dir = cand
			break
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatalf("contracts/openapi/%s not found", file)
		}
		dir = parent
	}
	spec, err := os.ReadFile(filepath.Join(dir, file)) //nolint:gosec // G304: test-only, path from the test itself
	if err != nil {
		t.Fatal(err)
	}
	doc, err := libopenapi.NewDocumentWithConfiguration(spec, &datamodel.DocumentConfiguration{
		BasePath: dir, AllowFileReferences: true, ExtractRefsSequentially: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	v, errs := validator.NewValidator(doc)
	if len(errs) > 0 {
		t.Fatalf("validator: %v", errs)
	}
	return &Contract{v: v}
}

// Check validates a response whose body was already read into raw. The
// request is matched by method and path against the contract's paths.
func (c *Contract) Check(t *testing.T, req *http.Request, res *http.Response, raw []byte) {
	t.Helper()
	// Never sent: only matched against the contract's paths.
	cr, _ := http.NewRequestWithContext(req.Context(), req.Method, "http://localhost:8080"+req.URL.RequestURI(), nil) //nolint:gosec // G704: not sent
	cr.Header = req.Header
	res.Body = io.NopCloser(bytes.NewReader(raw))
	if ok, errs := c.v.ValidateHttpResponse(cr, res); !ok {
		for _, ve := range errs {
			t.Errorf("contract violation %s %s -> %d: %s %s", req.Method, req.URL.Path, res.StatusCode, ve.Message, ve.Reason)
			for _, se := range ve.SchemaValidationErrors {
				t.Errorf("   %s: %s", se.FieldPath, se.Reason)
			}
		}
	}
}
