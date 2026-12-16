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
		{"judge: never by spelling", "fs", "DELETE_FILE", []ApprovalRule{judge, rest}, []string{"rest"}},
		{"server: upper case", "PROD-DB", "query", []ApprovalRule{denyServer, rest}, []string{"deny-server", "rest"}},
		{"disabled rule stays out", "fs", "DELETE_FILE", []ApprovalRule{{ID: "off", Action: RuleActionAutoDeny, ToolPatterns: []string{"delete_file"}}, rest}, []string{"rest"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ruleIDs(matchRules(tc.rules, tc.server, tc.tool, "")); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("matchRules(%q, %q) = %v, want %v", tc.server, tc.tool, got, tc.want)
			}
		})
	}
}
