// Package policy is the rule engine an embedding program uses to decide a
// tool call from two levels of rules: firm-wide rules and the agent's own.
//
// Within a level the first matching rule decides; across levels the stricter
// result wins (deny, then human, then notify, then allow); a call no rule
// matches goes to a person. A judge rule whose judge gives no verdict (an
// answer it can't read) sends the call to a person; only a judge that says
// ActionNext defers to the level's next matching rule. A level whose matching
// rules are all judge rules that deferred also goes to a person: it matched,
// so it never defers to the other level.
//
// Conditions and tool and server names compare text literally, so Evaluate
// also decides two cleaned-up copies of every call and keeps the strictest
// answer: a deny rule on "/etc/" then also holds against "//etc/passwd" and
// "/ETC/passwd", and one on the tool "delete_file" against "DELETE_FILE". See
// normalize.go and Evaluate.
//
// # Rules on paths
//
// Cleaning settles how a path is spelled, not where it leads: a short name
// (PROGRA~1), a share, a variable or a link is resolved only by the machine
// that opens the file. So write path rules as allow rules for the folders a
// tool may use, with a later rule sending the tool's other calls to a person:
//
//	read_file when args.path prefix "/workspace/"  ->  allow
//	read_file                                      ->  human
//
// A spelling the allow rule doesn't name reaches a person instead of slipping
// past a deny rule; cleaning never loosens, so even "/WORKSPACE/x" does. Add a
// firm rule on facts.ambiguous_path (see AmbiguousPath) so that a short name
// or variable inside an allowed folder reaches a person too. Links remain:
// the server that opens the file must check the real path against its roots
// (see "Path arguments" in docs/architecture.md).
package policy

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
)

// Action is what a rule does with a matching call: "allow", "notify" (allow,
// then tell someone), "deny", "human" (hold for a person) or "judge" (ask the
// Judge, which answers allow, deny, human or next).
type Action string

const (
	ActionAllow  Action = "allow"
	ActionNotify Action = "notify"
	ActionDeny   Action = "deny"
	ActionHuman  Action = "human"
	ActionJudge  Action = "judge"
	// ActionNext is a Judge's answer, never a rule's action: the charter
	// doesn't cover the call, so the level's next matching rule decides.
	ActionNext Action = "next"
)

// Cond is one condition on a call. Field is "args.<dotted.path>" into the
// call's arguments or "facts.<name>" for a fact the embedder computed (see
// ContainsSecret). Op is one of:
//   - eq: the field's text equals Value's text
//   - prefix, contains: the field's text starts with or contains Value's text
//   - gt, lt: the field and Value compared as numbers
//   - in: Value is a list (any slice or array) and the field's text equals one
//     item's text
//
// Text is a string as is, a number in plain decimal without exponent or
// trailing zeros (1000000, 2.5, 0.00001), a boolean as "true" or "false", and
// anything else as fmt prints it. As numbers, Go integer and float types count,
// and so do strings (and json.Number) holding a decimal number such as
// "18500" or "1e6"; booleans and other strings never compare. A missing or
// null field satisfies no condition.
//
// Text conditions (eq, prefix, contains, in) are written for the text as the
// agent sent it. Evaluate also tries those on args against cleaned-up text:
// lower case, single spaces, decoded %XX escapes, no invisible characters,
// file URLs as paths; and then once more with paths tidied (Windows ones
// too). A rule's values and field names are cleaned the same way. Facts are
// the embedder's own and are never cleaned.
type Cond struct {
	Field string `json:"field"`
	Op    string `json:"op"`
	Value any    `json:"value"`
}

// Rule matches calls by tool and server, then conditions. Tool and Server are
// "|"-separated globs in which "*" matches anything; an empty Server matches
// every server. Like conditions on args, they are written for the name as the
// agent sent it, and Evaluate also tries them with both sides put through
// Name (case, Unicode compatibility forms, invisible characters), so a deny
// rule on "delete_file" also holds against "DELETE_FILE". Allow rules match
// only the name as sent; deny, human and judge rules (a judge rule only a
// cleaned name reaches sends the call to a person) also match other
// spellings. A notify rule also matches another spelling unless a stricter
// rule after it would decide the call: "DELETE_FILE" still notifies under a
// notify rule on "delete_file" followed by an allow, and is still denied by a
// deny rule after it. Never marks a rule written from a charter's "never"
// clause; the engine treats it like any other rule.
type Rule struct {
	ID     string `json:"id"`
	Tool   string `json:"tool"`
	Server string `json:"server,omitempty"`
	When   []Cond `json:"when,omitempty"`
	Action Action `json:"action"`
	Never  bool   `json:"never,omitempty"`
	Note   string `json:"note,omitempty"`
}

// Call is the tool call being decided.
type Call struct {
	Tool, Server string
	Args         map[string]any
	Facts        map[string]any
}

// Verdict is a judge's answer to a judge rule: the action it decided, and
// the account it gives of deciding that way. Action is allow, deny or
// human, or next to defer to the level's next matching rule (if no later
// rule in that level matches, the level's result is human). Any other
// answer — "" among them, for a reply that didn't parse — sends the call to
// a person: a later rule, often a broad allow, never decides a call the
// judge couldn't.
//
// The embedded Explanation is the account the judge gives of its decision,
// which a caller renders for the agent whose call was judged. Every field in
// it is optional, and a judge that fills none of them behaves exactly as one
// that answered with the action alone. See Explanation.
type Verdict struct {
	Action Action `json:"action"`
	Explanation
}

// Judge is called for a matching "judge" rule. An error sends the call to a
// person.
type Judge func(ctx context.Context, r Rule) (Verdict, error)

// Result is the decision. Rule and Level ("firm" or "agent") name the rule
// that decided, and are empty when no rule matched; Rule points into the
// slice passed to Evaluate. Basis is a short reason naming that rule.
//
// When a judge rule decided the result, Judge is the judge's answer, whose
// account callers render for the agent; JudgeErr is set instead when the
// judge was asked and could not answer. Both are nil for a result no judge
// rule decided.
type Result struct {
	Action   Action
	Rule     *Rule
	Level    string
	Basis    string
	Judge    *Verdict
	JudgeErr error
}

var strictness = map[Action]int{ActionAllow: 1, ActionNotify: 2, ActionHuman: 3, ActionDeny: 4}

// Evaluate decides c against the firm and agent rules. A nil judge behaves as
// one that always errors.
//
// It decides the call three times (see normalize.go): as sent, with the
// arguments, tool and server names and the rules' values and globs cleaned up
// (case, spaces, %XX escapes, invisible characters), and with argument paths
// cleaned too (detours, Windows spellings). A later answer replaces the one so far only when it is
// stricter and comes from a different rule.
//
// The judge is asked at most once per rule. The cleaned passes reuse the real
// verdict for every judge rule the first pass asked, and send a judge rule
// that only a cleaned call reaches to a person.
func Evaluate(ctx context.Context, firm, agent []Rule, c Call, judge Judge) Result {
	type asked struct {
		rule    Rule
		verdict Verdict
		err     error
	}
	var verdicts []asked
	recording := judge
	if judge != nil {
		recording = func(ctx context.Context, r Rule) (Verdict, error) {
			v, err := judge(ctx, r)
			verdicts = append(verdicts, asked{r, v, err})
			return v, err
		}
	}
	best := evaluate(ctx, firm, agent, c, recording, nil)

	replay := func(_ context.Context, r Rule) (Verdict, error) {
		for _, v := range verdicts {
			if reflect.DeepEqual(v.rule, r) {
				return v.verdict, v.err
			}
		}
		// Reached only after cleaning: a person decides, with no account
		// to give because no judge was asked about this rule.
		return Verdict{Action: ActionHuman}, nil
	}
	wasAsked := func(r *Rule) bool {
		for _, v := range verdicts {
			if r != nil && reflect.DeepEqual(v.rule, *r) {
				return true
			}
		}
		return false
	}
	for _, paths := range []bool{false, true} {
		res := evaluate(ctx, firm, agent, c, replay, newCleaner(paths))
		if res.Rule != nil && res.Rule != best.Rule && strictness[res.Action] > strictness[best.Action] {
			res.Basis += " (matched after cleaning up the tool name's or arguments' case, spaces, escapes and path detours)"
			if !wasAsked(res.Rule) {
				// The judge never saw this rule: replay stood in for it, so
				// there is no account to pass off as the judge's.
				res.Judge = nil
			}
			best = res
		}
	}
	return best
}

// evaluate is one pass over both levels. With a cleaner, conditions on args
// compare cleaned text; without one, the text as sent.
func evaluate(ctx context.Context, firm, agent []Rule, c Call, judge Judge, clean *cleaner) Result {
	var best Result
	for _, lv := range []struct {
		name  string
		rules []Rule
	}{{"firm", firm}, {"agent", agent}} {
		r, ok := firstMatch(ctx, lv.rules, c, judge, clean)
		// On a tie the firm result stands.
		if ok && strictness[r.Action] > strictness[best.Action] {
			r.Level = lv.name
			best = r
		}
	}
	if best.Rule == nil {
		return Result{Action: ActionHuman, Basis: "No rule matched: a person decides"}
	}
	return best
}

// firstMatch returns the first rule in rules that matches c and decides it,
// or human on the last judge rule that matched if every one deferred.
func firstMatch(ctx context.Context, rules []Rule, c Call, judge Judge, clean *cleaner) (Result, bool) {
	var deferred *Rule
	allDeferred := func() (Result, bool) {
		if deferred == nil {
			return Result{}, false
		}
		return Result{Action: ActionHuman, Rule: deferred, Basis: strings.TrimSpace(deferred.ID+" "+deferred.Note) + " → judge gave no verdict and no later rule matched, a person decides"}, true
	}
	for i := range rules {
		r := &rules[i]
		if !matches(r, c, clean) {
			if r.Action == ActionNotify && clean != nil && matchesNames(r, c, clean, clean) {
				// A notify rule only a cleaned name reaches: the stricter of
				// it and what the rest of the level decides, so it notifies
				// without shadowing a later deny, human or judge rule. In a
				// cleaned pass the judge only replays, so this asks no one.
				if rest, ok := firstMatch(ctx, rules[i+1:], c, judge, clean); ok && strictness[rest.Action] > strictness[ActionNotify] {
					return rest, true
				} else if !ok {
					if res, ok := allDeferred(); ok {
						return res, true
					}
				}
				return Result{Action: ActionNotify, Rule: r, Basis: strings.TrimSpace(r.ID + " " + r.Note)}, true
			}
			continue
		}
		basis := strings.TrimSpace(r.ID + " " + r.Note)
		if r.Action != ActionJudge {
			if _, known := strictness[r.Action]; !known {
				// A malformed rule fails safe rather than being skipped.
				return Result{Action: ActionHuman, Rule: r, Basis: fmt.Sprintf("%s → unknown action %q, a person decides", basis, r.Action)}, true
			}
			return Result{Action: r.Action, Rule: r, Basis: basis}, true
		}
		var (
			v   Verdict
			err error
		)
		if judge == nil {
			err = fmt.Errorf("no judge configured")
		} else {
			v, err = judge(ctx, *r)
		}
		if err != nil {
			return Result{Action: ActionHuman, Rule: r, JudgeErr: err,
				Basis: fmt.Sprintf("%s → judge failed (%v), a person decides", basis, err)}, true
		}
		switch v.Action {
		case ActionAllow, ActionDeny, ActionHuman:
			decided := v
			return Result{Action: v.Action, Rule: r, Judge: &decided,
				Basis: fmt.Sprintf("%s → judge said %s", basis, v.Action)}, true
		case ActionNext:
			deferred = r // the charter doesn't cover it: keep scanning this level
			continue
		}
		return Result{Action: ActionHuman, Rule: r, Basis: basis + " → judge gave no verdict, a person decides"}, true
	}
	return allDeferred()
}

func matches(r *Rule, c Call, clean *cleaner) bool {
	// In a cleaned pass an allow or notify rule matches only the names as
	// sent: one written for "DELETE_FILE" must not shadow a deny rule on
	// "delete_file" for the call "Delete_File". (firstMatch lets a notify
	// rule reach a cleaned name where nothing stricter follows it.)
	byName := clean
	if r.Action == ActionAllow || r.Action == ActionNotify {
		byName = nil
	}
	return matchesNames(r, c, clean, byName)
}

// matchesNames is matches with the cleaner for tool and server names given
// apart from the one for conditions (nil: the names as sent).
func matchesNames(r *Rule, c Call, clean, byName *cleaner) bool {
	if !nameMatches(r.Tool, c.Tool, byName) || (r.Server != "" && !nameMatches(r.Server, c.Server, byName)) {
		return false
	}
	for _, cond := range r.When {
		if !condMatches(cond, c, clean) {
			return false
		}
	}
	return true
}

// nameMatches reports whether a call's tool or server name matches a rule's
// "|"-separated globs. With a cleaner, it also matches when both the globs and
// the name put through Name do, so a rule on "delete_file" also matches
// "DELETE_FILE" and the full-width "ｄｅｌｅｔｅ＿ｆｉｌｅ" in Evaluate's cleaned
// passes. The first pass compares them as written, so, as for arguments,
// cleaning can only make a decision stricter.
func nameMatches(pattern, name string, clean *cleaner) bool {
	if glob(pattern, name) {
		return true
	}
	return clean != nil && glob(clean.name(pattern), clean.name(name))
}

// globs caches compiled patterns by their text, up to maxGlobs of them.
// Published rule sets hold a few hundred patterns; the bound only guards
// against patterns from unbounded input (drafts, replays of edited rules), by
// starting over when it is reached.
var (
	globs     sync.Map
	globCount atomic.Int64
)

const maxGlobs = 4096

// glob reports whether s matches one of the "|"-separated patterns in g.
func glob(g, s string) bool {
	re, ok := globs.Load(g)
	if !ok {
		alts := strings.Split(g, "|")
		for i, p := range alts {
			alts[i] = strings.ReplaceAll(regexp.QuoteMeta(p), `\*`, `.*`)
		}
		re = regexp.MustCompile(`^(?s:` + strings.Join(alts, "|") + `)$`)
		if globCount.Add(1) > maxGlobs {
			globs.Clear()
			globCount.Store(1)
		}
		globs.Store(g, re)
	}
	return re.(*regexp.Regexp).MatchString(s)
}

func condOK(c Cond, call Call) bool { return condMatches(c, call, nil) }

// condMatches reports whether one condition holds. With a cleaner, a
// condition on args is tried against every argument its field names once
// keys are cleaned, with the argument and the rule's values cleaned the same
// way, so "args.Path prefix /ETC/" lines up with "path": "//etc/passwd".
// Facts are compared as they are in every pass.
func condMatches(c Cond, call Call, clean *cleaner) bool {
	if clean == nil || !strings.HasPrefix(c.Field, "args.") {
		v, ok := lookup(c.Field, call)
		return ok && compare(c, v, text)
	}
	cleaned := func(v any) string { return clean.text(text(v)) }
	for _, v := range clean.args(c.Field, call.Args) {
		if compare(c, v, cleaned) {
			return true
		}
	}
	return false
}

// compare applies c's operator to a field's value v, taking the text of v
// and of c's values with spell.
func compare(c Cond, v any, spell func(any) string) bool {
	switch c.Op {
	case "eq":
		return spell(v) == spell(c.Value)
	case "prefix":
		return strings.HasPrefix(spell(v), spell(c.Value))
	case "contains":
		return strings.Contains(spell(v), spell(c.Value))
	case "gt", "lt":
		a, okA := number(v)
		b, okB := number(c.Value)
		if !okA || !okB {
			return false
		}
		if c.Op == "gt" {
			return a > b
		}
		return a < b
	case "in":
		list := reflect.ValueOf(c.Value)
		if list.Kind() != reflect.Slice && list.Kind() != reflect.Array {
			return false
		}
		for i := 0; i < list.Len(); i++ {
			if spell(v) == spell(list.Index(i).Interface()) {
				return true
			}
		}
	}
	return false
}

// lookup resolves "args.a.b" or "facts.name" against the call.
func lookup(field string, c Call) (any, bool) {
	root, path, _ := strings.Cut(field, ".")
	var cur any
	switch root {
	case "args":
		cur = c.Args
	case "facts":
		cur = c.Facts
	default:
		return nil, false
	}
	if path == "" {
		return nil, false
	}
	for _, k := range strings.Split(path, ".") {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		if cur, ok = m[k]; !ok {
			return nil, false
		}
	}
	return cur, cur != nil
}

func text(v any) string {
	if n, ok := v.(json.Number); ok {
		if f, exact := ExactNumber(n); exact {
			return strconv.FormatFloat(f, 'f', -1, 64)
		}
		return string(n)
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.String:
		return rv.String()
	case reflect.Float32:
		return strconv.FormatFloat(rv.Float(), 'f', -1, 32)
	case reflect.Float64:
		return strconv.FormatFloat(rv.Float(), 'f', -1, 64)
	}
	return fmt.Sprint(v)
}

// ExactNumber returns the float64 nearest n, and whether it is n exactly:
// whether that float64's shortest decimal form has n's value. 2.50, 1e2 and
// 0.1 are exact. 9007199254740993 is not (float64 holds integers exactly
// only up to 2^53, and it becomes 9007199254740992), nor is
// 100.000000000000001, nor a number outside float64's range. n is a JSON
// number as a decoder produced it; NaN and the infinities, which JSON has no
// spelling for, are never exact.
//
// Arguments decoded with json.Decoder.UseNumber keep such numbers as
// written. Text conditions compare an exact number as they compare a
// float64, and any other as written; an embedder that hashes or compares
// arguments uses ExactNumber the same way, so two calls that differ only in
// a digit float64 can't hold never count as the same.
func ExactNumber(n json.Number) (float64, bool) {
	f, err := strconv.ParseFloat(string(n), 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return f, false
	}
	return f, sameDecimal(string(n), strconv.FormatFloat(f, 'e', -1, 64))
}

// sameDecimal reports whether decimal numbers a and b have the same value,
// comparing digits and exponents as text: no arbitrary-precision arithmetic,
// which an exponent like 1e-999999999 would make huge.
func sameDecimal(a, b string) bool {
	an, ad, ae, aok := decimal(a)
	bn, bd, be, bok := decimal(b)
	return aok && bok && ad == bd && (ad == "" || an == bn && ae == be)
}

// decimal splits a decimal number into its sign, its significant digits
// without leading or trailing zeros ("" for zero), and the power of ten of
// the last of them. ok is false for an exponent too large for an int.
func decimal(s string) (neg bool, digits string, exp int, ok bool) {
	neg = strings.HasPrefix(s, "-")
	mant, e, hasExp := strings.Cut(strings.ToLower(strings.TrimPrefix(s, "-")), "e")
	if hasExp {
		var err error
		if exp, err = strconv.Atoi(e); err != nil {
			return false, "", 0, false
		}
	}
	whole, frac, _ := strings.Cut(mant, ".")
	digits = strings.TrimRight(whole+frac, "0")
	exp += len(whole+frac) - len(digits) - len(frac)
	return neg, strings.TrimLeft(digits, "0"), exp, true
}

func number(v any) (float64, bool) {
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return float64(rv.Int()), true
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return float64(rv.Uint()), true
	case reflect.Float32, reflect.Float64:
		return rv.Float(), true
	case reflect.String: // includes json.Number
		f, err := strconv.ParseFloat(strings.TrimSpace(rv.String()), 64)
		return f, err == nil
	}
	return 0, false
}
