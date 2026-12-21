package invocation

import (
	"context"

	rulespkg "github.com/validmind/atryum/pkg/policy"
)

// Rule actions.
const (
	RuleActionAutoApprove   = "auto_approve"
	RuleActionAutoDeny      = "auto_deny"
	RuleActionHumanApproval = "human_approval"
	// RuleActionAIEvaluation routes the invocation to an LLM for automated
	// accept/reject evaluation using the referenced model configuration.
	// Until LLM wiring is implemented, matched invocations fall back to
	// human_approval so no invocation is silently dropped.
	RuleActionAIEvaluation = "ai_evaluation"
)

// ApprovalRule is the invocation-layer view of a configured rule.
// It is intentionally decoupled from the store layer to avoid import cycles.
type ApprovalRule struct {
	ID                string   // unique rule identifier
	Action            string   // one of the RuleAction* constants
	ServerPatterns    []string // empty slice = match any server
	ToolPatterns      []string // empty slice = match any tool
	ModelConfigCUID   string   // VM agent model config to use for ai_evaluation rules
	AtryumLLMConfigID string   // local LLM config ID for native ai_evaluation (alternative to ModelConfigCUID)
	AgentCUIDs        []string // Atryum agent CUIDs this rule targets; empty = all
	Enabled           bool
}

// rulesStore is the minimal interface the invocation service needs.
// store.RulesRepo satisfies this via its ListApprovalRules method.
type rulesStore interface {
	ListApprovalRules(ctx context.Context) ([]ApprovalRule, error)
}

// matchRules returns all enabled rules that match the given invocation parameters,
// preserving their stored order (priority order). Callers iterate through the slice
// and stop at the first rule that produces a final verdict; an empty slice means no
// rule matches and the caller should fall back to the global policy.
//
// The agentCUID is the Atryum-local agent record CUID used by ai_evaluation rules.
//
// Patterns are written for the names as sent, and a rule also matches a
// different spelling of its server and tool names (case, full-width forms,
// invisible characters, %XX escapes; see policy.Name), so an auto_deny rule
// on "delete_file" holds against "DELETE_FILE". Such a spelling match never
// makes the decision looser than the exact matches alone would. An auto_deny
// rule matched by spelling is kept. A human_approval rule matched by spelling
// is kept unless what would decide without it denies: the next exact match
// after it when that is an auto_deny rule, or, with no exact match after it,
// the caller's fallback when fallbackDenies (nil for a fallback that never
// denies) reports that it would deny. An ai_evaluation rule matched by
// spelling comes back as a human_approval rule, under the same condition: a
// person decides and the model isn't asked. An auto_approve rule matches only
// the names as sent.
func matchRules(rules []ApprovalRule, server, tool, agentCUID string, fallbackDenies func() bool) []ApprovalRule {
	var (
		matched []ApprovalRule
		exact   []bool
	)
	for _, r := range rules {
		if !r.Enabled {
			continue
		}
		if !matchAgentCUIDs(r.AgentCUIDs, agentCUID) {
			continue
		}
		if matchPatterns(r.ServerPatterns, server) && matchPatterns(r.ToolPatterns, tool) {
			matched, exact = append(matched, r), append(exact, true)
			continue
		}
		if !matchNames(r.ServerPatterns, server) || !matchNames(r.ToolPatterns, tool) {
			continue
		}
		switch r.Action {
		case RuleActionAutoDeny, RuleActionHumanApproval:
		case RuleActionAIEvaluation:
			// The model would judge a name the rule wasn't written for: a
			// person decides instead, as pkg/policy does for a judge rule.
			r.Action = RuleActionHumanApproval
		default:
			continue
		}
		matched, exact = append(matched, r), append(exact, false)
	}
	// A human_approval rule matched only by spelling stands in for the next
	// exact match after it (or the fallback), so it goes when that one denies.
	// An ai_evaluation rule there could deny too, but could as well approve:
	// a person deciding is the safer of the two.
	out := matched[:0:0]
	for i, r := range matched {
		if !exact[i] && r.Action == RuleActionHumanApproval && nextDenies(matched[i+1:], exact[i+1:], fallbackDenies) {
			continue
		}
		out = append(out, r)
	}
	return out
}

// nextDenies reports whether the first exactly matching rule in rules is an
// auto_deny rule or, when none matches exactly, whether the fallback denies.
func nextDenies(rules []ApprovalRule, exact []bool, fallbackDenies func() bool) bool {
	for i, r := range rules {
		if exact[i] {
			return r.Action == RuleActionAutoDeny
		}
	}
	return fallbackDenies != nil && fallbackDenies()
}

// matchAgentCUIDs returns true when cuids is empty (match all) or contains agentCUID.
func matchAgentCUIDs(cuids []string, agentCUID string) bool {
	if len(cuids) == 0 {
		return true
	}
	for _, c := range cuids {
		if c == agentCUID {
			return true
		}
	}
	return false
}

// matchPatterns returns true when value matches any entry in patterns,
// or when patterns is empty (meaning "match all").
func matchPatterns(patterns []string, value string) bool {
	if len(patterns) == 0 {
		return true
	}
	for _, p := range patterns {
		if p == "*" || p == value {
			return true
		}
	}
	return false
}

// matchNames is matchPatterns with patterns and value both put through
// policy.Name, so different spellings of one name compare equal.
func matchNames(patterns []string, value string) bool {
	if len(patterns) == 0 {
		return true
	}
	v := rulespkg.Name(value)
	for _, p := range patterns {
		if p == "*" || rulespkg.Name(p) == v {
			return true
		}
	}
	return false
}
