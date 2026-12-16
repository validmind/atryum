package api

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The default limits, spelled out so a change to them is a visible test edit.
const (
	testCeiling  int64 = 10 << 20 // every route; the agent routes' limit
	testAPILimit int64 = 1 << 20  // operator and agent-management API
)

// countingBody streams prefix, padding and suffix as one body of exactly size
// bytes without allocating it, and counts how many bytes were read from it.
type countingBody struct {
	r    io.Reader
	read int64
}

func newCountingBody(prefix, suffix string, size int64) *countingBody {
	pad := size - int64(len(prefix)) - int64(len(suffix))
	if pad < 0 {
		panic("size too small for prefix and suffix")
	}
	return &countingBody{r: io.MultiReader(
		strings.NewReader(prefix),
		io.LimitReader(repeatByte('a'), pad),
		strings.NewReader(suffix),
	)}
}

func (b *countingBody) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	b.read += int64(n)
	return n, err
}

type repeatByte byte

func (c repeatByte) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = byte(c)
	}
	return len(p), nil
}

// bodyRoute is one class of route that reads a JSON body.
type bodyRoute struct {
	name           string
	method, path   string
	prefix, suffix string // a valid JSON document once padded
	limit          int64
	readsAll       bool // the handler reads an in-limit body to the end
	jsonRPC        bool // the 413 is a JSON-RPC error
}

func bodyRoutes() []bodyRoute {
	return []bodyRoute{
		{name: "mcp proxy", method: http.MethodPost, path: "/mcp/demo",
			prefix: `{"jsonrpc":"2.0","id":7,"method":"ping","params":{"pad":"`, suffix: `"}}`,
			limit: testCeiling, readsAll: true, jsonRPC: true},
		{name: "direct invocation", method: http.MethodPost, path: "/api/v1/invocations",
			prefix: `{"server":"demo","tool":"echo","arguments":{"pad":"`, suffix: `"}}`,
			limit: testCeiling, readsAll: true},
		{name: "hook submit", method: http.MethodPost, path: "/api/v1/external/invocations",
			prefix: `{"server":"demo","tool":"echo","arguments":{"pad":"`, suffix: `"}}`,
			limit: testCeiling, readsAll: true},
		{name: "hook result", method: http.MethodPatch, path: "/api/v1/external/invocations/inv_1",
			prefix: `{"execution_status":"succeeded","result":{"pad":"`, suffix: `"}}`,
			limit: testCeiling, readsAll: true},
		{name: "agent plan", method: http.MethodPost, path: "/api/v1/external/plans",
			prefix: `{"goal":"`, suffix: `"}`,
			limit: testAPILimit, readsAll: true},
		{name: "operator api", method: http.MethodPost, path: "/api/v1/rules",
			prefix: `{"action":"allow","description":"`, suffix: `"}`,
			limit: testAPILimit, readsAll: true},
		{name: "embedder route", method: http.MethodPost, path: "/hooks/embedder",
			prefix: `{"pad":"`, suffix: `"}`,
			limit: testCeiling, readsAll: true},
	}
}

func bodyLimitHandler() http.Handler {
	h := NewHandler(&stubService{}, stubServerService{}, nil, &stubRulesRepo{}, nil, nil, nil, nil, nil, nil)
	h.AddExtraRoutes(func(mux *http.ServeMux) {
		mux.HandleFunc("POST /hooks/embedder", func(w http.ResponseWriter, r *http.Request) {
			if _, err := io.ReadAll(r.Body); err != nil {
				writeError(w, http.StatusBadRequest, "unreadable body")
				return
			}
			w.WriteHeader(http.StatusNoContent)
		})
	})
	return h.Routes()
}

// sendBody serves a body of size bytes to route, with its length declared
// (Content-Length) or unknown (chunked).
func sendBody(t *testing.T, handler http.Handler, route bodyRoute, size int64, declared bool) (*httptest.ResponseRecorder, *countingBody) {
	t.Helper()
	body := newCountingBody(route.prefix, route.suffix, size)
	req := httptest.NewRequest(route.method, route.path, body)
	req.Header.Set("Content-Type", "application/json")
	if declared {
		req.ContentLength = size
	} else {
		req.ContentLength = -1
		req.TransferEncoding = []string{"chunked"}
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec, body
}

func lengthMode(declared bool) string {
	if declared {
		return "declared"
	}
	return "chunked"
}

func TestRequestBodyOverLimitIsRefusedWith413(t *testing.T) {
	handler := bodyLimitHandler()
	for _, route := range bodyRoutes() {
		for _, declared := range []bool{true, false} {
			t.Run(route.name+"/"+lengthMode(declared), func(t *testing.T) {
				size := route.limit + 1<<20
				rec, body := sendBody(t, handler, route, size, declared)
				if rec.Code != http.StatusRequestEntityTooLarge {
					t.Fatalf("status = %d, want 413 (read %d of %d bytes); body %.200s", rec.Code, body.read, size, rec.Body.String())
				}
				// A declared length is refused before reading; an unknown one
				// is cut off one byte past the limit.
				maxRead := route.limit + 1
				if declared {
					maxRead = 0
				}
				if body.read > maxRead {
					t.Fatalf("read %d bytes of a %d-byte body, want at most %d", body.read, size, maxRead)
				}
				assertTooLargeBody(t, rec, route)
			})
		}
	}
}

func TestRequestBodyAtLimitIsAccepted(t *testing.T) {
	handler := bodyLimitHandler()
	for _, route := range bodyRoutes() {
		for _, declared := range []bool{true, false} {
			t.Run(route.name+"/"+lengthMode(declared), func(t *testing.T) {
				rec, body := sendBody(t, handler, route, route.limit, declared)
				if rec.Code == http.StatusRequestEntityTooLarge {
					t.Fatalf("status = 413 for a body at the limit; body %.200s", rec.Body.String())
				}
				if route.readsAll && body.read != route.limit {
					t.Fatalf("handler read %d bytes, want all %d", body.read, route.limit)
				}
			})
		}
	}
}

func assertTooLargeBody(t *testing.T, rec *httptest.ResponseRecorder, route bodyRoute) {
	t.Helper()
	if route.jsonRPC {
		var resp struct {
			JSONRPC string          `json:"jsonrpc"`
			ID      json.RawMessage `json:"id"`
			Error   struct {
				Code    int    `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("413 body is not JSON-RPC: %v: %s", err, rec.Body.String())
		}
		if resp.JSONRPC != "2.0" || string(resp.ID) != "null" || resp.Error.Code != -32600 || !strings.Contains(resp.Error.Message, "too large") {
			t.Fatalf("413 JSON-RPC body = %s", rec.Body.String())
		}
		return
	}
	var resp struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || !strings.Contains(resp.Error.Message, "too large") {
		t.Fatalf("413 body = %s (%v)", rec.Body.String(), err)
	}
}

// A GET carries no body: the limit leaves it, and a streaming response,
// alone.
func TestRequestBodyLimitLeavesBodilessRequestsAlone(t *testing.T) {
	rec := httptest.NewRecorder()
	bodyLimitHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /healthz = %d", rec.Code)
	}
}
