package api

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"log"
	"net"
	"net/http"
	"net/url"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
	"modernc.org/sqlite"

	"github.com/validmind/atryum/internal/mcp"
	"github.com/validmind/atryum/internal/publicerr"
	"github.com/validmind/atryum/internal/store"
)

// Messages an agent-facing or unauthenticated endpoint sends in place of an
// error the service didn't mark for the agent (see publicMessage). The
// detail (table, driver, SQL state, upstream address) goes to the log only.
const (
	publicNotFoundMessage = "not found"
	publicInternalMessage = "internal error"
)

// isStoreError reports whether err came from the database, so an agent gets
// a 500 for it rather than the status the handler chose for a rejection: it
// only picks that status, since an unmarked error's text never reaches the
// agent anyway. It covers database/sql's own errors (all "sql: ..."),
// a driver error from SQLite or PostgreSQL (including a dropped or timed-out
// connection, whose text names internal addresses), or a store guard such as
// a missing or mismatched tenant.
func isStoreError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, sql.ErrNoRows) || errors.Is(err, sql.ErrConnDone) || errors.Is(err, sql.ErrTxDone) ||
		errors.Is(err, driver.ErrBadConn) || errors.Is(err, store.ErrNoTenant) || errors.Is(err, store.ErrTenantMismatch) {
		return true
	}
	var pgErr *pgconn.PgError
	var pgConnectErr *pgconn.ConnectError
	var liteErr *sqlite.Error
	if errors.As(err, &pgErr) || errors.As(err, &pgConnectErr) || errors.As(err, &liteErr) {
		return true
	}
	if isConnectionError(err) {
		return true
	}
	// Scan, conversion and driver-registration errors from database/sql are
	// plain errors with this prefix.
	return strings.HasPrefix(err.Error(), "sql: ") || strings.Contains(err.Error(), ": sql: ")
}

// isConnectionError reports a network failure, timeout or cancellation on
// the way to the database, as pgx returns them ("failed to receive message:
// read tcp ...", "conn closed", "timeout: context deadline exceeded"). An
// HTTP client error (*url.Error) is a call to an upstream MCP server, not the
// store, so it keeps the status the handler chose.
func isConnectionError(err error) bool {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return false
	}
	var netErr net.Error
	return errors.As(err, &netErr) || pgconn.Timeout(err) ||
		errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
		strings.Contains(err.Error(), "conn closed")
}

// publicMessage is the text an agent may see for err: a service rejection
// marked with publicerr, or an embedder's mcp.Unavailable, whose Message is
// documented to reach the caller. ok is false for any other error. When the
// agent sees less than the error says, the rest is logged.
func publicMessage(r *http.Request, err error) (msg string, ok bool) {
	msg, ok = publicerr.Message(err)
	if !ok {
		var u *mcp.Unavailable
		if !errors.As(err, &u) {
			return "", false
		}
		msg = u.Message
	}
	if msg != err.Error() {
		logHiddenError(r, err)
	}
	return msg, true
}

// genericMessage is what an agent sees, in place of an unmarked error's
// text, for status: the status's own name for a 4xx, else "internal error".
func genericMessage(status int) string {
	if status >= http.StatusBadRequest && status < http.StatusInternalServerError {
		if text := http.StatusText(status); text != "" {
			return strings.ToLower(text)
		}
	}
	return publicInternalMessage
}

// logHiddenError logs the detail of an error an agent got a generic message
// for.
func logHiddenError(r *http.Request, err error) {
	log.Printf("[api] request failed method=%s path=%s err=%v", r.Method, r.URL.Path, err)
}

// writePublicError answers err at an agent-facing or unauthenticated
// endpoint. Not-found is a 404; an error the service marked for the agent
// (publicMessage) reaches it with status; anything else is logged and
// answered with a generic body: 500 for a store error, else status.
func writePublicError(w http.ResponseWriter, r *http.Request, status int, err error) {
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusNotFound, publicNotFoundMessage)
		return
	}
	if msg, ok := publicMessage(r, err); ok {
		writeError(w, status, msg)
		return
	}
	logHiddenError(r, err)
	if isStoreError(err) {
		status = http.StatusInternalServerError
	}
	writeError(w, status, genericMessage(status))
}

// writeLookupError answers a failed read at an agent-facing endpoint: 404
// for not-found, else a logged, generic 500.
func writeLookupError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusNotFound, publicNotFoundMessage)
		return
	}
	logHiddenError(r, err)
	writeError(w, http.StatusInternalServerError, publicInternalMessage)
}

// writePublicRPCError is writeRPCError for an error from the service: an
// error marked for the agent keeps its text; anything else is logged and
// answered with code and a generic message.
func (h *Handler) writePublicRPCError(w http.ResponseWriter, r *http.Request, id json.RawMessage, code int, err error) {
	if msg, ok := publicMessage(r, err); ok {
		h.writeRPCError(w, id, code, msg)
		return
	}
	if errors.Is(err, sql.ErrNoRows) {
		h.writeRPCError(w, id, code, publicNotFoundMessage)
		return
	}
	logHiddenError(r, err)
	h.writeRPCError(w, id, code, publicInternalMessage)
}
