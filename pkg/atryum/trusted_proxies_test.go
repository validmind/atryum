package atryum

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// WithTrustedProxies adds to [server] trusted_proxies, and an entry that
// isn't a CIDR or an address stops the server before it starts.
func TestWithTrustedProxies(t *testing.T) {
	o := buildOptions([]Option{WithTrustedProxies([]string{"10.20.0.0/16"}), WithTrustedProxies([]string{"192.0.2.7"})})
	if got := strings.Join(o.trustedProxies, " "); got != "10.20.0.0/16 192.0.2.7" {
		t.Fatalf("trustedProxies = %q", got)
	}

	t.Setenv("ATRYUM_TRUSTED_PROXIES", "")
	path := filepath.Join(t.TempDir(), "atryum.toml")
	if err := os.WriteFile(path, []byte("[server]\ntrusted_proxies = [\"10.20.0.0/16\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := runServer([]string{"-config", path}, buildOptions([]Option{WithTrustedProxies([]string{"lb.internal"})}))
	if err == nil || !strings.Contains(err.Error(), "trusted proxies") || !strings.Contains(err.Error(), "lb.internal") {
		t.Fatalf("runServer = %v, want a trusted proxies error naming the entry", err)
	}
}
