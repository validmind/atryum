package atryum

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// gateTOML is a config whose only startup error after the agent-auth gate is
// its log level, so runServer returns before opening a database or listening:
// an error naming allow_unauthenticated_agents means the gate refused, the
// log-level error means the gate let the server through.
func gateTOML(listen, extraServer, rest string) string {
	return "[server]\nlisten_addr = \"" + listen + "\"\nlog_level = \"not-a-level\"\n" + extraServer +
		"\n[backend]\nbase_url = \"\"\n" + rest
}

func runToGate(t *testing.T, toml string, opts ...Option) error {
	t.Helper()
	path := filepath.Join(t.TempDir(), "atryum.toml")
	if err := os.WriteFile(path, []byte(toml), 0o600); err != nil {
		t.Fatal(err)
	}
	return runServer([]string{"-config", path}, buildOptions(opts))
}

func refusedByGate(err error) bool {
	return err != nil && strings.Contains(err.Error(), "allow_unauthenticated_agents")
}

func passedGate(err error) bool {
	return err != nil && strings.Contains(err.Error(), "invalid server.log_level")
}

const enabledIssuer = "[[auth]]\nenabled = true\nissuer = \"https://idp.example.com/\"\naudience = \"atryum\"\n"

// With no agent authentication, the agent routes trust whatever agent_id a
// caller sends. Atryum refuses to start that way unless it listens on
// loopback only or the operator opts in.
func TestUnauthenticatedAgentsNeedLoopbackOrOptIn(t *testing.T) {
	t.Setenv("ATRYUM_ALLOW_UNAUTHENTICATED_AGENTS", "")
	t.Setenv("ATRYUM_AUTH_DEBUG_SKIP_VERIFY", "")
	for name, tc := range map[string]struct {
		toml    string
		env     string
		refused bool
	}{
		"all interfaces, no auth":           {toml: gateTOML(":8080", "", ""), refused: true},
		"0.0.0.0, no auth":                  {toml: gateTOML("0.0.0.0:8080", "", ""), refused: true},
		"[::], no auth":                     {toml: gateTOML("[::]:8080", "", ""), refused: true},
		"private address, no auth":          {toml: gateTOML("10.0.0.5:8080", "", ""), refused: true},
		"host name, no auth":                {toml: gateTOML("atryum.internal:8080", "", ""), refused: true},
		"disabled [[auth]] only":            {toml: gateTOML(":8080", "", "[[auth]]\nenabled = false\nissuer = \"https://idp.example.com/\"\naudience = \"atryum\"\n"), refused: true},
		"auth with skip_verify":             {toml: gateTOML(":8080", "", enabledIssuer+"\n[auth_debug]\nskip_verify = true\n"), refused: true},
		"auth with skip_verify in the env":  {toml: gateTOML(":8080", "", enabledIssuer), env: "skip", refused: true},
		"opted in, config":                  {toml: gateTOML(":8080", "allow_unauthenticated_agents = true\n", "")},
		"opted in, env":                     {toml: gateTOML(":8080", "", ""), env: "allow"},
		"opted in, skip_verify":             {toml: gateTOML(":8080", "allow_unauthenticated_agents = true\n", "[auth_debug]\nskip_verify = true\n")},
		"opt-in set false":                  {toml: gateTOML(":8080", "allow_unauthenticated_agents = false\n", ""), refused: true},
		"loopback 127.0.0.1":                {toml: gateTOML("127.0.0.1:8080", "", "")},
		"loopback 127.0.0.2":                {toml: gateTOML("127.0.0.2:8080", "", "")},
		"loopback ::1":                      {toml: gateTOML("[::1]:8080", "", "")},
		"loopback localhost":                {toml: gateTOML("localhost:8080", "", "")},
		"loopback with skip_verify":         {toml: gateTOML("127.0.0.1:8080", "", "[auth_debug]\nskip_verify = true\n")},
		"[[auth]] issuer, all interfaces":   {toml: gateTOML(":8080", "", enabledIssuer)},
		"[[auth]] issuer, private address":  {toml: gateTOML("10.0.0.5:8080", "", enabledIssuer)},
		"lookalike loopback host, no auth":  {toml: gateTOML("127.0.0.1.example.com:8080", "", ""), refused: true},
		"localhost lookalike host, no auth": {toml: gateTOML("localhost.example.com:8080", "", ""), refused: true},
	} {
		t.Run(name, func(t *testing.T) {
			switch tc.env {
			case "allow":
				t.Setenv("ATRYUM_ALLOW_UNAUTHENTICATED_AGENTS", "true")
			case "skip":
				t.Setenv("ATRYUM_AUTH_DEBUG_SKIP_VERIFY", "1")
			}
			err := runToGate(t, tc.toml)
			if tc.refused && !refusedByGate(err) {
				t.Fatalf("want startup refused naming allow_unauthenticated_agents, got %v", err)
			}
			if !tc.refused && !passedGate(err) {
				t.Fatalf("want startup past the agent-auth check, got %v", err)
			}
		})
	}
}

// An embedder that requires agent authentication (Agent Authority's
// options: WithRequireAgentAuth, a runtime issuer resolver and an external
// decider, no [[auth]] block) is unaffected on any address.
func TestUnauthenticatedAgentsEmbedderWithRequiredAuth(t *testing.T) {
	t.Setenv("ATRYUM_ALLOW_UNAUTHENTICATED_AGENTS", "")
	t.Setenv("ATRYUM_AUTH_DEBUG_SKIP_VERIFY", "")
	opts := []Option{
		WithRequireAgentAuth(),
		WithIssuerResolver(func(context.Context, string) (AuthConfig, bool, error) { return AuthConfig{}, false, nil }),
		WithDecider(func(context.Context, ToolCall) (Decision, error) { return Decision{}, nil }),
		WithAgentAPIKeys(true),
	}
	if err := runToGate(t, gateTOML(":8080", "", ""), opts...); !passedGate(err) {
		t.Fatalf("want startup past the agent-auth check, got %v", err)
	}
}

// An embedder with an external decider but no agent authentication is held
// to the same rule, and opts in with WithAllowUnauthenticatedAgents.
func TestUnauthenticatedAgentsEmbedderOptIn(t *testing.T) {
	t.Setenv("ATRYUM_ALLOW_UNAUTHENTICATED_AGENTS", "")
	t.Setenv("ATRYUM_AUTH_DEBUG_SKIP_VERIFY", "")
	decider := WithDecider(func(context.Context, ToolCall) (Decision, error) { return Decision{}, nil })
	if err := runToGate(t, gateTOML(":8080", "", ""), decider); !refusedByGate(err) {
		t.Fatalf("decider without auth: want startup refused, got %v", err)
	}
	if err := runToGate(t, gateTOML(":8080", "", ""), decider, WithAllowUnauthenticatedAgents()); !passedGate(err) {
		t.Fatalf("decider, opted in: want startup past the agent-auth check, got %v", err)
	}
	resolver := WithIssuerResolver(func(context.Context, string) (AuthConfig, bool, error) { return AuthConfig{}, false, nil })
	if err := runToGate(t, gateTOML(":8080", "", ""), decider, resolver); !passedGate(err) {
		t.Fatalf("decider with runtime issuers: want startup past the agent-auth check, got %v", err)
	}
}

func TestLoopbackOnly(t *testing.T) {
	for addr, want := range map[string]bool{
		"127.0.0.1:8080": true, "127.10.0.1:1": true, "[::1]:8080": true, "localhost:8080": true, "LOCALHOST:1": true,
		":8080": false, "0.0.0.0:8080": false, "[::]:8080": false, "10.0.0.5:8080": false, "example.com:80": false,
		"127.0.0.1.example.com:80": false, "8080": false, "": false,
	} {
		if got := loopbackOnly(addr); got != want {
			t.Errorf("loopbackOnly(%q) = %v, want %v", addr, got, want)
		}
	}
}
