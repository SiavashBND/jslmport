package httpx

import (
	"net"
	"net/http"
	"strings"
)

// ClientIP returns the caller's IP. Services sit behind the gateway on the
// internal network, so X-Real-IP / the first X-Forwarded-For entry set by the
// gateway are trusted; RemoteAddr is the fallback.
func ClientIP(r *http.Request) string {
	if ip := strings.TrimSpace(r.Header.Get("X-Real-IP")); net.ParseIP(ip) != nil {
		return ip
	}
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		if ip := strings.TrimSpace(strings.Split(xff, ",")[0]); net.ParseIP(ip) != nil {
			return ip
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}
