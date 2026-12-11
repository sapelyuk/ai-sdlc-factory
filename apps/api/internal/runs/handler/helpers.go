package handler

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"

	"github.com/sapelyuk/ai-sdlc-factory/apps/api/internal/identity"
	"github.com/sapelyuk/ai-sdlc-factory/apps/api/internal/runs/domain"
)

// maxRequestBytes bounds a run/transition request body. The largest field is a
// 4096-character reason, so 1 MiB is far above what the contract accepts.
const maxRequestBytes = 1 << 20

var errRequestTooLarge = errors.New("request body exceeds 1 MiB")

func decodeBody(r *http.Request, target any) error {
	if r == nil || r.Body == nil {
		return nil
	}
	data, err := io.ReadAll(io.LimitReader(r.Body, maxRequestBytes+1))
	if err != nil {
		return err
	}
	if len(data) > maxRequestBytes {
		return errRequestTooLarge
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return errors.New("request body is required")
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return err
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		if err == nil {
			return errors.New("request body must contain a single JSON value")
		}
		return err
	}
	return nil
}

// decodeOptionalBody behaves like decodeBody but tolerates an absent or empty
// body: the kill request body is optional (OpenAPI killRun requestBody
// required: false). Unknown fields are still rejected.
func decodeOptionalBody(r *http.Request, target any) error {
	if r == nil || r.Body == nil {
		return nil
	}
	data, err := io.ReadAll(io.LimitReader(r.Body, maxRequestBytes+1))
	if err != nil {
		return err
	}
	if len(data) > maxRequestBytes {
		return errRequestTooLarge
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return nil
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return err
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		if err == nil {
			return errors.New("request body must contain a single JSON value")
		}
		return err
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(value); err != nil {
		slog.Error("failed to encode runs response", "error", err)
	}
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"error": message})
}

func writeValidationError(w http.ResponseWriter, message string, details map[string]string) {
	writeJSON(w, http.StatusUnprocessableEntity, map[string]any{
		"error":   message,
		"details": details,
	})
}

// writeRepositoryError maps repository failures onto the platform status codes.
func writeRepositoryError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, domain.ErrNotFound):
		writeError(w, http.StatusNotFound, "run not found")
	case errors.Is(err, identity.ErrMissingTenantContext):
		writeError(w, http.StatusBadRequest, err.Error())
	default:
		slog.Error("runs repository error", "error", err)
		writeError(w, http.StatusInternalServerError, "internal runs error")
	}
}
