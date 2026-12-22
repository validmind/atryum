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

	"github.com/validmind/atryum/internal/store"
)

// Messages an agent-facing or unauthenticated endpoint sends in place of a
// store error. The detail (table, driver, SQL state) goes to the log only.
const (
	publicNotFoundMessage = "not found"
	publicInternalMessage = "internal error"
)

// isStoreError reports whether err came from the database rather than from
// a check the caller can act on: database/sql's own errors (all "sql: ..."),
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
// store, so it is left for the caller to see as before.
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

// publicStoreError maps a store error to the status and message a caller
// outside the operator console may see, logging the detail. ok is false when
// err is not a store error.
func publicStoreError(r *http.Request, err error) (status int, message string, ok bool) {
	if !isStoreError(err) {
		return 0, "", false
	}
	if errors.Is(err, sql.ErrNoRows) {
		return http.StatusNotFound, publicNotFoundMessage, true
	}
	log.Printf("[api] store error method=%s path=%s err=%v", r.Method, r.URL.Path, err)
	return http.StatusInternalServerError, publicInternalMessage, true
}

// writePublicError answers err at an agent-facing or unauthenticated
// endpoint. A store error gets a generic body (404 for not-found, else 500);
// any other error is the service rejecting the request, so its own text
// reaches the caller with status.
func writePublicError(w http.ResponseWriter, r *http.Request, status int, err error) {
	if storeStatus, message, ok := publicStoreError(r, err); ok {
		writeError(w, storeStatus, message)
		return
	}
	writeError(w, status, err.Error())
}

// writeLookupError answers a failed read at an agent-facing endpoint: 404
// for not-found, else a logged, generic 500.
func writeLookupError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusNotFound, publicNotFoundMessage)
		return
	}
	log.Printf("[api] request failed method=%s path=%s err=%v", r.Method, r.URL.Path, err)
	writeError(w, http.StatusInternalServerError, publicInternalMessage)
}

// writePublicRPCError is writeRPCError for an error from the service: a
// store error's text is replaced by a generic message.
func (h *Handler) writePublicRPCError(w http.ResponseWriter, r *http.Request, id json.RawMessage, code int, err error) {
	if _, message, ok := publicStoreError(r, err); ok {
		h.writeRPCError(w, id, code, message)
		return
	}
	h.writeRPCError(w, id, code, err.Error())
}
