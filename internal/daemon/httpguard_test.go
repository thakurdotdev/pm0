//go:build linux

package daemon

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func guardStatus(t *testing.T, token string, mut func(r *http.Request)) int {
	t.Helper()
	h := httpGuard(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTeapot) // reached the routes
	}), token)
	r := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:9615/api/v1/processes",
		strings.NewReader(`{"script":"/bin/sh","args":["-c","id"]}`))
	if mut != nil {
		mut(r)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	return rec.Code
}

func TestHTTPGuardBrowserRequests(t *testing.T) {
	cases := []struct {
		name string
		mut  func(r *http.Request)
		want int
	}{
		{"server-side client (curl/SDK)", nil, http.StatusTeapot},
		{"drive-by text/plain POST from a web page", func(r *http.Request) {
			r.Header.Set("Content-Type", "text/plain")
			r.Header.Set("Origin", "https://evil.example")
			r.Header.Set("Sec-Fetch-Site", "cross-site")
		}, http.StatusForbidden},
		{"DNS rebinding (same-origin to a rebound name)", func(r *http.Request) {
			r.Host = "rebind.evil.example:9615"
			r.Header.Set("Origin", "http://rebind.evil.example:9615")
			r.Header.Set("Sec-Fetch-Site", "same-origin")
		}, http.StatusForbidden},
		{"rebinding GET (no Origin) reading env", func(r *http.Request) {
			r.Method = http.MethodGet
			r.Host = "rebind.evil.example:9615"
			r.Header.Set("Sec-Fetch-Site", "same-origin")
		}, http.StatusForbidden},
		{"opaque null origin (sandboxed iframe, file://)", func(r *http.Request) {
			r.Header.Set("Origin", "null")
		}, http.StatusForbidden},
		{"cross-site GET with loopback Host", func(r *http.Request) {
			r.Method = http.MethodGet
			r.Header.Set("Sec-Fetch-Site", "cross-site")
		}, http.StatusForbidden},
		{"local dashboard on localhost:3000", func(r *http.Request) {
			r.Header.Set("Origin", "http://localhost:3000")
			r.Header.Set("Sec-Fetch-Site", "same-site")
		}, http.StatusTeapot},
		{"local dashboard over IPv6 loopback", func(r *http.Request) {
			r.Host = "[::1]:9615"
			r.Header.Set("Origin", "http://[::1]:3000")
		}, http.StatusTeapot},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := guardStatus(t, "", c.mut); got != c.want {
				t.Fatalf("status %d, want %d", got, c.want)
			}
		})
	}
}

func TestHTTPGuardToken(t *testing.T) {
	const tok = "s3cret-token"
	if got := guardStatus(t, tok, nil); got != http.StatusUnauthorized {
		t.Fatalf("no token: %d, want 401", got)
	}
	if got := guardStatus(t, tok, func(r *http.Request) { r.Header.Set("Authorization", "Bearer wrong") }); got != http.StatusUnauthorized {
		t.Fatalf("wrong token: %d, want 401", got)
	}
	if got := guardStatus(t, tok, func(r *http.Request) { r.Header.Set("Authorization", tok) }); got != http.StatusUnauthorized {
		t.Fatalf("missing Bearer scheme: %d, want 401", got)
	}
	if got := guardStatus(t, tok, func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+tok) }); got != http.StatusTeapot {
		t.Fatalf("valid token: %d, want pass-through", got)
	}
	// A valid token never excuses a cross-site browser request.
	if got := guardStatus(t, tok, func(r *http.Request) {
		r.Header.Set("Authorization", "Bearer "+tok)
		r.Header.Set("Origin", "https://evil.example")
	}); got != http.StatusForbidden {
		t.Fatalf("token + evil origin: %d, want 403", got)
	}
}

func TestHTTPAPITokenResolution(t *testing.T) {
	t.Setenv("PM0_HOME", t.TempDir())
	t.Setenv(httpTokenEnv, "")
	if got := httpAPIToken(); got != "" {
		t.Fatalf("unset token resolved to %q", got)
	}
	t.Setenv(httpTokenEnv, "  from-env ")
	if got := httpAPIToken(); got != "from-env" {
		t.Fatalf("env token: %q", got)
	}
}

func TestIsLoopbackHost(t *testing.T) {
	for host, want := range map[string]bool{
		"127.0.0.1:9615": true, "127.8.9.10": true, "localhost:9615": true, "LOCALHOST": true,
		"app.localhost:80": true, "[::1]:9615": true, "::1": true,
		"10.0.0.5:9615": false, "evil.example": false, "localhost.evil.example": false, "0.0.0.0:9615": false,
	} {
		if got := isLoopbackHost(host); got != want {
			t.Errorf("isLoopbackHost(%q) = %v, want %v", host, got, want)
		}
	}
}
