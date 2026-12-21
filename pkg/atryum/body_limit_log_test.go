package atryum

import (
	"strings"
	"testing"

	"github.com/validmind/atryum/internal/api"
)

func TestBodyLimitLogLines(t *testing.T) {
	lines := startupBodyLimitLines(10<<20, 1<<20)
	if len(lines) != 1 || !strings.Contains(lines[0], "10485760 bytes") || !strings.Contains(lines[0], "1048576 bytes") {
		t.Fatalf("lines = %q", lines)
	}
	lines = startupBodyLimitLines(1<<20, 2<<20)
	if len(lines) != 2 || !strings.Contains(lines[0], "1048576 bytes on the operator API") ||
		!strings.HasPrefix(lines[1], "WARNING:") || !strings.Contains(lines[1], "(2097152)") || !strings.Contains(lines[1], "the ceiling applies") {
		t.Fatalf("lines = %q", lines)
	}
	// Only the ceiling lowered: both limits are the ceiling, and no warning
	// names a key the operator never set.
	lines = startupBodyLimitLines(524288, 0)
	if len(lines) != 1 || !strings.Contains(lines[0], "524288 bytes on every route") || !strings.Contains(lines[0], "524288 bytes on the operator API") {
		t.Fatalf("lines = %q", lines)
	}
}

// startupBodyLimitLines is what startup logs for these [server] values.
func startupBodyLimitLines(maxBody, maxAPIBody int64) []string {
	h := &api.Handler{}
	h.SetRequestBodyLimits(maxBody, maxAPIBody)
	ceiling, apiLimit := h.RequestBodyLimits()
	return bodyLimitLogLines(ceiling, apiLimit, maxAPIBody)
}
