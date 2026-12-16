package invocation

import (
	"reflect"
	"testing"
)

// A human_approval rule matched by spelling stays ahead of a later
// ai_evaluation rule: a person decides, not the model.
func TestMatchRulesSpellingKeepsHumanBeforeAIEvaluation(t *testing.T) {
	rules := []ApprovalRule{
		{ID: "human", Action: RuleActionHumanApproval, ServerPatterns: []string{"*"}, ToolPatterns: []string{"delete_file"}, Enabled: true},
		{ID: "ai", Action: RuleActionAIEvaluation, ServerPatterns: []string{"*"}, ToolPatterns: []string{"*"}, Enabled: true},
	}
	if got := ruleIDs(matchRules(rules, "fs", "DELETE_FILE", "")); !reflect.DeepEqual(got, []string{"human", "ai"}) {
		t.Errorf("matchRules(DELETE_FILE) = %v, want [human ai]", got)
	}
}
