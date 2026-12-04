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

package lustre

import (
	"context"
	"net/http"
	"testing"

	"github.com/GoogleCloudPlatform/lustre-csi-driver/pkg/cloud_provider/auth"
	"golang.org/x/oauth2"
)

func TestNewOauthClient_TransportConfig(t *testing.T) {
	t.Parallel()

	ts := oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "test-token"})
	client, err := newOauthClient(context.Background(), ts)
	if err != nil {
		t.Fatalf("unexpected error creating oauth client: %v", err)
	}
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
	if baseTransport.ResponseHeaderTimeout != auth.DefaultResponseHeaderTimeout {
		t.Errorf("expected ResponseHeaderTimeout %v, got %v", auth.DefaultResponseHeaderTimeout, baseTransport.ResponseHeaderTimeout)
	}
}
