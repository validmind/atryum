package main

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/validmind/atryum/internal/bodycap"
)

// A reply larger than the cap fails with a clear error instead of being read
// into memory whole.
func TestInvokeRefusesAnOversizedReply(t *testing.T) {
	chunk := []byte(strings.Repeat("x", 1<<16))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for written := int64(0); written <= bodycap.Result; written += int64(len(chunk)) {
			if _, err := w.Write(chunk); err != nil {
				return
			}
		}
	}))
	defer srv.Close()

	_, got, err := invoke(srv.URL, []byte(`{}`))
	if !errors.Is(err, bodycap.ErrTooLarge) {
		t.Fatalf("read %d bytes, err = %v; want ErrTooLarge", len(got), err)
	}
	if !strings.Contains(err.Error(), "reply is larger than the limit") {
		t.Fatalf("err = %q, want it to say the reply is too large", err)
	}
}

func TestInvokeReadsASmallReply(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	status, got, err := invoke(srv.URL, []byte(`{}`))
	if err != nil || status != http.StatusAccepted || string(got) != `{"ok":true}` {
		t.Fatalf("status %d, body %q, err %v", status, got, err)
	}
}
