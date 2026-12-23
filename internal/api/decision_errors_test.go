package api

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/validmind/atryum/internal/invocation"
)

// failingDecider answers every approve and deny with err.
type failingDecider struct {
	*stubService
	err error
}

func (d *failingDecider) Approve(context.Context, string, string) error      { return d.err }
func (d *failingDecider) Deny(context.Context, string, string, string) error { return d.err }

// A decision that fails in the store (a Postgres serialization failure, say)
// is the server's fault and answers 500 without the store's text; a refused
// decision (already decided, unknown call) stays the caller's 400.
func TestInvocationDecisionStoreErrorIs500(t *testing.T) {
	storeErr := errors.New(`ERROR: could not serialize access due to concurrent update (SQLSTATE 40001)`)
	for _, decision := range []string{"approve", "deny"} {
		for _, tc := range []struct {
			name string
			err  error
			want int
		}{
			{"store error", storeErr, http.StatusInternalServerError},
			{"already decided", fmt.Errorf("%w: inv_1 is approved", invocation.ErrNotPending), http.StatusBadRequest},
			{"unknown call", sql.ErrNoRows, http.StatusBadRequest},
		} {
			for _, withRule := range []bool{false, true} {
				name := decision + "/" + tc.name
				body := ``
				if withRule {
					name += "/with rule"
					body = `{"create_rule":{"action":"auto_deny","tool_patterns":["bash"]}}`
				}
				t.Run(name, func(t *testing.T) {
					svc := &failingDecider{stubService: &stubService{}, err: tc.err}
					handler := NewHandler(svc, stubServerService{}, nil, &stubRulesRepo{}, nil, nil, nil, nil, nil, nil).Routes()
					req := httptest.NewRequest(http.MethodPost, "/api/v1/review/invocations/inv_1/"+decision, strings.NewReader(body))
					if body != "" {
						req.Header.Set("Content-Type", "application/json")
					}
					rec := httptest.NewRecorder()
					handler.ServeHTTP(rec, req)
					if rec.Code != tc.want {
						t.Fatalf("status = %d, want %d; body %s", rec.Code, tc.want, rec.Body.String())
					}
					if tc.want == http.StatusInternalServerError && strings.Contains(rec.Body.String(), "SQLSTATE") {
						t.Fatalf("500 leaks the store error: %s", rec.Body.String())
					}
				})
			}
		}
	}
}
