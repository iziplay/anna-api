package observability

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func TestResolveClientIP(t *testing.T) {
	tests := []struct {
		name       string
		xff        string
		xRealIP    string
		remoteAddr string
		want       string
	}{
		{
			name:       "uses first X-Forwarded-For address",
			xff:        "31.33.30.2, 10.0.0.1",
			xRealIP:    "31.33.30.99",
			remoteAddr: "10.42.0.149:1234",
			want:       "31.33.30.2",
		},
		{
			name:       "falls back to X-Real-Ip when X-Forwarded-For missing",
			xRealIP:    "31.33.30.2",
			remoteAddr: "10.42.0.149:1234",
			want:       "31.33.30.2",
		},
		{
			name:       "falls back to TCP peer address",
			remoteAddr: "10.42.0.149:1234",
			want:       "10.42.0.149",
		},
		{
			name:       "handles IPv6 remote address",
			remoteAddr: "[2001:db8::1]:1234",
			want:       "2001:db8::1",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := httptest.NewRequest("GET", "/v1/statistics", nil)
			r.RemoteAddr = tt.remoteAddr
			if tt.xff != "" {
				r.Header.Set("X-Forwarded-For", tt.xff)
			}
			if tt.xRealIP != "" {
				r.Header.Set("X-Real-Ip", tt.xRealIP)
			}
			if got := resolveClientIP(r); got != tt.want {
				t.Fatalf("resolveClientIP() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestClientIPMiddlewareSetsSpanAttribute(t *testing.T) {
	exporter := tracetest.NewInMemoryExporter()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	otel.SetTracerProvider(provider)

	tracer := provider.Tracer("test")
	ctx, span := tracer.Start(context.Background(), "test-span")

	r := httptest.NewRequest("GET", "/v1/statistics", nil).WithContext(ctx)
	r.RemoteAddr = "10.42.0.149:1234"
	r.Header.Set("X-Forwarded-For", "31.33.30.2")

	ClientIPMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {})).
		ServeHTTP(httptest.NewRecorder(), r)
	span.End()

	spans := exporter.GetSpans()
	if len(spans) != 1 {
		t.Fatalf("got %d spans, want 1", len(spans))
	}
	for _, a := range spans[0].Attributes {
		if a.Key == attribute.Key(ClientIPAttributeKey) {
			if got := a.Value.AsString(); got != "31.33.30.2" {
				t.Fatalf("client IP attribute = %q, want %q", got, "31.33.30.2")
			}
			return
		}
	}
	t.Fatalf("span missing %s attribute", ClientIPAttributeKey)
}
