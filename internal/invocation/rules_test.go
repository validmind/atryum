package invocation

import (
	"reflect"
	"testing"
)

func ruleIDs(rs []ApprovalRule) []string {
	ids := []string{}
	for _, r := range rs {
		ids = append(ids, r.ID)
	}
	return ids
}

// A rule matches another spelling of its tool or server name only where that
// can't make the decision looser than the exact matches alone.
func TestMatchRulesToolNameSpellings(t *testing.T) {
	rule := func(id, action string, server, tool []string) ApprovalRule {
		return ApprovalRule{ID: id, Action: action, ServerPatterns: server, ToolPatterns: tool, Enabled: true}
	}
	all := []string{"*"}
	deny := rule("deny", RuleActionAutoDeny, all, []string{"delete_file"})
	human := rule("human", RuleActionHumanApproval, all, []string{"delete_file"})
	approve := rule("approve", RuleActionAutoApprove, all, []string{"read_file"})
	judge := rule("judge", RuleActionAIEvaluation, all, []string{"delete_file"})
	rest := rule("rest", RuleActionAutoApprove, all, all)
	denyUpper := rule("deny-upper", RuleActionAutoDeny, all, []string{"DELETE_FILE"})
	judgeUpper := rule("judge-upper", RuleActionAIEvaluation, all, []string{"DELETE_FILE"})
	denyServer := rule("deny-server", RuleActionAutoDeny, []string{"prod-db"}, all)

	for _, tc := range []struct {
		name, server, tool string
		rules              []ApprovalRule
		want               []string
	}{
		{"deny: exact", "fs", "delete_file", []ApprovalRule{deny, rest}, []string{"deny", "rest"}},
		{"deny: upper case", "fs", "DELETE_FILE", []ApprovalRule{deny, rest}, []string{"deny", "rest"}},
		{"deny: mixed case", "fs", "Delete_File", []ApprovalRule{deny, rest}, []string{"deny", "rest"}},
		{"deny: full-width", "fs", "ｄｅｌｅｔｅ＿ｆｉｌｅ", []ApprovalRule{deny, rest}, []string{"deny", "rest"}},
		{"deny: other tool", "fs", "read_file", []ApprovalRule{deny, rest}, []string{"rest"}},
		{"deny written upper case catches lower", "fs", "delete_file", []ApprovalRule{denyUpper, rest}, []string{"deny-upper", "rest"}},
		{"human: upper case", "fs", "DELETE_FILE", []ApprovalRule{human, rest}, []string{"human", "rest"}},
		{"human: dropped before a later exact deny", "fs", "DELETE_FILE", []ApprovalRule{human, denyUpper, rest}, []string{"deny-upper", "rest"}},
		{"human: kept before a later exact judge", "fs", "DELETE_FILE", []ApprovalRule{human, judgeUpper, rest}, []string{"human", "judge-upper", "rest"}},
		{"approve: exact", "fs", "read_file", []ApprovalRule{approve}, []string{"approve"}},
		{"approve: never by spelling", "fs", "READ_FILE", []ApprovalRule{approve}, []string{}},
		{"judge: by spelling goes to a person", "fs", "DELETE_FILE", []ApprovalRule{judge, rest}, []string{"judge", "rest"}},
		{"server: upper case", "PROD-DB", "query", []ApprovalRule{denyServer, rest}, []string{"deny-server", "rest"}},
		{"disabled rule stays out", "fs", "DELETE_FILE", []ApprovalRule{{ID: "off", Action: RuleActionAutoDeny, ToolPatterns: []string{"delete_file"}}, rest}, []string{"rest"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ruleIDs(matchRules(tc.rules, tc.server, tc.tool, "", nil)); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("matchRules(%q, %q) = %v, want %v", tc.server, tc.tool, got, tc.want)
			}
		})
	}
}

// A human_approval rule matched by spelling stays ahead of a later
// ai_evaluation rule: a person decides, not the model.
func TestMatchRulesSpellingKeepsHumanBeforeAIEvaluation(t *testing.T) {
	rules := []ApprovalRule{
		{ID: "human", Action: RuleActionHumanApproval, ServerPatterns: []string{"*"}, ToolPatterns: []string{"delete_file"}, Enabled: true},
		{ID: "ai", Action: RuleActionAIEvaluation, ServerPatterns: []string{"*"}, ToolPatterns: []string{"*"}, Enabled: true},
	}
	if got := ruleIDs(matchRules(rules, "fs", "DELETE_FILE", "", nil)); !reflect.DeepEqual(got, []string{"human", "ai"}) {
		t.Errorf("matchRules(DELETE_FILE) = %v, want [human ai]", got)
	}
}

// A human_approval rule matched by spelling goes only when the next exact
// match after it denies: in the recommended layout (hold, then approve by
// server, then a blanket deny) a respelled name still reaches a person.
func TestMatchRulesSpellingHumanStandsInForTheNextExactMatch(t *testing.T) {
	human := ApprovalRule{ID: "human", Action: RuleActionHumanApproval, ToolPatterns: []string{"delete_file"}, Enabled: true}
	approveGitHub := ApprovalRule{ID: "approve-github", Action: RuleActionAutoApprove, ServerPatterns: []string{"github"}, Enabled: true}
	judge := ApprovalRule{ID: "judge", Action: RuleActionAIEvaluation, ServerPatterns: []string{"github"}, Enabled: true}
	denyGitHub := ApprovalRule{ID: "deny-github", Action: RuleActionAutoDeny, ServerPatterns: []string{"github"}, Enabled: true}
	denyAll := ApprovalRule{ID: "deny-all", Action: RuleActionAutoDeny, Enabled: true}
	for _, tc := range []struct {
		name, tool string
		rules      []ApprovalRule
		want       []string
	}{
		{"recommended layout, exact", "delete_file", []ApprovalRule{human, approveGitHub, denyAll}, []string{"human", "approve-github", "deny-all"}},
		{"recommended layout, respelled", "DELETE_FILE", []ApprovalRule{human, approveGitHub, denyAll}, []string{"human", "approve-github", "deny-all"}},
		{"next exact is ai_evaluation", "DELETE_FILE", []ApprovalRule{human, judge, denyAll}, []string{"human", "judge", "deny-all"}},
		{"next exact is auto_approve", "DELETE_FILE", []ApprovalRule{human, approveGitHub}, []string{"human", "approve-github"}},
		{"next exact is auto_deny", "DELETE_FILE", []ApprovalRule{human, denyGitHub, approveGitHub}, []string{"deny-github", "approve-github"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ruleIDs(matchRules(tc.rules, "github", tc.tool, "", nil)); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("matchRules(github, %q) = %v, want %v", tc.tool, got, tc.want)
			}
		})
	}
}

// With no exact match after it, a human_approval rule matched by spelling
// stands in for the caller's fallback: it goes when the fallback denies, so
// a call the default policy denied is not sent to a person instead.
func TestMatchRulesSpellingHumanDoesNotReplaceADenyingFallback(t *testing.T) {
	rules := []ApprovalRule{{ID: "human", Action: RuleActionHumanApproval, ToolPatterns: []string{"delete_file"}, Enabled: true}}
	denies := func() bool { return true }
	allows := func() bool { return false }
	for _, tc := range []struct {
		name, tool string
		fallback   func() bool
		want       []string
	}{
		{"exact name, denying fallback", "delete_file", denies, []string{"human"}},
		{"respelled, denying fallback", "DELETE_FILE", denies, []string{}},
		{"respelled, fallback that doesn't deny", "DELETE_FILE", allows, []string{"human"}},
		{"respelled, no fallback", "DELETE_FILE", nil, []string{"human"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ruleIDs(matchRules(rules, "fs", tc.tool, "", tc.fallback)); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("matchRules(%q) = %v, want %v", tc.tool, got, tc.want)
			}
		})
	}
}

// An ai_evaluation rule matched only by spelling comes back as a
// human_approval match: a person decides and the model isn't asked. Like a
// human_approval rule matched by spelling, it goes when what would decide
// without it (the next exact match, or the fallback) denies.
func TestMatchRulesSpellingAIEvaluationGoesToAPerson(t *testing.T) {
	judge := ApprovalRule{ID: "judge", Action: RuleActionAIEvaluation, ToolPatterns: []string{"delete_file"}, ModelConfigCUID: "m1", Enabled: true}
	approveGitHub := ApprovalRule{ID: "approve-github", Action: RuleActionAutoApprove, ServerPatterns: []string{"github"}, Enabled: true}
	denyGitHub := ApprovalRule{ID: "deny-github", Action: RuleActionAutoDeny, ServerPatterns: []string{"github"}, Enabled: true}
	denies := func() bool { return true }
	allows := func() bool { return false }
	for _, tc := range []struct {
		name, tool string
		rules      []ApprovalRule
		fallback   func() bool
		want       []string
	}{
		{"exact name asks the model", "delete_file", []ApprovalRule{judge, approveGitHub}, nil, []string{"judge:ai_evaluation", "approve-github:auto_approve"}},
		{"upper case goes to a person", "DELETE_FILE", []ApprovalRule{judge, approveGitHub}, nil, []string{"judge:human_approval", "approve-github:auto_approve"}},
		{"escaped goes to a person", "delete%5Ffile", []ApprovalRule{judge, approveGitHub}, nil, []string{"judge:human_approval", "approve-github:auto_approve"}},
		{"full-width goes to a person", "ｄｅｌｅｔｅ＿ｆｉｌｅ", []ApprovalRule{judge, approveGitHub}, nil, []string{"judge:human_approval", "approve-github:auto_approve"}},
		{"dropped before a later exact deny", "DELETE_FILE", []ApprovalRule{judge, denyGitHub, approveGitHub}, nil, []string{"deny-github:auto_deny", "approve-github:auto_approve"}},
		{"alone, no fallback", "DELETE_FILE", []ApprovalRule{judge}, nil, []string{"judge:human_approval"}},
		{"alone, fallback that doesn't deny", "DELETE_FILE", []ApprovalRule{judge}, allows, []string{"judge:human_approval"}},
		{"alone, denying fallback", "DELETE_FILE", []ApprovalRule{judge}, denies, []string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := []string{}
			for _, r := range matchRules(tc.rules, "github", tc.tool, "", tc.fallback) {
				got = append(got, r.ID+":"+r.Action)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("matchRules(github, %q) = %v, want %v", tc.tool, got, tc.want)
			}
		})
	}
}
