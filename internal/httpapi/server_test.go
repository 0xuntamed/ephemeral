package httpapi

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/example/ephemeral-platform/internal/controlplane"
	"github.com/example/ephemeral-platform/internal/policy"
	"github.com/example/ephemeral-platform/internal/provider"
	"github.com/example/ephemeral-platform/internal/store"
)

func newTestHandler(t *testing.T, options Options) http.Handler {
	t.Helper()
	repository, err := store.NewFileStore("")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repository.Close() })
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	service := controlplane.New(repository, provider.Demo{PreviewDomain: "preview.test"}, controlplane.Config{
		PreviewDomain: "preview.test", DefaultImage: "demo:latest",
		Policy:           policy.Policy{DefaultTTL: time.Hour, MaxTTL: time.Hour, MaxCPU: 1024, MaxMemory: 2048, MaxEnvironmentsPerUser: 3, MaxEnvironmentsPerRepo: 3},
		OperationTimeout: time.Second, WorkerConcurrency: 1,
	}, logger)
	return New(service, options, logger)
}

func serve(handler http.Handler, method, path string, headers map[string]string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(method, path, nil)
	for key, value := range headers {
		request.Header.Set(key, value)
	}
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	return recorder
}

func TestAPIKeyIsRequiredWhenConfigured(t *testing.T) {
	handler := newTestHandler(t, Options{APIKey: "secret"})
	if code := serve(handler, http.MethodGet, "/api/v1/environments", nil).Code; code != http.StatusUnauthorized {
		t.Fatalf("without key: %d", code)
	}
	if code := serve(handler, http.MethodGet, "/api/v1/environments", map[string]string{"Authorization": "Bearer wrong"}).Code; code != http.StatusUnauthorized {
		t.Fatalf("wrong key: %d", code)
	}
	if code := serve(handler, http.MethodGet, "/api/v1/environments", map[string]string{"Authorization": "Bearer secret"}).Code; code != http.StatusOK {
		t.Fatalf("valid key: %d", code)
	}
}

func TestCORSOnlyAllowsConfiguredOrigins(t *testing.T) {
	handler := newTestHandler(t, Options{AllowedOrigins: []string{"https://dash.example.com"}})
	denied := serve(handler, http.MethodGet, "/api/v1/environments", map[string]string{"Origin": "https://evil.example"})
	if got := denied.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Fatalf("unlisted origin allowed: %q", got)
	}
	preflight := serve(handler, http.MethodOptions, "/api/v1/environments", map[string]string{"Origin": "https://dash.example.com"})
	if preflight.Code != http.StatusNoContent || preflight.Header().Get("Access-Control-Allow-Origin") != "https://dash.example.com" {
		t.Fatalf("preflight = %d %v", preflight.Code, preflight.Header())
	}
}

func TestDemoPreviewsAreOnlyServedWhenEnabled(t *testing.T) {
	for _, tc := range []struct {
		options Options
		want    int
	}{
		{Options{DemoPreviews: true, APIKey: "secret"}, http.StatusNotFound},
		{Options{APIKey: "secret"}, http.StatusUnauthorized},
	} {
		if got := serve(newTestHandler(t, tc.options), http.MethodGet, "/preview/missing", nil).Code; got != tc.want {
			t.Fatalf("demo=%v: got %d, want %d", tc.options.DemoPreviews, got, tc.want)
		}
	}
}
