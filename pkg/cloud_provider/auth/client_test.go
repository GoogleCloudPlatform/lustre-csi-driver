/*
Copyright 2026 Google LLC

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    https://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package auth

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/oauth2"
	"k8s.io/client-go/util/flowcontrol"
)

func TestNewHTTPClient_TransportConfig(t *testing.T) {
	t.Parallel()

	ts := oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "test-token"})
	client := NewHTTPClient(context.Background(), ts)
	if client == nil {
		t.Fatal("expected non-nil client")
	}

	oauth2Transport, ok := client.Transport.(*oauth2.Transport)
	if !ok {
		t.Fatalf("expected *oauth2.Transport, got %T", client.Transport)
	}

	baseTransport, ok := oauth2Transport.Base.(*http.Transport)
	if !ok {
		t.Fatalf("expected *http.Transport base, got %T", oauth2Transport.Base)
	}

	if baseTransport == http.DefaultTransport {
		t.Fatal("expected cloned *http.Transport, got http.DefaultTransport")
	}
	if baseTransport.ResponseHeaderTimeout != DefaultResponseHeaderTimeout {
		t.Errorf("expected ResponseHeaderTimeout %v, got %v", DefaultResponseHeaderTimeout, baseTransport.ResponseHeaderTimeout)
	}
	if !baseTransport.ForceAttemptHTTP2 {
		t.Errorf("expected ForceAttemptHTTP2 to be true")
	}
	if baseTransport.MaxIdleConns != 100 {
		t.Errorf("expected MaxIdleConns 100, got %d", baseTransport.MaxIdleConns)
	}
	if baseTransport.IdleConnTimeout != 90*time.Second {
		t.Errorf("expected IdleConnTimeout 90s, got %v", baseTransport.IdleConnTimeout)
	}
	if baseTransport.TLSHandshakeTimeout != 10*time.Second {
		t.Errorf("expected TLSHandshakeTimeout 10s, got %v", baseTransport.TLSHandshakeTimeout)
	}
	if baseTransport.ExpectContinueTimeout != 1*time.Second {
		t.Errorf("expected ExpectContinueTimeout 1s, got %v", baseTransport.ExpectContinueTimeout)
	}
	if baseTransport.DialContext == nil {
		t.Errorf("expected non-nil DialContext")
	}
	if baseTransport.Proxy == nil {
		t.Errorf("expected non-nil Proxy")
	}

	if dt, ok := http.DefaultTransport.(*http.Transport); ok && dt.ResponseHeaderTimeout != 0 {
		t.Errorf("http.DefaultTransport.ResponseHeaderTimeout was mutated to %v", dt.ResponseHeaderTimeout)
	}
}

func TestNewHTTPClient_NilContext(t *testing.T) {
	t.Parallel()

	var nilCtx context.Context
	ts := oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "test-token"})
	client := NewHTTPClient(nilCtx, ts)
	if client == nil {
		t.Fatal("expected non-nil client")
	}
	oauth2Transport, ok := client.Transport.(*oauth2.Transport)
	if !ok {
		t.Fatalf("expected *oauth2.Transport, got %T", client.Transport)
	}
	baseTransport, ok := oauth2Transport.Base.(*http.Transport)
	if !ok {
		t.Fatalf("expected *http.Transport base, got %T", oauth2Transport.Base)
	}
	if baseTransport.ResponseHeaderTimeout != DefaultResponseHeaderTimeout {
		t.Errorf("expected ResponseHeaderTimeout %v, got %v", DefaultResponseHeaderTimeout, baseTransport.ResponseHeaderTimeout)
	}
}

func TestNewHTTPClient_StalledResponseHeadersTimeout(t *testing.T) {
	t.Parallel()

	release := make(chan struct{})
	var attempts atomic.Int32
	var gotAuth atomic.Value

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if attempts.Add(1) == 1 {
			<-release

			return
		}
		gotAuth.Store(r.Header.Get("Authorization"))
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	defer close(release)

	ts := oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "test-token"})
	client := newHTTPClientWithTimeout(context.Background(), ts, 100*time.Millisecond)

	req1, err := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL, nil)
	if err != nil {
		t.Fatalf("failed to create request: %v", err)
	}
	resp1, err := client.Do(req1)
	if resp1 != nil {
		_ = resp1.Body.Close()
	}
	if err == nil {
		t.Fatal("expected timeout error on stalled first request, got nil")
	}
	var netErr net.Error
	if !errors.As(err, &netErr) || !netErr.Timeout() {
		t.Fatalf("expected timeout net.Error, got: %v", err)
	}
	if !strings.Contains(err.Error(), "timeout awaiting response headers") {
		t.Errorf("expected response header timeout error, got: %v", err)
	}

	req2, err := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL, nil)
	if err != nil {
		t.Fatalf("failed to create retry request: %v", err)
	}
	resp2, err := client.Do(req2)
	if err != nil {
		t.Fatalf("expected retry request to succeed, got error: %v", err)
	}
	defer func() {
		_ = resp2.Body.Close()
	}()
	if resp2.StatusCode != http.StatusOK {
		t.Errorf("expected status 200, got %d", resp2.StatusCode)
	}
	if authHeader, _ := gotAuth.Load().(string); authHeader != "Bearer test-token" {
		t.Errorf("expected Authorization header %q, got %q", "Bearer test-token", authHeader)
	}
}

func TestAltTokenSource_StalledTokenURLTimeout(t *testing.T) {
	t.Parallel()

	release := make(chan struct{})
	var attempts atomic.Int32
	expiry := time.Now().Add(time.Hour).UTC().Truncate(time.Second)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if attempts.Add(1) == 1 {
			<-release

			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"accessToken":"alt-token","expireTime":"` + expiry.Format(time.RFC3339) + `"}`))
	}))
	defer srv.Close()
	defer close(release)

	baseTS := oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "compute-token"})
	alt := &AltTokenSource{
		oauthClient: newHTTPClientWithTimeout(context.Background(), baseTS, 100*time.Millisecond),
		tokenURL:    srv.URL,
		tokenBody:   `{"scope":["https://www.googleapis.com/auth/cloud-platform"]}`,
		throttle:    flowcontrol.NewTokenBucketRateLimiter(tokenURLQPS, tokenURLBurst),
	}

	if _, err := alt.Token(); err == nil {
		t.Fatal("expected timeout error on stalled token request, got nil")
	} else if !strings.Contains(err.Error(), "timeout awaiting response headers") {
		t.Fatalf("expected response header timeout error, got: %v", err)
	}

	tok, err := alt.Token()
	if err != nil {
		t.Fatalf("expected retry token request to succeed, got: %v", err)
	}
	if tok.AccessToken != "alt-token" {
		t.Errorf("expected access token %q, got %q", "alt-token", tok.AccessToken)
	}
}

func TestNewAltTokenSource_TransportConfig(t *testing.T) {
	t.Parallel()

	baseTS := oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "compute-token"})
	alt := newAltTokenSource(context.Background(), baseTS, "https://example.com/token", "{}")

	oauth2Transport, ok := alt.oauthClient.Transport.(*oauth2.Transport)
	if !ok {
		t.Fatalf("expected *oauth2.Transport, got %T", alt.oauthClient.Transport)
	}
	baseTransport, ok := oauth2Transport.Base.(*http.Transport)
	if !ok {
		t.Fatalf("expected *http.Transport base, got %T", oauth2Transport.Base)
	}
	if baseTransport == http.DefaultTransport {
		t.Fatal("expected cloned *http.Transport, got http.DefaultTransport")
	}
	if baseTransport.ResponseHeaderTimeout != DefaultResponseHeaderTimeout {
		t.Errorf("expected ResponseHeaderTimeout %v, got %v", DefaultResponseHeaderTimeout, baseTransport.ResponseHeaderTimeout)
	}
}
