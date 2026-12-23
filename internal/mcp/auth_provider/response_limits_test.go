package authprovider

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/validmind/atryum/internal/netguard"
)

func paddedJSON(fields string, size int) string {
	return "{" + fields + `,"pad":"` + strings.Repeat("x", size) + `"}`
}

// OAuth metadata and client registration replies past the cap are refused,
// not read into memory whole.
func TestOAuthMetadataAndRegistrationRepliesAreCapped(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(r.URL.Path, "oauth-protected-resource"):
			_, _ = w.Write([]byte(paddedJSON(`"authorization_servers":["https://as.example"]`, 2<<20)))
		case strings.Contains(r.URL.Path, "/.well-known/"):
			_, _ = w.Write([]byte(paddedJSON(`"authorization_endpoint":"https://as.example/a","token_endpoint":"https://as.example/t"`, 2<<20)))
		default:
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(paddedJSON(`"client_id":"c"`, 2<<20)))
		}
	}))
	defer server.Close()

	if _, ok := fetchProtectedResourceMetadataAt(context.Background(), server.Client(), server.URL+"/.well-known/oauth-protected-resource"); ok {
		t.Fatal("protected resource metadata: a 2 MiB reply was accepted")
	}
	if _, ok := fetchAuthorizationServerMetadata(context.Background(), server.Client(), server.URL); ok {
		t.Fatal("authorization server metadata: a 2 MiB reply was accepted")
	}
	if _, err := registerOAuthClient(context.Background(), netguard.RegisteredHost, netguard.HostOf(server.URL), server.URL+"/register", "http://atryum.test/cb", ""); err == nil {
		t.Fatal("client registration: a 2 MiB reply was accepted")
	}
}
