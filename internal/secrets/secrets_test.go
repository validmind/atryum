package secrets

import (
	"encoding/base64"
	"errors"
	"strings"
	"testing"
)

const testKey = "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=" // 32 bytes

func TestRoundTrip(t *testing.T) {
	c, err := New(testKey)
	if err != nil || c == nil {
		t.Fatalf("New: %v %v", c, err)
	}
	enc, err := c.Encrypt("s3cret-token")
	if err != nil {
		t.Fatal(err)
	}
	if !IsEncrypted(enc) || strings.Contains(enc, "s3cret") {
		t.Fatalf("not encrypted: %q", enc)
	}
	again, _ := c.Encrypt("s3cret-token")
	if again == enc {
		t.Fatal("two encryptions of one value should differ (random nonce)")
	}
	if got, err := c.Decrypt(enc); err != nil || got != "s3cret-token" {
		t.Fatalf("Decrypt = %q, %v", got, err)
	}
	if again, _ := c.Encrypt(enc); again != enc {
		t.Fatal("an encrypted value must not be encrypted twice")
	}
}

func TestNoKeyStoresPlainAndReadsPlain(t *testing.T) {
	c, err := New("")
	if err != nil || c != nil {
		t.Fatalf("New(\"\") = %v, %v; want nil, nil", c, err)
	}
	if got, _ := c.Encrypt("tok"); got != "tok" {
		t.Fatalf("Encrypt without key = %q", got)
	}
	if got, err := c.Decrypt("tok"); err != nil || got != "tok" {
		t.Fatalf("Decrypt plain = %q, %v", got, err)
	}
}

func TestEmptyStaysEmpty(t *testing.T) {
	c, _ := New(testKey)
	if got, _ := c.Encrypt(""); got != "" {
		t.Fatalf("empty encrypted to %q", got)
	}
}

func TestEncryptedWithoutKeyOrWithWrongKeyFails(t *testing.T) {
	c, _ := New(testKey)
	enc, _ := c.Encrypt("tok")
	var none *Cipher
	if _, err := none.Decrypt(enc); !errors.Is(err, ErrKeyMissing) {
		t.Fatalf("no key: %v", err)
	}
	other, _ := New(base64.StdEncoding.EncodeToString([]byte(strings.Repeat("k", 32))))
	if _, err := other.Decrypt(enc); !errors.Is(err, ErrDecrypt) {
		t.Fatalf("wrong key: %v", err)
	}
	if _, err := c.Decrypt(prefix + "!!!"); !errors.Is(err, ErrDecrypt) {
		t.Fatalf("corrupt: %v", err)
	}
}

func TestParseKey(t *testing.T) {
	hexKey := strings.Repeat("ab", 32)
	if _, err := ParseKey(hexKey); err != nil {
		t.Fatalf("hex: %v", err)
	}
	for _, bad := range []string{"short", base64.StdEncoding.EncodeToString([]byte("too short"))} {
		if _, err := New(bad); err == nil {
			t.Fatalf("New(%q) should fail", bad)
		}
	}
}
