package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/validmind/atryum/internal/bodycap"
)

// oversizeStdioServer writes a script that answers initialize with a line
// longer than the cap, after a note on stderr, then keeps writing: a server
// stuck on a full stdout pipe, which never exits on its own.
func oversizeStdioServer(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not available")
	}
	script := filepath.Join(t.TempDir(), "oversize.sh")
	content := `#!/usr/bin/env bash
# With "late", answer initialize, then send the oversized reply to the next
# request; otherwise send it to initialize.
big() {
  echo "server note" >&2
  printf '{"jsonrpc":"2.0","id":%s,"result":{"pad":"' "$1"
  head -c 33554432 /dev/zero | tr '\0' 'a'
  printf '"}}\n'
  sleep 60
}
while IFS= read -r line; do
  [[ "$line" =~ \"id\":([0-9]+) ]] && id="${BASH_REMATCH[1]}" || continue
  if [[ "$1" == late && "$line" == *'"method":"initialize"'* ]]; then
    printf '{"jsonrpc":"2.0","id":%s,"result":{"capabilities":{}}}\n' "$id"
    continue
  fi
  big "$id"
done
`
	if err := os.WriteFile(script, []byte(content), 0o755); err != nil {
		t.Fatal(err)
	}
	return script
}

// An oversized stdio reply fails the call at once, with the size error even
// when the server wrote to stderr, not after the call's whole timeout while
// the server blocks on its stdout pipe.
func TestOversizedStdioReplyFailsPromptly(t *testing.T) {
	script := oversizeStdioServer(t)
	upstream := Upstream{Name: "big", Mode: UpstreamModeStdio, Command: script, Args: []string{"late"}}
	c := NewHTTPClient()

	run := func(name string, call func(ctx context.Context) error) {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			started := time.Now()
			err := call(ctx)
			if elapsed := time.Since(started); elapsed > 10*time.Second {
				t.Fatalf("took %s, want well under the 20s timeout", elapsed)
			}
			if !errors.Is(err, bodycap.ErrTooLarge) {
				t.Fatalf("err = %v, want the size-cap error", err)
			}
		})
	}
	run("invoke", func(ctx context.Context) error {
		_, err := c.Invoke(ctx, upstream, "t", map[string]any{}, nil)
		return err
	})
	run("list", func(ctx context.Context) error {
		_, err := c.ListTools(ctx, upstream)
		return err
	})
	t.Run("test", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		started := time.Now()
		res := c.TestConnection(ctx, Upstream{Name: "big", Mode: UpstreamModeStdio, Command: script, Enabled: true})
		if elapsed := time.Since(started); elapsed > 10*time.Second {
			t.Fatalf("took %s, want well under the 20s timeout", elapsed)
		}
		if res.Ok || !strings.Contains(res.Message, "larger than the limit") {
			t.Fatalf("connection test = %+v, want a failure naming the size limit", res)
		}
	})
}

// An SSE reply line between the old 4 MiB scanner limit and the 10 MiB result
// cap is read, as the README promises.
func TestSSEReplyUpToTheResultCap(t *testing.T) {
	payload := `{"jsonrpc":"2.0","id":1,"result":` + paddedJSON(`"content":[]`, 6<<20) + "}"
	got, err := extractSSEJSONRPCResponse(strings.NewReader("event: message\ndata: "+payload+"\n\n"), json.RawMessage("1"))
	if err != nil || len(got) < 6<<20 {
		t.Fatalf("6 MiB SSE reply: len=%d err=%v", len(got), err)
	}
}
