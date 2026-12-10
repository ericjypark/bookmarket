package app

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

// APIError mirrors the Kotlin ApiException: it is rendered as
// {"error":{"code","message","requestId","details"}}.
type APIError struct {
	Status  int
	Code    string
	Message string
	Details any
}

func (e *APIError) Error() string { return e.Code + ": " + e.Message }

func apiErr(status int, code, message string) *APIError {
	return &APIError{Status: status, Code: code, Message: message}
}

func apiErrDetails(status int, code, message string, details any) *APIError {
	return &APIError{Status: status, Code: code, Message: message, Details: details}
}

func validationFailed(fields map[string]string) *APIError {
	return apiErrDetails(http.StatusBadRequest, "VALIDATION_FAILED", "Validation failed", map[string]any{"fields": fields})
}

type errorBody struct {
	Code      string `json:"code"`
	Message   string `json:"message"`
	RequestID string `json:"requestId"`
	Details   any    `json:"details"`
}

type errorResponse struct {
	Error errorBody `json:"error"`
}

func requestID(r *http.Request) string {
	if id := r.Header.Get("X-Request-Id"); id != "" {
		return id
	}
	return "req_" + newUUID()
}

func writeError(w http.ResponseWriter, r *http.Request, err error) {
	var apiError *APIError
	if !errors.As(err, &apiError) {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && strings.HasPrefix(pgErr.Code, "23") {
			// Integrity constraint violation (unique, check, FK, not-null),
			// matching Spring's DataIntegrityViolationException handler.
			apiError = apiErr(http.StatusConflict, "STATE_CONFLICT", "Request conflicts with existing state")
		} else {
			log.Printf("unhandled error %s %s: %v", r.Method, r.URL.Path, err)
			apiError = apiErr(http.StatusInternalServerError, "INTERNAL_ERROR", "Unexpected server error")
		}
	}
	writeJSON(w, apiError.Status, errorResponse{Error: errorBody{
		Code:      apiError.Code,
		Message:   apiError.Message,
		RequestID: requestID(r),
		Details:   apiError.Details,
	}})
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	data, err := json.Marshal(body)
	if err != nil {
		log.Printf("json encode failed: %v", err)
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

func writeRawJSON(w http.ResponseWriter, status int, data []byte) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

// result is what a handler returns: a status (0 = 200), a JSON body,
// and optionally pre-encoded JSON (used by caches and idempotency replay).
type result struct {
	status int
	body   any
	raw    []byte
}

func ok(body any) result                { return result{status: http.StatusOK, body: body} }
func withStatus(s int, body any) result { return result{status: s, body: body} }
func noContent() result                 { return result{status: http.StatusNoContent} }

type handlerFunc func(r *http.Request) (result, error)

func (s *Server) handle(h handlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				log.Printf("panic %s %s: %v", r.Method, r.URL.Path, rec)
				writeError(w, r, fmt.Errorf("panic: %v", rec))
			}
		}()
		res, err := h(r)
		if err != nil {
			writeError(w, r, err)
			return
		}
		status := res.status
		if status == 0 {
			status = http.StatusOK
		}
		switch {
		case status == http.StatusNoContent:
			w.WriteHeader(status)
		case res.raw != nil:
			writeRawJSON(w, status, res.raw)
		default:
			writeJSON(w, status, res.body)
		}
	}
}

const maxBodyBytes = 1 << 20

// decodeBody decodes a JSON request body. When optional is true an empty
// body leaves dst untouched (Spring @RequestBody(required = false)).
func decodeBody(r *http.Request, dst any, optional bool) error {
	data, err := io.ReadAll(io.LimitReader(r.Body, maxBodyBytes+1))
	if err != nil {
		return apiErr(http.StatusBadRequest, "VALIDATION_FAILED", "Request body could not be read")
	}
	if len(data) > maxBodyBytes {
		return apiErr(http.StatusRequestEntityTooLarge, "VALIDATION_FAILED", "Request body is too large")
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		if optional {
			return nil
		}
		return apiErr(http.StatusBadRequest, "VALIDATION_FAILED", "Request body is required")
	}
	if err := json.Unmarshal(data, dst); err != nil {
		return apiErr(http.StatusBadRequest, "VALIDATION_FAILED", "Request body is malformed")
	}
	return nil
}

// JTime serialises like java.time.Instant.toString / Jackson ISO_INSTANT:
// fractional seconds printed in groups of 3 digits, omitted when zero.
type JTime time.Time

func (t JTime) MarshalJSON() ([]byte, error) {
	return []byte(`"` + formatInstant(time.Time(t)) + `"`), nil
}

func formatInstant(t time.Time) string {
	t = t.UTC()
	base := t.Format("2006-01-02T15:04:05")
	n := t.Nanosecond()
	switch {
	case n == 0:
		return base + "Z"
	case n%1_000_000 == 0:
		return fmt.Sprintf("%s.%03dZ", base, n/1_000_000)
	case n%1_000 == 0:
		return fmt.Sprintf("%s.%06dZ", base, n/1_000)
	default:
		return fmt.Sprintf("%s.%09dZ", base, n)
	}
}

func jtimePtr(t *time.Time) *JTime {
	if t == nil {
		return nil
	}
	v := JTime(*t)
	return &v
}

func newUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	h := hex.EncodeToString(b[:])
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

// parseUUID accepts the canonical 8-4-4-4-12 form (any case) and returns it lowercased.
func parseUUID(value string) (string, bool) {
	if len(value) != 36 {
		return "", false
	}
	for i := 0; i < 36; i++ {
		c := value[i]
		if i == 8 || i == 13 || i == 18 || i == 23 {
			if c != '-' {
				return "", false
			}
			continue
		}
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return "", false
		}
	}
	return strings.ToLower(value), true
}

func uuidOr(value, code string) (string, error) {
	id, okID := parseUUID(value)
	if !okID {
		return "", apiErr(http.StatusBadRequest, code, "Invalid id")
	}
	return id, nil
}

func isBlank(s string) bool { return strings.TrimSpace(s) == "" }

func strPtrNonBlankTrim(s *string) *string {
	if s == nil {
		return nil
	}
	t := strings.TrimSpace(*s)
	if t == "" {
		return nil
	}
	return &t
}
