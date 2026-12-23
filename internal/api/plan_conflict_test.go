package api

import (
	"net/http"
	"testing"
)

// A plan decision that finds the plan already decided, cancelled or expired
// is 409 Conflict and changes nothing; a missing plan is 404.
func TestPlanDecisionOnDecidedPlanIsConflict(t *testing.T) {
	env := newReviewEnv(t, false)
	id := env.pendingPlan()
	if rec := env.post(reviewerJWT, "/api/v1/plans/"+id+"/deny", `{"message":"no"}`); rec.Code != http.StatusOK {
		t.Fatalf("deny: status = %d, body %s", rec.Code, rec.Body.String())
	}
	for _, path := range []string{"/approve", "/deny", "/expire"} {
		if rec := env.post(reviewerJWT, "/api/v1/plans/"+id+path, `{}`); rec.Code != http.StatusConflict {
			t.Fatalf("%s on a denied plan: status = %d, want 409; body %s", path, rec.Code, rec.Body.String())
		}
	}
	if rec := env.post(reviewerJWT, "/api/v1/plans/"+id+"/revise", `{"feedback":"x"}`); rec.Code != http.StatusConflict {
		t.Fatalf("revise on a denied plan: status = %d, want 409", rec.Code)
	}
	if rec := env.post(reviewerJWT, "/api/v1/plans/plan_missing/approve", `{}`); rec.Code != http.StatusNotFound {
		t.Fatalf("approve a missing plan: status = %d, want 404", rec.Code)
	}
}
