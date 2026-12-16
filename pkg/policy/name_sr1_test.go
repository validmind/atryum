package policy

import (
	"context"
	"testing"
)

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
