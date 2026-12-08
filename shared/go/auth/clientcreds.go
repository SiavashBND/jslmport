package auth

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"time"
)

// Doer sends HTTP requests (http.Client, httpclient.Client).
type Doer interface {
	Do(*http.Request) (*http.Response, error)
}

// ClientCredentials fetches and caches a service token from identity-service
// (POST /internal/v1/auth/token). The token is refreshed once 80% of its
// lifetime has passed, so callers never send an almost-expired token.
type ClientCredentials struct {
	URL          string // e.g. http://identity-service:8101/internal/v1/auth/token
	ClientID     string
	ClientSecret string
	Scopes       []string
	HTTP         Doer
	Now          func() time.Time

	mu      sync.Mutex
	token   string
	renewAt time.Time
}

func (c *ClientCredentials) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

// Token returns a valid service token.
func (c *ClientCredentials) Token(ctx context.Context) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.token != "" && c.now().Before(c.renewAt) {
		return c.token, nil
	}
	body, _ := json.Marshal(map[string]any{"client_id": c.ClientID, "client_secret": c.ClientSecret, "scope": c.Scopes})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.URL, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	hc := c.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	res, err := hc.Do(req)
	if err != nil {
		return "", fmt.Errorf("service token: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return "", fmt.Errorf("service token: identity answered %d", res.StatusCode)
	}
	var out struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := json.NewDecoder(res.Body).Decode(&out); err != nil || out.AccessToken == "" || out.ExpiresIn <= 0 {
		return "", fmt.Errorf("service token: bad response")
	}
	c.token = out.AccessToken
	c.renewAt = c.now().Add(time.Duration(out.ExpiresIn) * time.Second * 8 / 10)
	return c.token, nil
}

// Invalidate drops the cached token (call it after a 401 from a peer).
func (c *ClientCredentials) Invalidate() {
	c.mu.Lock()
	c.token = ""
	c.mu.Unlock()
}
