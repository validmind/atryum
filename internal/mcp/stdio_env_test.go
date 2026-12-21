package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// stdioHelperFlag marks the test binary, re-run as a child, as a fake stdio
// MCP server. It reaches the child through the server's configured env, the
// way a real server's settings do.
const (
	stdioHelperFlag    = "ATRYUM_TEST_STDIO_HELPER"
	stdioHelperDumpEnv = "ATRYUM_TEST_STDIO_ENV_DUMP"
	stdioSentinel      = "sentinel-must-not-reach-child-6b1f"
)

// TestStdioHelperProcess is the fake MCP server. It writes the environment it
// was started with, and whether it can resolve a binary through its own PATH,
// to the dump file, then answers initialize, tools/list and tools/call.
func TestStdioHelperProcess(t *testing.T) {
	if os.Getenv(stdioHelperFlag) != "1" {
		t.Skip("helper process only")
	}
	_, lookErr := exec.LookPath("sh")
	dump := map[string]any{"env": os.Environ(), "path_resolves_sh": lookErr == nil}
	b, _ := json.Marshal(dump)
	if err := os.WriteFile(os.Getenv(stdioHelperDumpEnv), b, 0o600); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	in := bufio.NewScanner(os.Stdin)
	for in.Scan() {
		var msg struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		if json.Unmarshal(in.Bytes(), &msg) != nil || len(msg.ID) == 0 {
			continue
		}
		var result any = map[string]any{}
		switch msg.Method {
		case "tools/list":
			result = map[string]any{"tools": []any{}}
		case "tools/call":
			result = map[string]any{"content": []any{map[string]any{"type": "text", "text": "ok"}}}
		}
		out, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": result})
		fmt.Println(string(out))
	}
	os.Exit(0)
}

type stdioChildView struct {
	env            map[string]string
	pathResolvesSh bool
}

// spawnStdioHelper runs the helper through each stdio path (connection test,
// tools/list, tools/call) and returns what each child saw.
func spawnStdioHelper(t *testing.T, env map[string]string) []stdioChildView {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	c := NewHTTPClient()
	var views []stdioChildView
	for _, path := range []string{"test", "list", "invoke"} {
		dumpFile := filepath.Join(t.TempDir(), "env.json")
		configured := map[string]string{stdioHelperFlag: "1", stdioHelperDumpEnv: dumpFile}
		for k, v := range env {
			configured[k] = v
		}
		up := Upstream{Name: "helper", Mode: UpstreamModeStdio, Command: exe, Args: []string{"-test.run=^TestStdioHelperProcess$"}, Env: configured, Enabled: true}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		switch path {
		case "test":
			if res := c.TestConnection(ctx, up); !res.Ok {
				t.Fatalf("connection test: %s", res.Message)
			}
		case "list":
			if _, err := c.ListTools(ctx, up); err != nil {
				t.Fatalf("tools/list: %v", err)
			}
		case "invoke":
			if _, err := c.Invoke(ctx, up, "noop", map[string]any{}, nil); err != nil {
				t.Fatalf("tools/call: %v", err)
			}
		}
		cancel()
		raw, err := os.ReadFile(dumpFile)
		if err != nil {
			t.Fatalf("%s: child left no env dump: %v", path, err)
		}
		var dump struct {
			Env            []string `json:"env"`
			PathResolvesSh bool     `json:"path_resolves_sh"`
		}
		if err := json.Unmarshal(raw, &dump); err != nil {
			t.Fatal(err)
		}
		view := stdioChildView{env: map[string]string{}, pathResolvesSh: dump.PathResolvesSh}
		for _, kv := range dump.Env {
			if k, v, ok := strings.Cut(kv, "="); ok {
				view.env[k] = v
			}
		}
		views = append(views, view)
	}
	return views
}

// Atryum's own secrets live in its environment. A stdio MCP server is a
// separate program, possibly third-party, and must never see them.
func TestStdioChildDoesNotInheritAtryumSecrets(t *testing.T) {
	for _, name := range []string{"ATRYUM_OPERATOR_TOKEN", "ANTHROPIC_API_KEY", "VM_MACHINE_SECRET", "DATABASE_URL", "SOME_UNRELATED_HOST_VAR"} {
		t.Setenv(name, stdioSentinel)
	}
	for _, view := range spawnStdioHelper(t, nil) {
		for k, v := range view.env {
			if strings.Contains(v, stdioSentinel) {
				t.Errorf("child saw %s from Atryum's environment", k)
			}
		}
	}
}

func TestStdioChildGetsConfiguredEnvAndWorkingPath(t *testing.T) {
	t.Setenv("SHORTCUT_API_TOKEN", "from-host")
	for _, view := range spawnStdioHelper(t, map[string]string{"SHORTCUT_API_TOKEN": "configured", "PATH": os.Getenv("PATH")}) {
		if got := view.env["SHORTCUT_API_TOKEN"]; got != "configured" {
			t.Errorf("SHORTCUT_API_TOKEN = %q, want the configured value", got)
		}
	}
	// With no PATH configured, the child gets the host's PATH and can
	// resolve a binary itself, as npx and uvx need to.
	for _, view := range spawnStdioHelper(t, nil) {
		if view.env["PATH"] != os.Getenv("PATH") {
			t.Errorf("child PATH = %q, want the host's", view.env["PATH"])
		}
		if !view.pathResolvesSh {
			t.Error("child could not resolve sh through its PATH")
		}
	}
}

func TestStdioPassthroughIsExplicitAndRefusesAtryumSecrets(t *testing.T) {
	t.Setenv("CORP_PROXY_URL", "http://proxy.example:3128")
	t.Setenv("NOT_LISTED", stdioSentinel)
	t.Setenv("ATRYUM_OPERATOR_TOKEN", stdioSentinel)
	t.Setenv("VM_API_SECRET", stdioSentinel)
	t.Setenv("ANTHROPIC_API_KEY", stdioSentinel)
	t.Setenv("DATABASE_URL", stdioSentinel)
	passthrough := "CORP_PROXY_URL, ATRYUM_OPERATOR_TOKEN VM_API_SECRET,anthropic_api_key,DATABASE_URL,MISSING_ON_HOST"
	for _, view := range spawnStdioHelper(t, map[string]string{StdioPassthroughEnvKey: passthrough}) {
		if got := view.env["CORP_PROXY_URL"]; got != "http://proxy.example:3128" {
			t.Errorf("CORP_PROXY_URL = %q, want it passed through", got)
		}
		if _, ok := view.env[StdioPassthroughEnvKey]; ok {
			t.Errorf("child saw the reserved %s setting", StdioPassthroughEnvKey)
		}
		if _, ok := view.env["MISSING_ON_HOST"]; ok {
			t.Error("a passthrough name unset on the host was set in the child")
		}
		for k, v := range view.env {
			if strings.Contains(v, stdioSentinel) {
				t.Errorf("child saw %s from Atryum's environment", k)
			}
		}
	}
}

func TestStdioEnvConfiguredOverridesBaseline(t *testing.T) {
	lookup := func(k string) (string, bool) {
		if k == "HOME" {
			return "/home/atryum", true
		}
		return "", false
	}
	env, refused := stdioEnvFrom(lookup, map[string]string{"HOME": "/srv/mcp"}, false)
	if len(refused) != 0 {
		t.Fatalf("refused = %v", refused)
	}
	var homes []string
	for _, kv := range env {
		if strings.HasPrefix(kv, "HOME=") {
			homes = append(homes, kv)
		}
	}
	if strings.Join(homes, ",") != "HOME=/srv/mcp" {
		t.Fatalf("HOME entries = %v, want one, the configured value", homes)
	}
}

// On Windows env names are case-insensitive, and a child given two spellings
// of one name keeps whichever comes last. Configured env must win however the
// passthrough list spells the name, and the child must get one entry.
func TestStdioEnvConfiguredWinsAcrossCaseWhenFolding(t *testing.T) {
	lookup := func(k string) (string, bool) {
		switch k {
		case "PATH", "path":
			return `C:\host`, true
		}
		return "", false
	}
	configured := map[string]string{"PATH": `C:\configured`, StdioPassthroughEnvKey: "path", "atryum_passthrough_env": "x"}
	env, _ := stdioEnvFrom(lookup, configured, true)
	var paths []string
	for _, kv := range env {
		if k, _, _ := strings.Cut(kv, "="); strings.EqualFold(k, "PATH") || strings.EqualFold(k, StdioPassthroughEnvKey) {
			paths = append(paths, kv)
		}
	}
	if strings.Join(paths, ",") != `PATH=C:\configured` {
		t.Fatalf("entries = %v, want only the configured PATH", paths)
	}
	// Without folding (Linux, macOS) the two spellings are distinct names.
	env, _ = stdioEnvFrom(lookup, map[string]string{"PATH": "/configured", StdioPassthroughEnvKey: "path"}, false)
	if got := strings.Join(env, ","); !strings.Contains(got, "PATH=/configured") || !strings.Contains(got, `path=C:\host`) {
		t.Fatalf("env = %v, want both distinct names", env)
	}
}

// The reserved key is a setting, not a variable, so any spelling of it is
// read as the passthrough list, checked on save, and kept out of the child.
func TestStdioPassthroughKeyAnyCase(t *testing.T) {
	lookup := func(k string) (string, bool) {
		if k == "MY_VAR" {
			return "host", true
		}
		return "", false
	}
	for _, foldCase := range []bool{false, true} {
		env, _ := stdioEnvFrom(lookup, map[string]string{"Atryum_Passthrough_Env": "MY_VAR"}, foldCase)
		got := strings.Join(env, ",")
		if !strings.Contains(got, "MY_VAR=host") {
			t.Fatalf("foldCase=%v: env = %v, want MY_VAR passed through", foldCase, env)
		}
		if strings.Contains(strings.ToUpper(got), strings.ToUpper(StdioPassthroughEnvKey)) {
			t.Fatalf("foldCase=%v: env = %v, want the reserved key kept out of the child", foldCase, env)
		}
	}
	if err := CheckStdioPassthrough("srv", map[string]string{"atryum_passthrough_env": "ATRYUM_OPERATOR_TOKEN"}); err == nil {
		t.Fatal("CheckStdioPassthrough accepted a refused name under a lower-case key")
	}
}

// Test on a "shortcut" server whose token comes from the host by passthrough
// reaches initialize instead of reporting a missing credential.
func TestStdioConnectionTestCountsPassthroughCredential(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("SHORTCUT_API_TOKEN", "x")
	res := NewHTTPClient().TestConnection(context.Background(), Upstream{
		Name:    "shortcut",
		Enabled: true,
		Mode:    UpstreamModeStdio,
		Command: exe,
		Args:    []string{"-test.run=^TestStdioHelperProcess$"},
		Env: map[string]string{
			stdioHelperFlag:        "1",
			stdioHelperDumpEnv:     filepath.Join(t.TempDir(), "env"),
			StdioPassthroughEnvKey: "SHORTCUT_API_TOKEN",
		},
	})
	if res.Message == "missing credential environment variable" || res.Message == "server is disabled" {
		t.Fatalf("Test = %+v, want the passthrough token counted as a credential", res)
	}
}

// A passthrough entry that can't be a variable name is refused, so a glob or
// a wrong separator fails on save instead of silently passing nothing.
func TestCheckStdioPassthroughRefusesNonNames(t *testing.T) {
	for _, list := range []string{"NPM_CONFIG_*", "HTTPS_PROXY;NO_PROXY", "HTTPS_PROXY:NO_PROXY", `"HTTPS_PROXY"`, "A=B", "$HOME", "MY-VAR", "MY.VAR", "MY%VAR", "MY@VAR", "MY+VAR", "MY/VAR", `MY\VAR`, "MY#VAR", "1VAR"} {
		err := CheckStdioPassthrough("srv", map[string]string{StdioPassthroughEnvKey: list})
		if err == nil || !strings.Contains(err.Error(), "separated by commas or spaces") {
			t.Errorf("list %q: err = %v, want a refusal explaining the format", list, err)
		}
	}
	if err := CheckStdioPassthrough("srv", map[string]string{StdioPassthroughEnvKey: "HTTPS_PROXY, NO_PROXY npm_config_cache"}); err != nil {
		t.Errorf("valid list refused: %v", err)
	}
}
