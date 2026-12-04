package store

import (
	"sync/atomic"

	"github.com/validmind/atryum/internal/mcp"
	"github.com/validmind/atryum/internal/secrets"
)

// secretCipher encrypts credentials at rest: upstream auth tokens, env and
// header values, OAuth client secrets, and OAuth tokens. It is nil, and values
// are stored as given, until SetSecretCipher is called with a key.
var secretCipher atomic.Pointer[secrets.Cipher]

// SetSecretCipher turns on encryption of stored credentials. Pass nil to turn
// it off. Call it before the first repository use.
func SetSecretCipher(c *secrets.Cipher) { secretCipher.Store(c) }

func sealSecret(s string) (string, error) { return secretCipher.Load().Encrypt(s) }

func openSecret(s string) (string, error) { return secretCipher.Load().Decrypt(s) }

// sealServerSecrets returns the upstream with its credential fields encrypted,
// and the encrypted env/header JSON. The caller's upstream is not modified.
func sealServerSecrets(upstream mcp.Upstream, envJSON string) (mcp.Upstream, string, error) {
	var err error
	if upstream.AuthToken, err = sealSecret(upstream.AuthToken); err != nil {
		return upstream, "", err
	}
	if upstream.OAuthClientSecret, err = sealSecret(upstream.OAuthClientSecret); err != nil {
		return upstream, "", err
	}
	if envJSON != "null" && envJSON != "{}" {
		if envJSON, err = sealSecret(envJSON); err != nil {
			return upstream, "", err
		}
	}
	return upstream, envJSON, nil
}
