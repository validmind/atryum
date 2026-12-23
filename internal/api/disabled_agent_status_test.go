package api

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/validmind/atryum/internal/auth"
	"github.com/validmind/atryum/internal/invocation"
	"github.com/validmind/atryum/internal/mcp"
)

// A disabled agent's tool call is a 403, not a 400 the caller might retry.
func TestDisabledAgentIsForbidden(t *testing.T) {
	err := fmt.Errorf("%w: payments-cli", invocation.ErrAgentDisabled)
	if got := submitErrorStatus(err); got != http.StatusForbidden {
		t.Fatalf("submitErrorStatus = %d, want 403", got)
	}
	if got := submitErrorStatus(invocation.ErrIdempotencyConflict); got != http.StatusConflict {
		t.Fatalf("idempotency conflict = %d, want 409", got)
	}
}

// disabledAgentService is a stubService whose agent "off-cli" is disabled,
// and which counts what reaches the upstream through envelope forwarding.
type disabledAgentService struct {
	*stubService
	forwarded int
}

func (s *disabledAgentService) RefuseDisabledAgent(_ context.Context, agentID string) error {
	if agentID == "off-cli" {
		return fmt.Errorf("%w: %s", invocation.ErrAgentDisabled, agentID)
	}
	return nil
}

func (s *disabledAgentService) ForwardEnvelope(ctx context.Context, u mcp.Upstream, e mcp.Envelope, v string) (mcp.ForwardResult, error) {
	s.forwarded++
	return s.stubService.ForwardEnvelope(ctx, u, e, v)
}

// MCP methods other than initialize, tools/list and tools/call are refused
// for a disabled agent with a 403, like its tool calls, and never reach the
// upstream, whether or not the method gate would forward them. An enabled
// agent's allowlisted methods (ping) are forwarded as before.
func TestMCPForwardedMethodsRefusedForDisabledAgent(t *testing.T) {
	svc := &disabledAgentService{stubService: &stubService{
		upstream: mcp.Upstream{Name: "demo", Mode: mcp.UpstreamModeHTTP},
		forward:  mcp.ForwardResult{StatusCode: http.StatusOK, Body: []byte(`{"jsonrpc":"2.0","id":1,"result":{}}`), ContentType: "application/json"},
	}}
	h := NewHandler(svc, stubServerService{}, nil, nil, nil, nil, nil, nil, nil, nil)
	call := func(agentID, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/mcp/demo", strings.NewReader(body))
		req.Header.Set("Accept", "application/json")
		req = req.WithContext(auth.WithIdentity(req.Context(), auth.Identity{AgentID: agentID, Method: auth.IdentityMethodJWT}))
		w := httptest.NewRecorder()
		h.handleMCPProxy(w, req, "demo")
		return w
	}

	for _, body := range []string{
		`{"jsonrpc":"2.0","id":1,"method":"resources/list","params":{}}`,
		`{"jsonrpc":"2.0","id":1,"method":"ping","params":{}}`,
		`{"jsonrpc":"2.0","method":"notifications/custom","params":{}}`,
	} {
		w := call("off-cli", body)
		if w.Code != http.StatusForbidden {
			t.Fatalf("disabled agent %s: status %d, want 403 (%s)", body, w.Code, w.Body.String())
		}
	}
	if w := call("off-cli", `{"jsonrpc":"2.0","id":1,"method":"resources/list","params":{}}`); !strings.Contains(w.Body.String(), "agent is disabled") {
		t.Fatalf("disabled agent: body %s, want the JSON-RPC error to say the agent is disabled", w.Body.String())
	}
	if svc.forwarded != 0 {
		t.Fatalf("a disabled agent's methods reached the upstream %d times", svc.forwarded)
	}

	if w := call("on-cli", `{"jsonrpc":"2.0","id":1,"method":"ping","params":{}}`); w.Code != http.StatusOK || svc.forwarded != 1 {
		t.Fatalf("enabled agent: status %d, forwarded %d; want 200 and forwarded once", w.Code, svc.forwarded)
	}
}
