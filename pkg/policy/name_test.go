package policy

import (
	"context"
	"testing"
)

// A rule on a tool or server name holds against every spelling of that name
// (case, full-width forms, invisible characters), and a spelling that differs
// never makes a decision looser than the name as sent would get.
func TestToolNameSpellings(t *testing.T) {
	denyDelete := []Rule{
		{ID: "no-delete", Tool: "delete_file", Action: ActionDeny},
		{ID: "rest", Tool: "*", Action: ActionAllow},
	}
	globDeny := []Rule{
		{ID: "no-delete", Tool: "delete_*|rm", Action: ActionDeny},
		{ID: "rest", Tool: "*", Action: ActionAllow},
	}
	allowRead := []Rule{{ID: "read", Tool: "read_file", Action: ActionAllow}}
	humanDelete := []Rule{
		{ID: "ask", Tool: "delete_file", Action: ActionHuman},
		{ID: "rest", Tool: "*", Action: ActionAllow},
	}
	serverDeny := []Rule{
		{ID: "no-prod", Tool: "*", Server: "prod-db", Action: ActionDeny},
		{ID: "rest", Tool: "*", Action: ActionAllow},
	}
	for _, tc := range []struct {
		name, tool, server string
		firm, agent        []Rule
		want               Action
		rule               string
	}{
		{"deny: exact name", "delete_file", "fs", denyDelete, nil, ActionDeny, "no-delete"},
		{"deny: upper case", "DELETE_FILE", "fs", denyDelete, nil, ActionDeny, "no-delete"},
		{"deny: mixed case", "Delete_File", "fs", denyDelete, nil, ActionDeny, "no-delete"},
		{"deny: full-width", "ｄｅｌｅｔｅ＿ｆｉｌｅ", "fs", denyDelete, nil, ActionDeny, "no-delete"},
		{"deny: full-width and upper case", "ＤＥＬＥＴＥ＿ＦＩＬＥ", "fs", denyDelete, nil, ActionDeny, "no-delete"},
		{"deny: zero-width space", "delete​_file", "fs", denyDelete, nil, ActionDeny, "no-delete"},
		{"deny: another tool still allowed", "read_file", "fs", denyDelete, nil, ActionAllow, "rest"},
		{"deny: a longer name is another tool", "delete_files", "fs", denyDelete, nil, ActionAllow, "rest"},
		{"deny in the agent level: upper case", "DELETE_FILE", "fs", nil, denyDelete, ActionDeny, "no-delete"},
		{"deny in the firm level beats an agent allow", "DELETE_FILE", "fs", denyDelete[:1], []Rule{{ID: "mine", Tool: "*", Action: ActionAllow}}, ActionDeny, "no-delete"},
		{"rule written in upper case catches lower case", "delete_file", "fs", []Rule{{ID: "no-delete", Tool: "DELETE_FILE", Action: ActionDeny}, denyDelete[1]}, nil, ActionDeny, "no-delete"},
		{"glob: exact", "delete_dir", "fs", globDeny, nil, ActionDeny, "no-delete"},
		{"glob: upper case", "DELETE_DIR", "fs", globDeny, nil, ActionDeny, "no-delete"},
		{"glob: full-width alternative", "ｒｍ", "fs", globDeny, nil, ActionDeny, "no-delete"},
		{"glob: no match", "list_dir", "fs", globDeny, nil, ActionAllow, "rest"},
		{"human: upper case still asks", "DELETE_FILE", "fs", humanDelete, nil, ActionHuman, "ask"},
		{"allow: exact name", "read_file", "fs", allowRead, nil, ActionAllow, "read"},
		// An allow rule never reaches further than the name as sent: a
		// variant spelling no rule names goes to a person.
		{"allow: upper case is not allowed", "READ_FILE", "fs", allowRead, nil, ActionHuman, ""},
		{"allow: full-width is not allowed", "ｒｅａｄ＿ｆｉｌｅ", "fs", allowRead, nil, ActionHuman, ""},
		{"server: exact", "query", "prod-db", serverDeny, nil, ActionDeny, "no-prod"},
		{"server: upper case", "query", "PROD-DB", serverDeny, nil, ActionDeny, "no-prod"},
		{"server: another server", "query", "staging-db", serverDeny, nil, ActionAllow, "rest"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := Evaluate(context.Background(), tc.firm, tc.agent, Call{Tool: tc.tool, Server: tc.server}, nil)
			if got.Action != tc.want {
				t.Fatalf("Evaluate(%q) = %s (%s), want %s", tc.tool, got.Action, got.Basis, tc.want)
			}
			id := ""
			if got.Rule != nil {
				id = got.Rule.ID
			}
			if id != tc.rule {
				t.Errorf("Evaluate(%q) decided by rule %q, want %q", tc.tool, id, tc.rule)
			}
		})
	}
}

// A judge rule that only a variant spelling reaches is never asked: the call
// goes to a person, as for a judge rule only cleaned arguments reach.
func TestToolNameSpellingReachesJudgeRule(t *testing.T) {
	asked := 0
	judge := func(context.Context, Rule) (Verdict, error) { asked++; return Verdict{Action: ActionAllow}, nil }
	rules := []Rule{
		{ID: "judge-delete", Tool: "delete_file", Action: ActionJudge},
		{ID: "rest", Tool: "*", Action: ActionAllow},
	}
	got := Evaluate(context.Background(), rules, nil, Call{Tool: "DELETE_FILE"}, judge)
	if got.Action != ActionHuman || got.Rule == nil || got.Rule.ID != "judge-delete" {
		t.Fatalf("got %s by %v (%s), want human by judge-delete", got.Action, got.Rule, got.Basis)
	}
	if asked != 0 {
		t.Errorf("judge asked %d times, want 0", asked)
	}
}

// Full case folding and Unicode's default-ignorable characters: a deny rule
// on a name holds against spellings that only differ by them, in tool names
// and in args alike.
func TestNameFoldsCaseAndDropsIgnorables(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"STRASSE", "strasse"},
		{"straße", "strasse"},
		{"STRAẞE", "strasse"},
		{"ΟΔΟΣ", "οδοσ"},
		{"οδος", "οδοσ"},
		{"DELETE_FİLE", "delete_file"},  // capital dotted İ: lower case first, no combining dot
		{"delete͏_file", "delete_file"}, // combining grapheme joiner
		{"delete_file️", "delete_file"}, // variation selector 16
		{"deleteㅤ_file", "delete_file"}, // Hangul filler
	} {
		if got := Name(tc.in); got != tc.want {
			t.Errorf("Name(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
	deny := []Rule{
		{ID: "no", Tool: "straße", Action: ActionDeny},
		{ID: "no-delete", Tool: "delete_file", Action: ActionDeny},
		{ID: "no-path", Tool: "read", When: []Cond{{Field: "args.path", Op: "prefix", Value: "/straße/"}}, Action: ActionDeny},
		{ID: "rest", Tool: "*", Action: ActionAllow},
	}
	for _, c := range []Call{
		{Tool: "STRASSE"},
		{Tool: "strasse"},
		{Tool: "STRAẞE"},
		{Tool: "delete͏_file"},
		{Tool: "delete_file️"},
		{Tool: "deleteㅤ_file"},
		{Tool: "read", Args: map[string]any{"path": "/STRASSE/x"}},
	} {
		if got := Evaluate(context.Background(), deny, nil, c, nil); got.Action != ActionDeny {
			t.Errorf("Evaluate(%q, %v) = %s (%s), want deny", c.Tool, c.Args, got.Action, got.Basis)
		}
	}
}

// An allow rule written for one spelling never shadows a deny rule for
// another: allows match only the name as sent.
func TestAllowRuleOnAnotherSpellingDoesNotShadowDeny(t *testing.T) {
	rules := []Rule{
		{ID: "allow-upper", Tool: "DELETE_FILE", Action: ActionAllow},
		{ID: "no-delete", Tool: "delete_file", Action: ActionDeny},
		{ID: "rest", Tool: "*", Action: ActionAllow},
	}
	for _, tc := range []struct {
		tool string
		want Action
		rule string
	}{
		{"Delete_File", ActionDeny, "no-delete"},
		{"ｄｅｌｅｔｅ＿ｆｉｌｅ", ActionDeny, "no-delete"},
		{"delete_file", ActionDeny, "no-delete"},
		{"DELETE_FILE", ActionAllow, "allow-upper"}, // the exact name its allow rule names
	} {
		got := Evaluate(context.Background(), rules, nil, Call{Tool: tc.tool}, nil)
		if got.Action != tc.want || got.Rule == nil || got.Rule.ID != tc.rule {
			t.Errorf("Evaluate(%q) = %s by %v (%s), want %s by %s", tc.tool, got.Action, got.Rule, got.Basis, tc.want, tc.rule)
		}
	}
}

// A notify rule reached only by a respelled name still notifies, unless what
// the rest of the level decides is stricter: it never shadows a later deny,
// human or judge rule, and never replaces "no rule matched".
func TestNotifyRuleOnRespelledName(t *testing.T) {
	notify := Rule{ID: "notify", Tool: "delete_file", Action: ActionNotify}
	notifyUpper := Rule{ID: "notify-upper", Tool: "DELETE_FILE", Action: ActionNotify}
	rest := Rule{ID: "rest", Tool: "*", Action: ActionAllow}
	judgeAll := Rule{ID: "judge-all", Tool: "*", Action: ActionJudge}
	allows := func(context.Context, Rule) (Verdict, error) { return Verdict{Action: ActionAllow}, nil }
	for _, tc := range []struct {
		name  string
		rules []Rule
		tool  string
		judge Judge
		want  Action
		rule  string
	}{
		{"exact name", []Rule{notify, rest}, "delete_file", nil, ActionNotify, "notify"},
		{"upper case", []Rule{notify, rest}, "DELETE_FILE", nil, ActionNotify, "notify"},
		{"full-width", []Rule{notify, rest}, "ｄｅｌｅｔｅ＿ｆｉｌｅ", nil, ActionNotify, "notify"},
		{"escaped", []Rule{notify, rest}, "delete%5Ffile", nil, ActionNotify, "notify"},
		{"does not shadow a later deny", []Rule{notifyUpper, {ID: "no-delete", Tool: "delete_file", Action: ActionDeny}, rest}, "Delete_File", nil, ActionDeny, "no-delete"},
		{"does not shadow a later human", []Rule{notify, {ID: "ask", Tool: "*", Action: ActionHuman}}, "DELETE_FILE", nil, ActionHuman, "ask"},
		{"a later judge that allows", []Rule{notify, judgeAll}, "DELETE_FILE", allows, ActionNotify, "notify"},
		{"alone: no rule matched, a person decides", []Rule{notify}, "DELETE_FILE", nil, ActionHuman, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := Evaluate(context.Background(), tc.rules, nil, Call{Tool: tc.tool}, tc.judge)
			id := ""
			if got.Rule != nil {
				id = got.Rule.ID
			}
			if got.Action != tc.want || id != tc.rule {
				t.Errorf("Evaluate(%q) = %s by %q (%s), want %s by %q", tc.tool, got.Action, id, got.Basis, tc.want, tc.rule)
			}
		})
	}
}
