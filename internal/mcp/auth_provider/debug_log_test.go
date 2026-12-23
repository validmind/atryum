package authprovider

import (
	"bytes"
	"context"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/validmind/atryum/internal/netguard"
)

// The registration error line used to log the reply with %q, which escapes
// the inner quotes so the JSON masking missed the secret fields.
func TestDebugLogMasksRegistrationErrorBody(t *testing.T) {
	const (
		clientSecret = "dcr-client-secret-val"
		regToken     = "dcr-reg-token-val"
	)
	t.Setenv("ATRYUM_MCP_DEBUG", "1")
	var buf bytes.Buffer
	prevOut, prevFlags := log.Writer(), log.Flags()
	log.SetOutput(&buf)
	log.SetFlags(0)
	t.Cleanup(func() {
		log.SetOutput(prevOut)
		log.SetFlags(prevFlags)
	})

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"invalid_client_metadata","client_secret":"` + clientSecret + `","registration_access_token":"` + regToken + `"}`))
	}))
	defer server.Close()

	if _, err := registerOAuthClient(context.Background(), netguard.RegisteredHost, netguard.HostOf(server.URL), server.URL+"/register", "http://atryum.test/cb", ""); err == nil {
		t.Fatal("want a registration error")
	}
	logged := buf.String()
	if !strings.Contains(logged, "dcr registration error status=400") || !strings.Contains(logged, "invalid_client_metadata") {
		t.Fatalf("registration error line missing:\n%s", logged)
	}
	for _, secret := range []string{clientSecret, regToken} {
		if strings.Contains(logged, secret) {
			t.Errorf("debug log contains secret %q:\n%s", secret, logged)
		}
	}
}
