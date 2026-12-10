package store

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"time"

	"github.com/validmind/atryum/internal/mcp"
	"github.com/validmind/atryum/internal/secrets"
)

const storeTestKey = "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY="

func useCipher(t *testing.T, key string) {
	t.Helper()
	c, err := secrets.New(key)
	if err != nil {
		t.Fatal(err)
	}
	SetSecretCipher(c)
	t.Cleanup(func() { SetSecretCipher(nil) })
}

func rawColumn(t *testing.T, db *sql.DB, query string, args ...any) string {
	t.Helper()
	var v sql.NullString
	if err := db.QueryRow(query, args...).Scan(&v); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return v.String
}

func secretUpstream() mcp.Upstream {
	return mcp.Upstream{
		Name: "secret-srv", Mode: mcp.UpstreamModeHTTP, BaseURL: "https://example.test/mcp",
		AuthToken: "bearer-abc", OAuthClientSecret: "client-xyz",
		AuthHeaders: []mcp.AuthHeader{{Name: "X-Api-Key", Value: "header-val"}},
		Timeout:     10 * time.Second, Enabled: true,
		Status: mcp.ServerStatus{AuthType: mcp.AuthTypeBearer, ConnectionStatus: mcp.ConnectionStatusUnknown, AuthStatus: mcp.AuthStatusUnknown},
	}
}

func TestServerSecretsEncryptedAtRest(t *testing.T) {
	db, cleanup := openTestDB(t)
	defer cleanup()
	if err := InitDB(db); err != nil {
		t.Fatal(err)
	}
	useCipher(t, storeTestKey)
	repo := NewServerRepo(db)
	ctx := context.Background()
	up := secretUpstream()
	if err := repo.CreateServer(ctx, up); err != nil {
		t.Fatal(err)
	}
	if up.AuthToken != "bearer-abc" {
		t.Fatal("caller's upstream was modified")
	}
	for _, col := range []string{"auth_token", "env_json", "oauth_client_secret"} {
		raw := rawColumn(t, db, "SELECT "+col+" FROM mcp_servers WHERE name = ?", "secret-srv")
		if !secrets.IsEncrypted(raw) {
			t.Fatalf("%s stored as %q, want encrypted", col, raw)
		}
		for _, plain := range []string{"bearer-abc", "client-xyz", "header-val"} {
			if strings.Contains(raw, plain) {
				t.Fatalf("%s leaks %q", col, plain)
			}
		}
	}
	got, err := repo.GetServerAny(ctx, "secret-srv")
	if err != nil {
		t.Fatal(err)
	}
	if got.AuthToken != "bearer-abc" || got.OAuthClientSecret != "client-xyz" {
		t.Fatalf("round trip: %+v", got)
	}
	if len(got.AuthHeaders) != 1 || got.AuthHeaders[0].Value != "header-val" {
		t.Fatalf("headers: %+v", got.AuthHeaders)
	}
	// Upsert re-encrypts too.
	up.AuthToken = "bearer-new"
	if err := repo.UpsertServer(ctx, up); err != nil {
		t.Fatal(err)
	}
	if raw := rawColumn(t, db, "SELECT auth_token FROM mcp_servers WHERE name = ?", "secret-srv"); !secrets.IsEncrypted(raw) {
		t.Fatalf("upsert stored %q", raw)
	}
	if got, _ := repo.GetServerAny(ctx, "secret-srv"); got.AuthToken != "bearer-new" {
		t.Fatalf("upsert round trip: %q", got.AuthToken)
	}
}

func TestPlainRowsReadableAndWrongKeyFails(t *testing.T) {
	db, cleanup := openTestDB(t)
	defer cleanup()
	if err := InitDB(db); err != nil {
		t.Fatal(err)
	}
	repo := NewServerRepo(db)
	ctx := context.Background()
	// Written before a key existed: plain text.
	if err := repo.CreateServer(ctx, secretUpstream()); err != nil {
		t.Fatal(err)
	}
	if raw := rawColumn(t, db, "SELECT auth_token FROM mcp_servers WHERE name = ?", "secret-srv"); raw != "bearer-abc" {
		t.Fatalf("no key should store plain, got %q", raw)
	}
	useCipher(t, storeTestKey)
	got, err := repo.GetServerAny(ctx, "secret-srv")
	if err != nil || got.AuthToken != "bearer-abc" || len(got.AuthHeaders) != 1 {
		t.Fatalf("plain row under key: %+v %v", got, err)
	}
	// Saved with the key, then read with none: must fail, not return ciphertext.
	if err := repo.UpsertServer(ctx, got); err != nil {
		t.Fatal(err)
	}
	SetSecretCipher(nil)
	if _, err := repo.GetServerAny(ctx, "secret-srv"); err == nil || !strings.Contains(err.Error(), "no encryption key") {
		t.Fatalf("want key-missing error, got %v", err)
	}
}

func TestOAuthSecretsEncryptedAtRest(t *testing.T) {
	db, cleanup := openTestDB(t)
	defer cleanup()
	if err := InitDB(db); err != nil {
		t.Fatal(err)
	}
	useCipher(t, storeTestKey)
	ctx := context.Background()
	if err := NewServerRepo(db).CreateServer(ctx, secretUpstream()); err != nil {
		t.Fatal(err)
	}
	repo := NewOAuthRepo(db)
	if err := repo.UpsertCredential(ctx, OAuthCredential{ServerName: "secret-srv", AccessToken: "at-1", RefreshToken: "rt-1"}); err != nil {
		t.Fatal(err)
	}
	for _, col := range []string{"access_token", "refresh_token"} {
		if raw := rawColumn(t, db, "SELECT "+col+" FROM oauth_credentials"); !secrets.IsEncrypted(raw) {
			t.Fatalf("%s stored as %q", col, raw)
		}
	}
	cred, err := repo.GetCredential(ctx, "secret-srv")
	if err != nil || cred.AccessToken != "at-1" || cred.RefreshToken != "rt-1" {
		t.Fatalf("credential round trip: %+v %v", cred, err)
	}
	if err := repo.UpsertConnectSession(ctx, OAuthConnectSession{State: "st", ServerName: "secret-srv", Status: "pending", CodeVerifier: "verifier-1", RedirectURI: "http://x", StartedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if raw := rawColumn(t, db, "SELECT code_verifier FROM oauth_connect_sessions"); !secrets.IsEncrypted(raw) {
		t.Fatalf("code_verifier stored as %q", raw)
	}
	if s, err := repo.GetConnectSession(ctx, "st"); err != nil || s.CodeVerifier != "verifier-1" {
		t.Fatalf("session round trip: %+v %v", s, err)
	}
	if s, err := repo.GetLatestConnectSessionByServer(ctx, "secret-srv"); err != nil || s.CodeVerifier != "verifier-1" {
		t.Fatalf("latest session round trip: %+v %v", s, err)
	}
}

func TestListServersToleratesUndecryptableRow(t *testing.T) {
	db, cleanup := openTestDB(t)
	defer cleanup()
	if err := InitDB(db); err != nil {
		t.Fatal(err)
	}
	repo := NewServerRepo(db)
	ctx := context.Background()
	// "a-plain" is stored before any key exists; "b-sealed" under the key.
	plain := secretUpstream()
	plain.Name = "a-plain"
	if err := repo.CreateServer(ctx, plain); err != nil {
		t.Fatal(err)
	}
	useCipher(t, storeTestKey)
	sealed := secretUpstream()
	sealed.Name = "b-sealed"
	if err := repo.CreateServer(ctx, sealed); err != nil {
		t.Fatal(err)
	}

	// Lose the key: the sealed server is listed with an error and no
	// credentials, and the plain one is untouched.
	SetSecretCipher(nil)
	items, total, err := repo.ListServers(ctx, mcp.ServerFilter{})
	if err != nil || total != 2 || len(items) != 2 {
		t.Fatalf("list = %d items, total %d, err %v", len(items), total, err)
	}
	if items[0].CredentialError != "" || items[0].AuthToken != "bearer-abc" {
		t.Fatalf("plain server: %+v", items[0])
	}
	bad := items[1]
	if bad.CredentialError == "" || bad.AuthToken != "" || bad.OAuthClientSecret != "" || len(bad.AuthHeaders) != 0 || len(bad.Env) != 0 {
		t.Fatalf("sealed server should be flagged and blank: %+v", bad)
	}
	// Reading it by name stays strict, so nothing can use or re-save blanks.
	if _, err := repo.GetServerAny(ctx, "b-sealed"); err == nil {
		t.Fatal("GetServerAny must fail without the key")
	}
	// And with the wrong key.
	useCipher(t, "YWJjZGVmZ2hpamtsbW5vcHFyc3R1dnd4eXowMTIzNDU=")
	items, _, err = repo.ListServers(ctx, mcp.ServerFilter{})
	if err != nil || items[1].CredentialError == "" {
		t.Fatalf("wrong key list: %+v %v", items, err)
	}
}
