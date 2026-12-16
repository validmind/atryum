package atryum

import (
	"bytes"
	"errors"
	"log"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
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
