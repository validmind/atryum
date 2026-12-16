package api

import (
	"strings"

	"github.com/validmind/atryum/internal/mcp"
)

// mcpMethodAction says what the MCP proxy does with a JSON-RPC message that
// atryum does not answer itself (everything but initialize,
// notifications/initialized, tools/list and tools/call).
type mcpMethodAction int

const (
	// mcpMethodRefuse answers the request with -32601 and never contacts the
	// upstream.
	mcpMethodRefuse mcpMethodAction = iota
	// mcpMethodForward sends the message to the upstream with atryum's
	// credentials for that server.
	mcpMethodForward
	// mcpMethodAccept answers 202 Accepted and never contacts the upstream:
	// notifications and responses get no JSON-RPC reply, so they can't be
	// refused with an error.
	mcpMethodAccept
)

// mcpForwardedMethods are the only methods the proxy sends to an upstream
// besides tools/call, which goes through the decision engine. Each carries no
// authority of its own: it reads nothing the agent couldn't get from
// tools/list and runs nothing a rule would want to decide.
//
//   - ping: liveness check with an empty result (MCP basic utilities).
//   - notifications/cancelled: asks the upstream to stop a request it is
//     already running; it can only stop work, never start it.
//   - notifications/progress: progress for a request the receiver sent; no
//     data or effect beyond the progress value.
//   - notifications/roots/list_changed: tells the server the client's roots
//     changed; atryum doesn't relay the server's roots/list request back, so
//     the upstream learns nothing from it.
//
// Everything else is refused or dropped without reaching the upstream:
// resources/* and prompts/* return upstream content (files, records, prompt
// text) the agent's rules never saw; completion/complete reads argument
// values; logging/setLevel changes upstream state; tasks/* returns the
// results of earlier requests. Atryum's initialize result advertises only the
// tools capability, so a client that follows the spec never sends these.
var mcpForwardedMethods = map[string]bool{
	"ping":                              true,
	"notifications/cancelled":           true,
	"notifications/progress":            true,
	"notifications/roots/list_changed": true,
}

// classifyMCPMethod decides what happens to a message the proxy doesn't
// answer itself, before any upstream or credential is resolved.
func classifyMCPMethod(envelope mcp.Envelope) mcpMethodAction {
	method := strings.TrimSpace(envelope.Method)
	if method == "" {
		// A response to a server-initiated request. Atryum never relays
		// upstream requests to the client, so there is nothing to answer.
		return mcpMethodAccept
	}
	if mcpForwardedMethods[method] {
		return mcpMethodForward
	}
	if envelope.IsNotification() {
		return mcpMethodAccept
	}
	return mcpMethodRefuse
}
