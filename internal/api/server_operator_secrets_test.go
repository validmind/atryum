package api

import (
	"context"
	"strings"
	"testing"

	"github.com/validmind/atryum/internal/mcp"
	"github.com/validmind/atryum/internal/secrets"
	"github.com/validmind/atryum/internal/store"
)

const testSecretsKey = "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY="

func TestToOperatorServerShowsCredentialError(t *testing.T) {
	view := toOperatorServer(mcp.Upstream{Name: "locked", Mode: mcp.UpstreamModeHTTP, Enabled: true, CredentialError: `server "locked" auth token: key missing`})
	if view.CredentialError == "" {
		t.Fatalf("view should carry the credential error: %+v", view)
	}
	if view.HasAuthToken {
		t.Fatal("blank credentials must not read as a stored token")
	}
	if ok := toOperatorServer(mcp.Upstream{Name: "fine", Mode: mcp.UpstreamModeHTTP}); ok.CredentialError != "" {
		t.Fatalf("a readable server has no credential error: %+v", ok)
	}
}

func TestUpsertRefusesServerWithUndecryptableCredentials(t *testing.T) {
	cipher, err := secrets.New("MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=")
	if err != nil {
		t.Fatal(err)
	}
	store.SetSecretCipher(cipher)
	t.Cleanup(func() { store.SetSecretCipher(nil) })

	svc, repo := newCredentialTestService(t)
	ctx := context.Background()
	createHTTPServerWithSecrets(t, svc)

	// The key is lost. A save that leaves secrets blank ("keep what is
	// stored") must not go through and replace the encrypted values.
	store.SetSecretCipher(nil)
	_, err = svc.Upsert(ctx, "echo", OperatorServerUpsertRequest{Name: "echo", Mode: string(mcp.UpstreamModeHTTP), BaseURL: "https://example.test/mcp"})
	if err == nil || !strings.Contains(err.Error(), "delete the server") {
		t.Fatalf("Upsert err = %v, want a refusal that says how to recover", err)
	}

	list, err := svc.List(ctx, mcp.ServerFilter{})
	if err != nil || len(list.Items) != 1 || list.Items[0].CredentialError == "" {
		t.Fatalf("list should flag the server: %+v %v", list, err)
	}
	// Deleting works without the key, and the server can then be recreated.
	if err := svc.Delete(ctx, "echo", false); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.GetServerAny(ctx, "echo"); err == nil {
		t.Fatal("server should be gone")
	}
}

// A server whose row holds nothing encrypted (an OAuth public client) can be
// edited while its OAuth tokens can't be decrypted. Moving it to a new host
// must still drop the old host's tokens, or they would be sent to the new
// host once the key is back.
func TestHostChangeDeletesUndecryptableOAuthTokens(t *testing.T) {
	cipher, err := secrets.New(testSecretsKey)
	if err != nil {
		t.Fatal(err)
	}
	store.SetSecretCipher(cipher)
	t.Cleanup(func() { store.SetSecretCipher(nil) })

	svc, _, oauthRepo := newCredentialTestServiceWithOAuth(t)
	ctx := context.Background()
	if _, err := svc.Upsert(ctx, "", OperatorServerUpsertRequest{Name: "notes", Mode: string(mcp.UpstreamModeHTTP), BaseURL: "https://old.example/mcp"}); err != nil {
		t.Fatal(err)
	}
	if err := oauthRepo.UpsertCredential(ctx, store.OAuthCredential{ServerName: "notes", AccessToken: "old-host-access", RefreshToken: "old-host-refresh"}); err != nil {
		t.Fatal(err)
	}

	store.SetSecretCipher(nil) // the key is lost
	view, err := svc.Upsert(ctx, "notes", OperatorServerUpsertRequest{Name: "notes", Mode: string(mcp.UpstreamModeHTTP), BaseURL: "https://new.example/mcp"})
	if err != nil {
		t.Fatalf("Upsert: %v", err)
	}
	if !view.ReauthNeeded {
		t.Fatalf("moving host should ask for a reconnect: %+v", view)
	}

	store.SetSecretCipher(cipher) // the key is back
	if cred, err := oauthRepo.GetCredential(ctx, "notes"); err == nil {
		t.Fatalf("old host's tokens survived the host change: %+v", cred)
	}
}
