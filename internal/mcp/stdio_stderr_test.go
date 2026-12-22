package mcp

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// noisyStderrStdioServer writes a script that writes 8 MiB to stderr before
// answering. With "fail-init" it then exits without answering; with
// "fail-call" it answers initialize and exits on the next request. Either way
// the call fails with the stderr text. With no argument it answers initialize
// and tools/list, which it can only do if none of its stderr writes failed.
func noisyStderrStdioServer(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not available")
	}
	script := filepath.Join(t.TempDir(), "noisy.sh")
	content := `#!/usr/bin/env bash
head -c 8388608 /dev/zero | tr '\0' 'e' >&2 || exit 3
echo >&2 || exit 3
[[ "$1" == fail-init ]] && exit 1
while IFS= read -r line; do
  [[ "$line" =~ \"id\":([0-9]+) ]] && id="${BASH_REMATCH[1]}" || continue
  if [[ "$line" == *'"method":"initialize"'* ]]; then
    printf '{"jsonrpc":"2.0","id":%s,"result":{"capabilities":{}}}\n' "$id"
  elif [[ "$1" == fail-call ]]; then
    exit 1
  else
    printf '{"jsonrpc":"2.0","id":%s,"result":{"tools":[{"name":"t","inputSchema":{"type":"object"}}]}}\n' "$id"
  fi
done
`
	if err := os.WriteFile(script, []byte(content), 0o755); err != nil {
		t.Fatal(err)
	}
	return script
}

// A stdio server's stderr is kept only up to stdioStderrCap, marked as cut,
// and the server never sees a write error for the rest.
func TestStdioStderrIsCapped(t *testing.T) {
	script := noisyStderrStdioServer(t)
	c := NewHTTPClient()
	failInit := Upstream{Name: "noisy", Mode: UpstreamModeStdio, Command: script, Args: []string{"fail-init"}, Enabled: true}
	failCall := Upstream{Name: "noisy", Mode: UpstreamModeStdio, Command: script, Args: []string{"fail-call"}, Enabled: true}
	const maxMessage = stdioStderrCap + 64

	checkMessage := func(t *testing.T, msg string) {
		t.Helper()
		if len(msg) > maxMessage {
			t.Fatalf("error message is %d bytes, want at most %d", len(msg), maxMessage)
		}
		if !strings.Contains(msg, "eeee") || !strings.Contains(msg, stderrTruncatedNote) {
			t.Fatalf("error message should hold the start of stderr and the truncation note; got %d bytes ending %q", len(msg), msg[max(0, len(msg)-80):])
		}
	}
	ctx := func(t *testing.T) context.Context {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		t.Cleanup(cancel)
		return ctx
	}

	t.Run("invoke", func(t *testing.T) {
		_, err := c.Invoke(ctx(t), failCall, "t", map[string]any{}, nil)
		if err == nil {
			t.Fatal("want an error")
		}
		checkMessage(t, err.Error())
	})
	t.Run("list", func(t *testing.T) {
		_, err := c.ListTools(ctx(t), failCall)
		if err == nil {
			t.Fatal("want an error")
		}
		checkMessage(t, err.Error())
	})
	t.Run("test", func(t *testing.T) {
		res := c.TestConnection(ctx(t), failInit)
		if res.Ok {
			t.Fatalf("want a failed connection test")
		}
		checkMessage(t, res.Message)
	})
	t.Run("server keeps working", func(t *testing.T) {
		ok := Upstream{Name: "noisy", Mode: UpstreamModeStdio, Command: script, Enabled: true}
		tools, err := c.ListTools(ctx(t), ok)
		if err != nil || len(tools) != 1 {
			t.Fatalf("list tools from a server with 8 MiB of stderr: tools=%v err=%v", tools, err)
		}
		if res := c.TestConnection(ctx(t), ok); !res.Ok {
			t.Fatalf("connection test = %+v, want ok", res)
		}
	})
}

// Write reports every byte as written, past the cap too, and keeps only the
// first stdioStderrCap of them.
func TestLockedBufferWriteDropsPastCap(t *testing.T) {
	b := new(lockedBuffer)
	chunk := []byte(strings.Repeat("x", 48<<10))
	for i := 0; i < 4; i++ {
		n, err := b.Write(chunk)
		if n != len(chunk) || err != nil {
			t.Fatalf("write %d: n=%d err=%v, want %d, nil", i, n, err, len(chunk))
		}
	}
	if b.Len() != stdioStderrCap {
		t.Fatalf("kept %d bytes, want %d", b.Len(), stdioStderrCap)
	}
	if !strings.HasSuffix(b.String(), stderrTruncatedNote) {
		t.Fatal("String() should end with the truncation note")
	}
	small := new(lockedBuffer)
	_, _ = small.Write([]byte("boom"))
	if small.String() != "boom" {
		t.Fatalf("String() = %q, want no note when nothing was dropped", small.String())
	}
}
