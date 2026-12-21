package api

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/validmind/atryum/internal/invocation"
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
