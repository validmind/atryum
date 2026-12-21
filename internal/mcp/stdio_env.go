package mcp

import (
	"fmt"
	"log"
	"os"
	"runtime"
	"sort"
	"strings"

	"github.com/validmind/atryum/internal/config"
)

// StdioPassthroughEnvKey is a reserved key in a stdio server's env. Its value
// lists host environment variable names (comma or space separated) that the
// server's process receives from Atryum's environment. Atryum reads it and
// never passes the key itself to the process.
const StdioPassthroughEnvKey = "ATRYUM_PASSTHROUGH_ENV"

// stdioBaseEnvKeys are the only host variables a stdio MCP server gets
// without asking: what a process, and npx or uvx in particular, needs to find
// binaries, a home and temp directory, a locale and the system's CA
// certificates. None of them hold a credential. Names absent on the host are
// skipped; the Windows names are absent elsewhere.
var stdioBaseEnvKeys = []string{
	"PATH", "HOME", "USER", "LOGNAME", "SHELL",
	"TMPDIR", "TMP", "TEMP",
	"LANG", "LANGUAGE", "LC_ALL", "LC_CTYPE", "TZ",
	"XDG_CACHE_HOME", "XDG_CONFIG_HOME", "XDG_DATA_HOME",
	"SSL_CERT_FILE", "SSL_CERT_DIR", "NODE_EXTRA_CA_CERTS",
	// Windows: process start, user profile and app data directories.
	"SYSTEMROOT", "WINDIR", "COMSPEC", "PATHEXT", "USERPROFILE", "APPDATA", "LOCALAPPDATA", "PROGRAMDATA",
}

// stdioRefusedPassthrough reports whether name is one of Atryum's own
// settings, which a passthrough list can never hand to a stdio server. A
// server that truly needs such a value sets it in its own env.
func stdioRefusedPassthrough(name string) bool {
	upper := strings.ToUpper(name)
	switch upper {
	case "ANTHROPIC_API_KEY", "DATABASE_URL":
		return true
	}
	return strings.HasPrefix(upper, "ATRYUM_") || strings.HasPrefix(upper, "VM_")
}

// isStdioPassthroughKey reports whether a configured key is the reserved
// passthrough setting. Any spelling counts, so a mixed-case key is neither
// ignored nor handed to the child as a variable.
func isStdioPassthroughKey(k string) bool {
	return strings.EqualFold(k, StdioPassthroughEnvKey)
}

// stdioPassthroughNames splits a server's passthrough list, joining the lists
// of every spelling of the reserved key so each name is checked.
func stdioPassthroughNames(configured map[string]string) []string {
	keys := make([]string, 0, 1)
	for k := range configured {
		if isStdioPassthroughKey(k) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	var names []string
	for _, k := range keys {
		names = append(names, strings.FieldsFunc(configured[k], func(r rune) bool {
			return r == ',' || r == ' ' || r == '\t' || r == '\n' || r == '\r'
		})...)
	}
	return names
}

// stdioSecretLookingName reports whether a passthrough name looks like it
// holds a credential. Such names are allowed, since an operator may mean to
// pass one, but are logged so a mistake shows.
func stdioSecretLookingName(name string) bool {
	upper := strings.ToUpper(name)
	for _, part := range []string{"TOKEN", "SECRET", "KEY", "PASSWORD", "PASSWD", "CREDENTIAL", "PRIVATE"} {
		if strings.Contains(upper, part) {
			return true
		}
	}
	for _, prefix := range []string{"AWS_", "AZURE_", "GOOGLE_", "GCP_"} {
		if strings.HasPrefix(upper, prefix) {
			return true
		}
	}
	return false
}

// isStdioVarName reports whether name is a portable environment variable
// name: a letter or underscore, then letters, digits or underscores. Anything
// else can't be set by a shell, so listing it would silently pass nothing.
func isStdioVarName(name string) bool {
	if name == "" {
		return false
	}
	for i, r := range name {
		switch {
		case r == '_', r >= 'A' && r <= 'Z', r >= 'a' && r <= 'z':
		case i > 0 && r >= '0' && r <= '9':
		default:
			return false
		}
	}
	return true
}

// CheckStdioPassthrough validates a stdio server's passthrough list when the
// server is saved or loaded from config. It refuses names that are Atryum's
// own settings and logs, by name only, those that look like credentials.
func CheckStdioPassthrough(server string, env map[string]string) error {
	var refused, secretLooking, malformed []string
	for _, name := range stdioPassthroughNames(env) {
		switch {
		case !isStdioVarName(name):
			malformed = append(malformed, name)
		case stdioRefusedPassthrough(name):
			refused = append(refused, name)
		case stdioSecretLookingName(name):
			secretLooking = append(secretLooking, name)
		}
	}
	if len(malformed) > 0 {
		return fmt.Errorf("%s holds entries that aren't variable names (%s); list names separated by commas or spaces; a name holds only letters, digits and underscores, and starts with a letter or underscore", StdioPassthroughEnvKey, strings.Join(malformed, ", "))
	}
	if len(refused) > 0 {
		return fmt.Errorf("%s can't pass Atryum's own settings (%s) to a stdio server; set the value the server needs in its env instead", StdioPassthroughEnvKey, strings.Join(refused, ", "))
	}
	if len(secretLooking) > 0 {
		log.Printf("[mcp] warning: stdio server %q passes host variables that look like credentials: %s", server, strings.Join(secretLooking, ", "))
	}
	return nil
}

// CheckConfiguredUpstreams validates the stdio [[upstreams]] in the config
// file, enabled or not, so a bad passthrough list stops startup like other
// invalid config.
func CheckConfiguredUpstreams(cfg config.Config) error {
	for _, u := range cfg.Upstreams {
		if !strings.EqualFold(strings.TrimSpace(u.Mode), string(UpstreamModeStdio)) {
			continue
		}
		if err := CheckStdioPassthrough(u.Name, u.Env); err != nil {
			return fmt.Errorf("upstream %q: %w", u.Name, err)
		}
	}
	return nil
}

// buildStdioEnv builds a stdio server's environment from Atryum's own. It never
// starts from Atryum's whole environment, which holds the gateway's secrets.
// Windows treats environment names case-insensitively, so there "path" and
// "PATH" are the same variable.
func buildStdioEnv(configured map[string]string) (env []string, refused []string) {
	return stdioEnvFrom(os.LookupEnv, configured, runtime.GOOS == "windows")
}

// stdioEnvFrom returns the baseline host variables, then the host variables
// the server's passthrough list names (less Atryum's own), then the server's
// configured env, each later source winning over an earlier one for the same
// name, compared case-insensitively when foldCase is set. Each name appears
// once, so the child never sees two spellings of one variable. refused lists
// passthrough names that were dropped as Atryum's own.
func stdioEnvFrom(lookup func(string) (string, bool), configured map[string]string, foldCase bool) (env []string, refused []string) {
	canon := func(k string) string {
		if foldCase {
			return strings.ToUpper(k)
		}
		return k
	}
	type entry struct{ name, value string }
	vals := map[string]entry{}
	set := func(k, v string) { vals[canon(k)] = entry{k, v} }
	for _, k := range stdioBaseEnvKeys {
		if v, ok := lookup(k); ok {
			set(k, v)
		}
	}
	for _, k := range stdioPassthroughNames(configured) {
		if stdioRefusedPassthrough(k) {
			refused = append(refused, k)
			continue
		}
		if v, ok := lookup(k); ok {
			set(k, v)
		}
	}
	configuredKeys := make([]string, 0, len(configured))
	for k := range configured {
		if isStdioPassthroughKey(k) {
			continue
		}
		configuredKeys = append(configuredKeys, k)
	}
	sort.Strings(configuredKeys)
	for _, k := range configuredKeys {
		set(k, configured[k])
	}
	keys := make([]string, 0, len(vals))
	for k := range vals {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	env = make([]string, 0, len(keys))
	for _, k := range keys {
		env = append(env, vals[k].name+"="+vals[k].value)
	}
	return env, refused
}

// stdioEnv returns a stdio server's environment and logs, by name only, any
// passthrough names refused as Atryum's own, so the misconfiguration shows.
func (c *Client) stdioEnv(upstream Upstream) []string {
	env, refused := buildStdioEnv(upstream.Env)
	if len(refused) > 0 {
		log.Printf("[mcp] stdio env server=%s refused passthrough of Atryum's own settings: %s", upstream.Name, strings.Join(refused, ","))
	}
	return env
}
