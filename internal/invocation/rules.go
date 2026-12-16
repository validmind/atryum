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
// invisible characters; see policy.Name), so an auto_deny rule on
// "delete_file" holds against "DELETE_FILE". Such a spelling match never makes
// the decision looser than the exact matches alone would: it is kept only for
// an auto_deny rule, or a human_approval rule with no auto_deny or
// ai_evaluation rule matching exactly after it. An auto_approve or
// ai_evaluation rule matches only the names as sent.
func matchRules(rules []ApprovalRule, server, tool, agentCUID string) []ApprovalRule {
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
		if (r.Action == RuleActionAutoDeny || r.Action == RuleActionHumanApproval) &&
			matchNames(r.ServerPatterns, server) && matchNames(r.ToolPatterns, tool) {
			matched, exact = append(matched, r), append(exact, false)
		}
	}
	// A human_approval rule matched only by spelling stands in for whatever
	// the exact matches after it would decide, so it stays only when none of
	// them could decide never.
	out := matched[:0:0]
	for i, r := range matched {
		if !exact[i] && r.Action == RuleActionHumanApproval && laterCouldDeny(matched[i+1:], exact[i+1:]) {
			continue
		}
		out = append(out, r)
	}
	return out
}

// laterCouldDeny reports whether an exactly matching rule in rules can decide
// never: an auto_deny rule, or an ai_evaluation rule whose model can.
func laterCouldDeny(rules []ApprovalRule, exact []bool) bool {
	for i, r := range rules {
		if exact[i] && (r.Action == RuleActionAutoDeny || r.Action == RuleActionAIEvaluation) {
			return true
		}
	}
	return false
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
