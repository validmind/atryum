package backend

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/validmind/atryum/internal/config"
)

// A backend reply past the cap fails the call instead of being read whole.
func TestBackendReplyIsCapped(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"pad":"` + strings.Repeat("x", 11<<20) + `"}`))
	}))
	defer server.Close()
	client, err := NewClient(config.BackendConfig{BaseURL: server.URL, MachineKey: "k", MachineSecret: "s"})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	if _, err := client.CheckConnection(context.Background()); err == nil {
		t.Fatal("CheckConnection accepted an 11 MiB reply")
	}
}
