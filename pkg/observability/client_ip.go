package observability

import (
	"net"
	"net/http"
	"strings"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// ClientIPAttributeKey is a custom span attribute carrying the client IP.
// Standard client IP attributes may be dropped by some observability
// pipelines, so this explicit attribute keeps the client IP in Datadog.
const ClientIPAttributeKey = "anna.client_ip"

// ClientIPMiddleware records the client IP on the current server span.
// It uses X-Forwarded-For (first value) when present, then X-Real-Ip, and
// finally falls back to the TCP peer address.
func ClientIPMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if ip := resolveClientIP(r); ip != "" {
			span := trace.SpanFromContext(r.Context())
			if span.IsRecording() {
				span.SetAttributes(attribute.String(ClientIPAttributeKey, ip))
			}
		}
		next.ServeHTTP(w, r)
	})
}

func resolveClientIP(r *http.Request) string {
	if ip := firstForwardedIP(r.Header.Get("X-Forwarded-For")); ip != "" {
		return ip
	}
	if ip := strings.TrimSpace(r.Header.Get("X-Real-Ip")); ip != "" {
		return ip
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err == nil {
		return host
	}
	return strings.TrimSpace(r.RemoteAddr)
}

func firstForwardedIP(header string) string {
	if header == "" {
		return ""
	}
	if idx := strings.IndexByte(header, ','); idx >= 0 {
		header = header[:idx]
	}
	return strings.TrimSpace(header)
}
