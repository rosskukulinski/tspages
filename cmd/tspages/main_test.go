package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// serve refuses to start without an OAuth client the API accepts, but an
// API that is down doesn't stop it.
func TestDeviceAPI(t *testing.T) {
	const idVar, secretVar = "TSPAGES_OAUTH_CLIENT_ID", "TSPAGES_OAUTH_CLIENT_SECRET"
	for _, tc := range []struct {
		name, id, secret string
		status           int
		wantErr          []string // empty: starts
	}{
		{"accepted", "id", "s3cret", 200, nil},
		{"API down", "id", "s3cret", 503, nil},
		{"rejected", "id", "s3cret", 401, []string{"rejected", "HTTP 401", "devices:core"}},
		{"nothing set", "", "", 200, []string{idVar + " and " + secretVar + " not set", "devices:core"}},
		{"no ID", "", "s3cret", 200, []string{idVar + " not set"}},
		{"no secret", "id", "", 200, []string{secretVar + " not set"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				w.Write([]byte(`{"access_token":"tok"}`))
			}))
			defer ts.Close()
			t.Setenv(idVar, tc.id)
			t.Setenv(secretVar, tc.secret)
			api, err := deviceAPI(t.Context(), ts.URL)
			if len(tc.wantErr) == 0 {
				if err != nil || api == nil {
					t.Fatalf("deviceAPI = %v, %v", api, err)
				}
				return
			}
			if err == nil {
				t.Fatal("no error")
			}
			for _, want := range tc.wantErr {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q doesn't mention %q", err, want)
				}
			}
			if strings.Contains(err.Error(), "s3cret") {
				t.Errorf("error leaks the secret: %v", err)
			}
		})
	}
}

// A bare https hostname gets the tailnet's MagicDNS suffix, since tsnet's
// certificate only names the full hostname; anything else is used as given.
func TestServerURL(t *testing.T) {
	suffix := func(context.Context) (string, error) { return "tailnet-name.ts.net.", nil }
	for _, tc := range []struct{ in, want string }{
		{"https://pages", "https://pages.tailnet-name.ts.net"},
		{"https://pages/", "https://pages.tailnet-name.ts.net/"},
		{"https://pages:8443", "https://pages.tailnet-name.ts.net:8443"},
		{"https://pages.tailnet-name.ts.net", "https://pages.tailnet-name.ts.net"},
		{"https://pages.other.ts.net", "https://pages.other.ts.net"},
		{"http://pages", "http://pages"},
		{"https://localhost:8443", "https://localhost:8443"},
		{"https://100.64.0.1", "https://100.64.0.1"},
		{"https://[fd7a::1]", "https://[fd7a::1]"},
	} {
		got, err := serverURL(t.Context(), tc.in, suffix)
		if err != nil || got != tc.want {
			t.Errorf("serverURL(%q) = %q, %v; want %q", tc.in, got, err, tc.want)
		}
	}

	for _, bad := range []string{"pages", "pages.tailnet-name.ts.net", "ftp://pages", "https://"} {
		if _, err := serverURL(t.Context(), bad, suffix); err == nil || !strings.Contains(err.Error(), "must be a URL") {
			t.Errorf("serverURL(%q) error = %v, want a URL error", bad, err)
		}
	}

	down := func(context.Context) (string, error) { return "", errors.New("tailscaled not running") }
	_, err := serverURL(t.Context(), "https://pages", down)
	for _, want := range []string{"https://pages.tailnet-name.ts.net", "tailscaled not running", "TSPAGES_SERVER"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("error %v doesn't mention %q", err, want)
		}
	}
}
