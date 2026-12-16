package atryum

import (
	"strings"
	"testing"
)

func TestBodyLimitLogLines(t *testing.T) {
	lines := bodyLimitLogLines(10<<20, 1<<20)
	if len(lines) != 1 || !strings.Contains(lines[0], "10485760 bytes") || !strings.Contains(lines[0], "1048576 bytes") {
		t.Fatalf("lines = %q", lines)
	}
	lines = bodyLimitLogLines(1<<20, 2<<20)
	if len(lines) != 2 || !strings.HasPrefix(lines[1], "WARNING:") || !strings.Contains(lines[1], "the ceiling applies") {
		t.Fatalf("lines = %q", lines)
	}
}
