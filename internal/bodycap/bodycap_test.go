package bodycap

import (
	"bytes"
	"errors"
	"strings"
	"testing"
)

func TestReadAll(t *testing.T) {
	for _, tc := range []struct {
		size    int
		wantErr bool
	}{{0, false}, {9, false}, {10, false}, {11, true}, {1 << 16, true}} {
		got, err := ReadAll(strings.NewReader(strings.Repeat("x", tc.size)), 10)
		if tc.wantErr {
			if !errors.Is(err, ErrTooLarge) {
				t.Fatalf("size %d: err = %v, want ErrTooLarge", tc.size, err)
			}
			if len(got) > 10 {
				t.Fatalf("size %d: read %d bytes past the cap", tc.size, len(got))
			}
			continue
		}
		if err != nil || len(got) != tc.size {
			t.Fatalf("size %d: got %d bytes, err %v", tc.size, len(got), err)
		}
	}
}

// An endless reply stops at the cap instead of being read forever.
func TestReaderStopsAnEndlessReply(t *testing.T) {
	_, err := ReadAll(endless{}, 1<<20)
	if !errors.Is(err, ErrTooLarge) {
		t.Fatalf("err = %v, want ErrTooLarge", err)
	}
}

type endless struct{}

func (endless) Read(p []byte) (int, error) {
	copy(p, bytes.Repeat([]byte("x"), len(p)))
	return len(p), nil
}
