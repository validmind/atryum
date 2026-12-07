package api

import (
	"testing"

	"github.com/validmind/atryum/internal/mcp"
)

func TestToOperatorServerShowsCredentialError(t *testing.T) {
	view := toOperatorServer(mcp.Upstream{Name: "locked", Mode: mcp.UpstreamModeHTTP, Enabled: true, CredentialError: `server "locked" auth token: key missing`})
	if view.LastErrorSummary == nil || *view.LastErrorSummary == "" || view.ActionRequired == nil || view.LastCheckOK {
		t.Fatalf("view should carry the error and an action: %+v", view)
	}
	if view.HasAuthToken {
		t.Fatal("blank credentials must not read as a stored token")
	}
}
