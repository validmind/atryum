package atryum

import "github.com/validmind/atryum/internal/publicerr"

// PublicError returns an error whose text, msg, reaches the agent. Agents see
// an error's text only when Atryum marks it for them; anything else an
// embedder returns gets a generic message ("bad request", "internal error")
// and its text goes to Atryum's log. Return a PublicError from a
// WithEventHook function, or another callback whose error can refuse an
// agent's call, when the agent should read why, such as a reason its call
// was blocked. It is found through wraps: fmt.Errorf("lease: %w",
// PublicError("blocked")) still shows the agent only "blocked". msg reaches
// the agent exactly as given, so it must hold nothing the agent may not
// see. For the credential function, return an UpstreamUnavailable instead.
func PublicError(msg string) error { return publicerr.New(msg) }
