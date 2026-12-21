package api

import (
	"net/http"
	"testing"
)

// SetRequestBodyLimits (fed by [server] max_request_body_bytes and
// max_api_request_body_bytes) moves both limits.
func TestRequestBodyLimitsAreConfigurable(t *testing.T) {
	h := NewHandler(&stubService{}, stubServerService{}, nil, &stubRulesRepo{}, nil, nil, nil, nil, nil, nil)
	h.SetRequestBodyLimits(4096, 1024)
	handler := h.Routes()

	mcp := bodyRoute{method: http.MethodPost, path: "/mcp/demo",
		prefix: `{"jsonrpc":"2.0","id":7,"method":"ping","params":{"pad":"`, suffix: `"}}`, jsonRPC: true}
	api := bodyRoute{method: http.MethodPost, path: "/api/v1/rules",
		prefix: `{"action":"allow","description":"`, suffix: `"}`}

	for _, tc := range []struct {
		name  string
		route bodyRoute
		size  int64
		want  bool // 413
	}{
		{"mcp at ceiling", mcp, 4096, false},
		{"mcp over ceiling", mcp, 4097, true},
		{"api at api limit", api, 1024, false},
		{"api over api limit", api, 1025, true},
	} {
		for _, declared := range []bool{true, false} {
			t.Run(tc.name+"/"+lengthMode(declared), func(t *testing.T) {
				rec, body := sendBody(t, handler, tc.route, tc.size, declared)
				if got := rec.Code == http.StatusRequestEntityTooLarge; got != tc.want {
					t.Fatalf("status = %d (read %d bytes), want 413 = %v", rec.Code, body.read, tc.want)
				}
				if tc.want {
					assertTooLargeBody(t, rec, tc.route)
				}
			})
		}
	}
}

// The ceiling bounds the API limit too: an API limit above it changes nothing.
func TestRequestBodyCeilingBoundsAPILimit(t *testing.T) {
	h := NewHandler(&stubService{}, stubServerService{}, nil, &stubRulesRepo{}, nil, nil, nil, nil, nil, nil)
	h.SetRequestBodyLimits(1024, 8192)
	api := bodyRoute{method: http.MethodPost, path: "/api/v1/rules",
		prefix: `{"action":"allow","description":"`, suffix: `"}`}
	rec, _ := sendBody(t, h.Routes(), api, 2048, false)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413", rec.Code)
	}
}

// Zero keeps the defaults.
func TestRequestBodyLimitsZeroKeepsDefaults(t *testing.T) {
	h := NewHandler(&stubService{}, stubServerService{}, nil, nil, nil, nil, nil, nil, nil, nil)
	h.SetRequestBodyLimits(0, -1)
	if got := h.requestBodyLimit(); got != testCeiling {
		t.Fatalf("ceiling = %d", got)
	}
	if got := h.apiRequestBodyLimit(); got != testAPILimit {
		t.Fatalf("api limit = %d", got)
	}
}

// The operator-token sign-in takes one token: 4 KiB.
func TestOperatorTokenBodyLimit(t *testing.T) {
	h := NewHandler(&stubService{}, stubServerService{}, nil, nil, nil, nil, nil, nil, nil, nil)
	h.RequireOperatorToken("secret-token")
	route := bodyRoute{method: http.MethodPost, path: "/api/v1/auth/operator-token", prefix: `{"token":"`, suffix: `"}`}
	for _, declared := range []bool{true, false} {
		t.Run(lengthMode(declared), func(t *testing.T) {
			rec, body := sendBody(t, h.Routes(), route, 4097, declared)
			if rec.Code != http.StatusRequestEntityTooLarge || body.read > 4097 {
				t.Fatalf("over: status = %d, read %d", rec.Code, body.read)
			}
			rec, _ = sendBody(t, h.Routes(), route, 4096, declared)
			if rec.Code != http.StatusUnauthorized { // a well-formed, wrong token
				t.Fatalf("at limit: status = %d, want 401", rec.Code)
			}
		})
	}
}

// Lowering only the ceiling lowers the API limit in effect with it: the
// reported limits are the ones requests get.
func TestRequestBodyLimitsReportEffectiveAPILimit(t *testing.T) {
	for _, tc := range []struct {
		name                      string
		maxBody, maxAPIBody       int64
		wantCeiling, wantAPILimit int64
	}{
		{"only ceiling lowered", 512 << 10, 0, 512 << 10, 512 << 10},
		{"api above ceiling", 1 << 20, 2 << 20, 1 << 20, 1 << 20},
		{"both set", 10 << 20, 1 << 20, 10 << 20, 1 << 20},
		{"defaults", 0, 0, testCeiling, testAPILimit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := NewHandler(&stubService{}, stubServerService{}, nil, nil, nil, nil, nil, nil, nil, nil)
			h.SetRequestBodyLimits(tc.maxBody, tc.maxAPIBody)
			ceiling, api := h.RequestBodyLimits()
			if ceiling != tc.wantCeiling || api != tc.wantAPILimit {
				t.Fatalf("RequestBodyLimits() = (%d, %d), want (%d, %d)", ceiling, api, tc.wantCeiling, tc.wantAPILimit)
			}
		})
	}
}
