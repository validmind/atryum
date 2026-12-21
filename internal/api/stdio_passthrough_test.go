package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/validmind/atryum/internal/mcp"
)

// A stdio server's passthrough list can never name Atryum's own settings.
// Saving one is refused with a 400 that says what to do, instead of being
// stored and silently dropped every time the server starts.
func TestOperatorServerSaveRefusesAtryumSettingsInPassthrough(t *testing.T) {
	svc, repo := newCredentialTestService(t)
	h := NewHandler(&stubService{}, svc, nil, nil, nil, nil, nil, nil, nil, nil)
	post := func(method, path string, env map[string]string) *httptest.ResponseRecorder {
		body, _ := json.Marshal(OperatorServerUpsertRequest{Name: "local", Mode: string(mcp.UpstreamModeStdio), Command: "npx", Args: []string{"-y", "pkg"}, Env: env})
		req := httptest.NewRequest(method, path, bytes.NewReader(body))
		w := httptest.NewRecorder()
		h.Routes().ServeHTTP(w, req)
		return w
	}

	w := post(http.MethodPost, "/api/v1/servers", map[string]string{"ATRYUM_PASSTHROUGH_ENV": "HTTPS_PROXY, atryum_operator_token,VM_API_SECRET"})
	if w.Code != http.StatusBadRequest {
		t.Fatalf("create status = %d, want 400; body=%s", w.Code, w.Body.String())
	}
	for _, want := range []string{"atryum_operator_token", "VM_API_SECRET", "env"} {
		if !strings.Contains(w.Body.String(), want) {
			t.Errorf("error %q does not mention %q", w.Body.String(), want)
		}
	}
	if strings.Contains(w.Body.String(), "HTTPS_PROXY") {
		t.Errorf("error %q names an allowed variable", w.Body.String())
	}
	if _, err := repo.GetServerAny(context.Background(), "local"); err == nil {
		t.Fatal("a refused server was saved")
	}

	if w := post(http.MethodPost, "/api/v1/servers", map[string]string{"ATRYUM_PASSTHROUGH_ENV": "HTTPS_PROXY"}); w.Code != http.StatusCreated {
		t.Fatalf("create with an allowed passthrough = %d; body=%s", w.Code, w.Body.String())
	}
	if w := post(http.MethodPut, "/api/v1/servers/local", map[string]string{"ATRYUM_PASSTHROUGH_ENV": "DATABASE_URL"}); w.Code != http.StatusBadRequest {
		t.Fatalf("update status = %d, want 400; body=%s", w.Code, w.Body.String())
	}
}

// A passthrough list with a glob or a wrong separator is refused on save
// with a 400 that explains the format, instead of passing nothing.
func TestOperatorServerSaveRefusesMalformedPassthrough(t *testing.T) {
	svc, repo := newCredentialTestService(t)
	h := NewHandler(&stubService{}, svc, nil, nil, nil, nil, nil, nil, nil, nil)
	body, _ := json.Marshal(OperatorServerUpsertRequest{Name: "local", Mode: string(mcp.UpstreamModeStdio), Command: "npx", Args: []string{"-y", "pkg"}, Env: map[string]string{"ATRYUM_PASSTHROUGH_ENV": "NPM_CONFIG_*"}})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/servers", bytes.NewReader(body))
	w := httptest.NewRecorder()
	h.Routes().ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "NPM_CONFIG_*") {
		t.Fatalf("create = %d %s, want 400 naming the entry", w.Code, w.Body.String())
	}
	if _, err := repo.GetServerAny(context.Background(), "local"); err == nil {
		t.Fatal("a refused server was saved")
	}
}
