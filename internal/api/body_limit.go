package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// Request body limits. Every route reads its body through limitBody, so a
// body over the limit is refused with 413 instead of being read into memory.
const (
	// DefaultMaxRequestBodyBytes is the ceiling for every request (10 MiB). It
	// is also the limit of the agent routes, whose bodies carry a tool call's
	// arguments (MCP tools/call, invocations) or its result (the hook path's
	// PATCH), which can legitimately run to megabytes: a base64 image or file.
	DefaultMaxRequestBodyBytes int64 = 10 << 20
	// DefaultMaxAPIRequestBodyBytes is the limit of Atryum's operator, review
	// and agent-management API (1 MiB): rules, servers, agents and charters,
	// settings, plans and sessions are small JSON documents.
	DefaultMaxAPIRequestBodyBytes int64 = 1 << 20
)

// SetRequestBodyLimits sets the request body ceiling (applied to every route,
// and the limit of the agent routes) and the smaller limit of the operator
// API. A value of zero or less keeps the default.
func (h *Handler) SetRequestBodyLimits(maxBody, maxAPIBody int64) {
	h.maxRequestBody = maxBody
	h.maxAPIRequestBody = maxAPIBody
}

// RequestBodyLimits returns the limits in effect: the ceiling and the
// operator API's limit, defaults filled in and the API limit capped at the
// ceiling (which is applied first).
func (h *Handler) RequestBodyLimits() (ceiling, api int64) {
	return h.requestBodyLimit(), h.apiRequestBodyLimit()
}

func (h *Handler) requestBodyLimit() int64 {
	if h.maxRequestBody > 0 {
		return h.maxRequestBody
	}
	return DefaultMaxRequestBodyBytes
}

func (h *Handler) apiRequestBodyLimit() int64 {
	limit := DefaultMaxAPIRequestBodyBytes
	if h.maxAPIRequestBody > 0 {
		limit = h.maxAPIRequestBody
	}
	return min(limit, h.requestBodyLimit())
}

// limitBody refuses a request whose body is over max bytes with 413. A
// declared Content-Length over max is refused before anything is read; a
// body of unknown length (chunked) is cut off at max+1 bytes by
// http.MaxBytesReader, and the 400 the handler then writes for the broken
// body becomes the same 413.
func limitBody(max int64, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ContentLength > max {
			writeBodyTooLarge(w, r, max)
			return
		}
		if r.Body == nil || r.Body == http.NoBody {
			next.ServeHTTP(w, r)
			return
		}
		body := &limitedBody{ReadCloser: http.MaxBytesReader(w, r.Body, max)}
		r.Body = body
		if r.ContentLength >= 0 {
			// Declared and within the limit: the reader can't run over.
			next.ServeHTTP(w, r)
			return
		}
		next.ServeHTTP(&bodyLimitWriter{ResponseWriter: w, r: r, body: body, max: max}, r)
	})
}

// limitedBody records that its MaxBytesReader refused to read past the limit.
type limitedBody struct {
	io.ReadCloser
	exceeded bool
}

func (b *limitedBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	var tooLarge *http.MaxBytesError
	if err != nil && errors.As(err, &tooLarge) {
		b.exceeded = true
	}
	return n, err
}

// bodyLimitWriter turns the 400 a handler writes for a body cut off at the
// limit into a 413. Any other status passes through unchanged.
type bodyLimitWriter struct {
	http.ResponseWriter
	r         *http.Request
	body      *limitedBody
	max       int64
	swallowed bool
}

func (w *bodyLimitWriter) WriteHeader(status int) {
	if status == http.StatusBadRequest && w.body.exceeded {
		w.swallowed = true
		writeBodyTooLarge(w.ResponseWriter, w.r, w.max)
		return
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *bodyLimitWriter) Write(p []byte) (int, error) {
	if w.swallowed {
		return len(p), nil
	}
	return w.ResponseWriter.Write(p)
}

func (w *bodyLimitWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok && !w.swallowed {
		f.Flush()
	}
}

func (w *bodyLimitWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// writeIfBodyTooLarge writes the 413 when err comes from reading past a body
// limit, and reports whether it did.
func writeIfBodyTooLarge(w http.ResponseWriter, r *http.Request, err error) bool {
	var tooLarge *http.MaxBytesError
	if !errors.As(err, &tooLarge) {
		return false
	}
	writeBodyTooLarge(w, r, tooLarge.Limit)
	return true
}

// decodeOptionalJSON decodes a request body that may be empty into v. An
// empty body leaves v as it is. A body over the limit gets 413 and any other
// undecodable body 400; both return false, so the handler stops before it
// acts on a request it couldn't read (an approval without its create_rule,
// say).
func decodeOptionalJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	err := json.NewDecoder(r.Body).Decode(v)
	if err == nil || err == io.EOF {
		return true
	}
	if !writeIfBodyTooLarge(w, r, err) {
		writeError(w, http.StatusBadRequest, "invalid json")
	}
	return false
}

// writeBodyTooLarge writes the 413 for a body over max bytes: a JSON-RPC
// error (id null, as the request was never parsed) on the MCP routes, the
// usual {"error": ...} elsewhere.
func writeBodyTooLarge(w http.ResponseWriter, r *http.Request, max int64) {
	message := fmt.Sprintf("request body too large: the limit is %d bytes", max)
	// The rest of an oversized body is not worth reading to keep the
	// connection alive.
	w.Header().Set("Connection", "close")
	if strings.HasPrefix(r.URL.Path, "/mcp/") {
		errBody, _ := json.Marshal(map[string]any{"code": jsonRPCInvalidRequest, "message": message})
		writeJSON(w, http.StatusRequestEntityTooLarge, jsonRPCResponse{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: errBody})
		return
	}
	writeError(w, http.StatusRequestEntityTooLarge, message)
}

// jsonRPCInvalidRequest is JSON-RPC 2.0's "Invalid Request" error code.
const jsonRPCInvalidRequest = -32600

// operatorTokenBodyLimit is the limit of the operator-token sign-in, whose
// body is one token.
const operatorTokenBodyLimit = 4096
