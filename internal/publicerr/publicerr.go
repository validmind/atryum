// Package publicerr marks the errors whose text an agent may see.
//
// Agent-facing endpoints answer an error with its text only when it is
// marked here, wherever it sits in the error's chain; any other error reaches
// the agent as a generic message, and its detail goes to the log. A service
// rejection meant for the agent (a missing field, an unknown server, a wrong
// status) is created as a public error; everything else (database, network,
// upstream and embedder failures) stays private by default.
package publicerr

import (
	"errors"
	"fmt"
)

// Error is an error with the text an agent may see.
type Error struct {
	msg string
	err error
}

// New returns an error whose text, msg, an agent may see.
func New(msg string) error { return &Error{msg: msg} }

// Errorf is fmt.Errorf whose whole text an agent may see. A %w verb still
// wraps its operand, so errors.Is finds the sentinel.
func Errorf(format string, a ...any) error {
	err := fmt.Errorf(format, a...)
	return &Error{msg: err.Error(), err: err}
}

// Wrap keeps err, its text for the log and the operator, and gives an agent
// msg instead.
func Wrap(err error, msg string) error { return &Error{msg: msg, err: err} }

func (e *Error) Error() string {
	if e.err != nil {
		return e.err.Error()
	}
	return e.msg
}

func (e *Error) Unwrap() error { return e.err }

// Message is the text an agent may see for err: that of the outermost
// public error in its chain. ok is false when the chain has none.
func Message(err error) (msg string, ok bool) {
	var e *Error
	if errors.As(err, &e) {
		return e.msg, true
	}
	return "", false
}
