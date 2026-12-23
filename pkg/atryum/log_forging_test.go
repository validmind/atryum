package atryum

import (
	"bytes"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/validmind/atryum/internal/mcp"
)

// forgedLogValue is what an agent or upstream could put in a tool name,
// argument, session id or reply: a CR/LF followed by a fake record.
const forgedLogValue = "read_file\nlevel=ERROR msg=\"forged\"\r\nlevel=WARN msg=forged2"

// TestRunLogsAValueWithNewlinesOnOneLine runs `atryum run` in a child process
// with a config path that holds CR/LF. Loading it fails, and the error, which
// carries the path, must reach stderr as one line.
func TestRunLogsAValueWithNewlinesOnOneLine(t *testing.T) {
	if dir := os.Getenv("ATRYUM_LOG_FORGING_CONFIG_DIR"); dir != "" {
		os.Args = []string{"atryum", "run", "--config", dir}
		Main()
		os.Exit(0)
	}

	// A directory, so the config can't be read and Load reports the path.
	dir := filepath.Join(t.TempDir(), forgedLogValue)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Skipf("filesystem refuses CR/LF in names: %v", err)
	}

	cmd := exec.Command(os.Args[0], "-test.run=^TestRunLogsAValueWithNewlinesOnOneLine$")
	cmd.Env = append(os.Environ(), "ATRYUM_LOG_FORGING_CONFIG_DIR="+dir)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	err := cmd.Run()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		t.Fatalf("atryum run should fail on an unreadable config, got err=%v stderr=%q", err, stderr.String())
	}

	out := stderr.String()
	if !strings.Contains(out, "load config") {
		t.Fatalf("stderr should report the config error, got %q", out)
	}
	assertOneLinePerRecord(t, out, 1)
}

// TestConfiguredLoggingKeepsAgentValuesOnOneLine covers the shapes the
// gateway's log sites use once `atryum run` has configured logging: the log
// package's interpolated Printf (auth, MCP debug, handlers) and slog messages
// and attributes.
func TestConfiguredLoggingKeepsAgentValuesOnOneLine(t *testing.T) {
	prevSlog, prevOut, prevFlags, prevPrefix := slog.Default(), log.Writer(), log.Flags(), log.Prefix()
	t.Cleanup(func() {
		slog.SetDefault(prevSlog)
		log.SetOutput(prevOut)
		log.SetFlags(prevFlags)
		log.SetPrefix(prevPrefix)
	})

	var buf bytes.Buffer
	if err := configureLogging(&buf, "debug"); err != nil {
		t.Fatal(err)
	}

	log.Printf("[mcp] tools/call server=%s tool=%s", "github", forgedLogValue)
	log.Printf("[auth] invalid_token description=%q", forgedLogValue)
	log.Printf("[mcp] trace payload=%v", map[string]any{"reply": forgedLogValue})
	slog.Info("tool call " + forgedLogValue)
	slog.Warn("upstream reply", "body", forgedLogValue, "session_id", forgedLogValue)
	slog.Debug("hook", "args", []string{forgedLogValue})

	assertOneLinePerRecord(t, buf.String(), 6)
}

// TestMaskedDebugLinesStayOnOneLine covers the debug lines that mask secrets
// before logging (ATRYUM_MCP_DEBUG in the gateway, invocation service and
// mcp-auth): they log mcp.RedactSecretsForLog's output with log.Print. The
// masking stops at a line break, so the handler still has to keep what
// follows on the same line, and quoting must not undo the mask.
func TestMaskedDebugLinesStayOnOneLine(t *testing.T) {
	prevSlog, prevOut, prevFlags, prevPrefix := slog.Default(), log.Writer(), log.Flags(), log.Prefix()
	t.Cleanup(func() {
		slog.SetDefault(prevSlog)
		log.SetOutput(prevOut)
		log.SetFlags(prevFlags)
		log.SetPrefix(prevPrefix)
	})

	var buf bytes.Buffer
	if err := configureLogging(&buf, "debug"); err != nil {
		t.Fatal(err)
	}

	const secret = "s3cr3t-value"
	debugLine := func(prefix, format string, args ...any) {
		log.Print(prefix + mcp.RedactSecretsForLog(fmt.Sprintf(format, args...)))
	}
	debugLine("[mcp] ", "tools/call tool=%s args=%v", forgedLogValue, map[string]any{"api_key": secret + "\n" + forgedLogValue})
	debugLine("[mcp] ", "upstream reply %s", `{"access_token":"`+secret+`","note":"`+forgedLogValue+`"}`)
	debugLine("[mcp-auth] ", "token request client_secret=%s&scope=%s", secret, forgedLogValue)

	out := buf.String()
	if strings.Contains(out, secret) {
		t.Fatalf("a masked debug line printed the secret: %q", out)
	}
	assertOneLinePerRecord(t, out, 3)
}

// assertOneLinePerRecord fails unless out holds exactly want lines and no
// line starts the way a forged record would.
func assertOneLinePerRecord(t *testing.T, out string, want int) {
	t.Helper()
	if strings.ContainsRune(out, '\r') {
		t.Fatalf("log output holds a raw CR: %q", out)
	}
	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	if len(lines) != want {
		t.Fatalf("want %d log line(s), got %d: %q", want, len(lines), out)
	}
	for _, line := range lines {
		if strings.HasPrefix(line, "level=") {
			t.Fatalf("a value started its own log line: %q", line)
		}
	}
}

// TestRunStartupFailureLogsAtError runs `atryum run` in a child process with a
// config path that can't be read. The fatal error must be a level=ERROR
// record, so an operator filtering on errors sees a startup failure.
func TestRunStartupFailureLogsAtError(t *testing.T) {
	if dir := os.Getenv("ATRYUM_FATAL_LEVEL_CONFIG"); dir != "" {
		os.Args = []string{"atryum", "run", "--config", dir}
		Main()
		os.Exit(0)
	}

	// A directory, so Load fails reading it.
	out := runFailingChild(t, "TestRunStartupFailureLogsAtError", "ATRYUM_FATAL_LEVEL_CONFIG="+t.TempDir())
	assertErrorRecord(t, out, "load config")
}

// TestRunServeFailureLogsAtError runs `atryum run` in a child process whose
// listen address is already taken, so the server fails after startup. That
// fatal error must be a level=ERROR record too.
func TestRunServeFailureLogsAtError(t *testing.T) {
	if cfg := os.Getenv("ATRYUM_FATAL_LEVEL_SERVE_CONFIG"); cfg != "" {
		os.Args = []string{"atryum", "run", "--config", cfg}
		Main()
		os.Exit(0)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skipf("can't listen on loopback: %v", err)
	}
	defer ln.Close()

	dir := t.TempDir()
	cfg := filepath.Join(dir, "atryum.toml")
	body := fmt.Sprintf("[server]\nlisten_addr = %q\ndatabase_path = %q\n", ln.Addr().String(), filepath.Join(dir, "atryum.db"))
	if err := os.WriteFile(cfg, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}

	out := runFailingChild(t, "TestRunServeFailureLogsAtError", "ATRYUM_FATAL_LEVEL_SERVE_CONFIG="+cfg)
	assertErrorRecord(t, out, "server failed")
}

// runFailingChild reruns the named test in a child process with env added and
// returns its stderr; the child must exit non-zero.
func runFailingChild(t *testing.T, name, env string) string {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^"+name+"$")
	cmd.Env = append(os.Environ(), env)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	done := make(chan error, 1)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) {
			t.Fatalf("atryum run should fail, got err=%v stderr=%q", err, stderr.String())
		}
	case <-time.After(30 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatalf("atryum run didn't exit; stderr=%q", stderr.String())
	}
	return stderr.String()
}

// assertErrorRecord fails unless out holds a level=ERROR record whose message
// starts with prefix.
func assertErrorRecord(t *testing.T, out, prefix string) {
	t.Helper()
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, `msg="`+prefix) || strings.Contains(line, "msg="+prefix) {
			if !strings.Contains(line, "level=ERROR") {
				t.Fatalf("fatal error should log at level=ERROR, got %q", line)
			}
			return
		}
	}
	t.Fatalf("stderr should report %q, got %q", prefix, out)
}
