// Package bodycap bounds how much of a response Atryum reads from a server
// it doesn't control: an MCP upstream, an OAuth authorization server, an LLM
// provider or the ValidMind backend. A reply that runs past its cap fails
// that one call with ErrTooLarge instead of being read into memory whole.
package bodycap

import (
	"errors"
	"fmt"
	"io"
)

const (
	// Result caps an MCP result, an LLM reply or a backend reply: the same
	// ceiling as the largest request body Atryum accepts (10 MiB).
	Result int64 = 10 << 20
	// OAuth caps OAuth and OpenID metadata, client registration and token
	// replies, which are a few kilobytes in practice (1 MiB).
	OAuth int64 = 1 << 20
)

// ErrTooLarge is returned once a reply is longer than its cap.
var ErrTooLarge = errors.New("reply is larger than the limit")

// Reader returns r limited to max bytes. Reading past max returns an error
// wrapping ErrTooLarge rather than a silent EOF, so a cut-off reply is never
// mistaken for a complete one.
func Reader(r io.Reader, max int64) io.Reader {
	return &reader{r: r, left: max, max: max}
}

// ReadAll reads all of r, or fails with ErrTooLarge past max bytes.
func ReadAll(r io.Reader, max int64) ([]byte, error) {
	return io.ReadAll(Reader(r, max))
}

type reader struct {
	r    io.Reader
	left int64
	max  int64
}

func (l *reader) Read(p []byte) (int, error) {
	if l.left < 0 {
		return 0, l.err()
	}
	// Ask for one byte more than is left, to tell "exactly max" from "more".
	if int64(len(p)) > l.left+1 {
		p = p[:l.left+1]
	}
	n, err := l.r.Read(p)
	l.left -= int64(n)
	if l.left < 0 {
		return n + int(l.left), l.err()
	}
	return n, err
}

func (l *reader) err() error {
	return fmt.Errorf("%w (%d bytes)", ErrTooLarge, l.max)
}
