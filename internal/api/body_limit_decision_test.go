package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// decisionRecorder records approve and deny calls, which stubService drops.
type decisionRecorder struct {
	*stubService
	approved, denied []string
}

func (d *decisionRecorder) Approve(_ context.Context, id, _ string) error {
	d.approved = append(d.approved, id)
	return nil
}

func (d *decisionRecorder) Deny(_ context.Context, id, _, _ string) error {
	d.denied = append(d.denied, id)
	return nil
}

// acted reports whether any decision or creation reached the service.
func (d *decisionRecorder) acted() bool {
	s := d.stubService
	return len(d.approved)+len(d.denied) > 0 || s.planApproveID != "" || s.planDenyID != "" ||
		s.planReviseID != "" || s.createSessionReq != nil
}

// The handlers whose body is optional: an empty body is fine, but a body cut
// off at the limit (or one that isn't JSON) must stop the action, not let it
// go ahead without, say, the approval's create_rule.
func optionalBodyRoutes() []bodyRoute {
	return []bodyRoute{
		{name: "approve invocation", method: http.MethodPost, path: "/api/v1/review/invocations/inv_1/approve",
			prefix: `{"create_rule":{"action":"auto_approve","tool_patterns":["*"]},"actor_id":"`, suffix: `"}`, limit: testAPILimit},
		{name: "deny invocation", method: http.MethodPost, path: "/api/v1/review/invocations/inv_1/deny",
			prefix: `{"create_rule":{"action":"auto_deny","tool_patterns":["*"]},"reason":"`, suffix: `"}`, limit: testAPILimit},
		{name: "approve plan", method: http.MethodPost, path: "/api/v1/plans/plan_1/approve",
			prefix: `{"ttl_seconds":60,"pad":"`, suffix: `"}`, limit: testAPILimit},
		{name: "deny plan", method: http.MethodPost, path: "/api/v1/plans/plan_1/deny",
			prefix: `{"message":"`, suffix: `"}`, limit: testAPILimit},
		{name: "revise plan", method: http.MethodPost, path: "/api/v1/plans/plan_1/revise",
			prefix: `{"feedback":"`, suffix: `"}`, limit: testAPILimit},
		{name: "create session", method: http.MethodPost, path: "/api/v1/external/sessions",
			prefix: `{"agent_id":"agent-1","pad":"`, suffix: `"}`, limit: testAPILimit},
	}
}

func newDecisionHandler() (*decisionRecorder, http.Handler) {
	svc := &decisionRecorder{stubService: &stubService{}}
	h := NewHandler(svc, stubServerService{}, nil, &stubRulesRepo{}, nil, nil, nil, nil, nil, nil)
	return svc, h.Routes()
}

func TestOptionalBodyOverLimitStopsTheAction(t *testing.T) {
	for _, route := range optionalBodyRoutes() {
		for _, declared := range []bool{true, false} {
			t.Run(route.name+"/"+lengthMode(declared), func(t *testing.T) {
				svc, handler := newDecisionHandler()
				rec, body := sendBody(t, handler, route, route.limit+1<<20, declared)
				if rec.Code != http.StatusRequestEntityTooLarge {
					t.Fatalf("status = %d, want 413 (read %d bytes); body %.200s", rec.Code, body.read, rec.Body.String())
				}
				if svc.acted() {
					t.Fatalf("the action went ahead on a body over the limit: %+v", svc)
				}
				if body.read > route.limit+1 {
					t.Fatalf("read %d bytes, want at most %d", body.read, route.limit+1)
				}
			})
		}
	}
}

func TestOptionalBodyInvalidJSONStopsTheAction(t *testing.T) {
	for _, route := range optionalBodyRoutes() {
		t.Run(route.name, func(t *testing.T) {
			svc, handler := newDecisionHandler()
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, httptest.NewRequest(route.method, route.path, strings.NewReader(`{"create_rule":`)))
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400", rec.Code)
			}
			if svc.acted() {
				t.Fatalf("the action went ahead on a body that isn't JSON")
			}
		})
	}
}

// An empty body still works where the body is optional.
func TestOptionalBodyEmptyStillActs(t *testing.T) {
	for _, path := range []string{"/api/v1/review/invocations/inv_1/approve", "/api/v1/review/invocations/inv_1/deny", "/api/v1/plans/plan_1/approve", "/api/v1/plans/plan_1/deny", "/api/v1/external/sessions"} {
		t.Run(path, func(t *testing.T) {
			svc, handler := newDecisionHandler()
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, path, nil))
			if !svc.acted() {
				t.Fatalf("status = %d and no action for an empty body; body %s", rec.Code, rec.Body.String())
			}
		})
	}
}
