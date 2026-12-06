// Package httpclient is the HTTP client for internal service-to-service
// calls: per-request timeout, retries with exponential backoff + jitter for
// safe requests, and propagation of X-Request-ID, X-Correlation-ID and
// traceparent.
package httpclient

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"

	"github.com/siavashbnd/jslmport/shared/go/reqctx"
	"github.com/siavashbnd/jslmport/shared/go/retry"
)

type Options struct {
	Timeout time.Duration // per attempt; default 5s
	Retry   retry.Policy  // default retry.Default
	// Transport overrides the base transport (tests). It is still wrapped by otelhttp.
	Transport http.RoundTripper
}

type Client struct {
	hc    *http.Client
	retry retry.Policy
}

func New(o Options) *Client {
	if o.Timeout == 0 {
		o.Timeout = 5 * time.Second
	}
	if o.Retry == (retry.Policy{}) {
		o.Retry = retry.Default
	}
	base := o.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	return &Client{
		hc:    &http.Client{Timeout: o.Timeout, Transport: otelhttp.NewTransport(base)},
		retry: o.Retry,
	}
}

// Do sends req, retrying network errors and 429/502/503/504 responses when
// the request is safe to repeat: idempotent methods, or any method carrying
// an Idempotency-Key header. The body must be replayable (set GetBody, which
// http.NewRequest does for bytes/strings readers).
func (c *Client) Do(req *http.Request) (*http.Response, error) {
	ctx := req.Context()
	if v := reqctx.RequestID(ctx); v != "" && req.Header.Get(reqctx.HeaderRequestID) == "" {
		req.Header.Set(reqctx.HeaderRequestID, v)
	}
	if v := reqctx.CorrelationID(ctx); v != "" && req.Header.Get(reqctx.HeaderCorrelationID) == "" {
		req.Header.Set(reqctx.HeaderCorrelationID, v)
	}
	canRetry := isIdempotent(req)
	var lastErr error
	for attempt := 0; ; attempt++ {
		r := req
		if attempt > 0 {
			var err error
			if r, err = rewind(req); err != nil {
				return nil, err
			}
		}
		resp, err := c.hc.Do(r)
		retryable := err != nil && ctx.Err() == nil
		if err == nil && isRetryableStatus(resp.StatusCode) {
			retryable = true
			lastErr = fmt.Errorf("upstream status %d", resp.StatusCode)
		} else if err != nil {
			lastErr = err
		}
		if !retryable || !canRetry || attempt >= c.retry.MaxRetries {
			return resp, err
		}
		if resp != nil {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
			_ = resp.Body.Close()
		}
		t := time.NewTimer(c.retry.Backoff(attempt + 1))
		select {
		case <-ctx.Done():
			t.Stop()
			return nil, errors.Join(ctx.Err(), lastErr)
		case <-t.C:
		}
	}
}

func rewind(req *http.Request) (*http.Request, error) {
	r := req.Clone(req.Context())
	if req.Body != nil && req.Body != http.NoBody {
		if req.GetBody == nil {
			return nil, errors.New("httpclient: request body is not replayable")
		}
		b, err := req.GetBody()
		if err != nil {
			return nil, err
		}
		r.Body = b
	}
	return r, nil
}

func isIdempotent(r *http.Request) bool {
	switch r.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions, http.MethodPut, http.MethodDelete:
		return true
	}
	return r.Header.Get("Idempotency-Key") != ""
}

func isRetryableStatus(code int) bool {
	return code == http.StatusTooManyRequests || code == http.StatusBadGateway ||
		code == http.StatusServiceUnavailable || code == http.StatusGatewayTimeout
}

// NewJSONRequest builds a request with a replayable JSON body.
func NewJSONRequest(ctx context.Context, method, url string, body []byte) (*http.Request, error) {
	var rdr io.Reader
	if body != nil {
		rdr = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, rdr)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return req, nil
}
