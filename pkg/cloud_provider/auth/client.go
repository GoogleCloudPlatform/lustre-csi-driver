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
	"net"
	"net/http"
	"time"

	"golang.org/x/oauth2"
)

// DefaultResponseHeaderTimeout bounds how long HTTP requests wait for response
// headers so stalled Cloud API calls fail and release driver volume locks.
const DefaultResponseHeaderTimeout = 60 * time.Second

// NewHTTPClient returns an OAuth2 HTTP client whose base transport enforces
// DefaultResponseHeaderTimeout.
func NewHTTPClient(ctx context.Context, tokenSource oauth2.TokenSource) *http.Client {
	return newHTTPClientWithTimeout(ctx, tokenSource, DefaultResponseHeaderTimeout)
}

func newHTTPClientWithTimeout(ctx context.Context, tokenSource oauth2.TokenSource, responseHeaderTimeout time.Duration) *http.Client {
	if ctx == nil {
		ctx = context.Background()
	}
	customClient := &http.Client{
		Transport: newHTTPTransport(responseHeaderTimeout),
	}
	ctxWithClient := context.WithValue(ctx, oauth2.HTTPClient, customClient)

	return oauth2.NewClient(ctxWithClient, tokenSource)
}

func newHTTPTransport(responseHeaderTimeout time.Duration) *http.Transport {
	var baseTransport *http.Transport
	if dt, ok := http.DefaultTransport.(*http.Transport); ok && dt != nil {
		baseTransport = dt.Clone()
	} else {
		baseTransport = &http.Transport{
			Proxy: http.ProxyFromEnvironment,
			DialContext: (&net.Dialer{
				Timeout:   30 * time.Second,
				KeepAlive: 30 * time.Second,
			}).DialContext,
			ForceAttemptHTTP2:     true,
			MaxIdleConns:          100,
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   10 * time.Second,
			ExpectContinueTimeout: 1 * time.Second,
		}
	}
	baseTransport.ResponseHeaderTimeout = responseHeaderTimeout

	return baseTransport
}
