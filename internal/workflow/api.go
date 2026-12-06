package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"

	"grant-review-agent/internal/review"
)

type APIStore interface {
	Ping(context.Context) error
	CreateCase(context.Context, review.Packet, []byte) (StoredCase, error)
	GetCase(context.Context, string) (StoredCase, error)
	Decide(context.Context, string, string, string, string) (Decision, error)
	CreateRevision(context.Context, string, review.Packet, []byte) (StoredCase, error)
}

type API struct {
	store APIStore
}

func NewAPI(store APIStore) http.Handler {
	api := &API{store: store}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", api.health)
	mux.HandleFunc("POST /v1/cases", api.createCase)
	mux.HandleFunc("GET /v1/cases/{id}", api.getCase)
	mux.HandleFunc("POST /v1/cases/{id}/decision", api.decide)
	mux.HandleFunc("PUT /v1/cases/{id}/revision", api.revise)
	return securityHeaders(mux)
}

func (a *API) health(w http.ResponseWriter, r *http.Request) {
	if err := a.store.Ping(r.Context()); err != nil {
		log.Printf("health check failed: %v", err)
		writeError(w, http.StatusServiceUnavailable, "database unavailable")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (a *API) createCase(w http.ResponseWriter, r *http.Request) {
	packet, raw, err := readPacket(w, r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	result, err := a.store.CreateCase(r.Context(), packet, raw)
	if err != nil {
		a.writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, result)
}

func (a *API) getCase(w http.ResponseWriter, r *http.Request) {
	result, err := a.store.GetCase(r.Context(), r.PathValue("id"))
	if err != nil {
		a.writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (a *API) decide(w http.ResponseWriter, r *http.Request) {
	var request struct {
		BriefHash string `json:"brief_hash"`
		Reviewer  string `json:"reviewer"`
		Action    string `json:"action"`
	}
	if err := decodeJSON(w, r, &request); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	request.BriefHash = strings.TrimSpace(request.BriefHash)
	request.Reviewer = strings.TrimSpace(request.Reviewer)
	if len(request.BriefHash) != 64 || request.Reviewer == "" || len(request.Reviewer) > 200 ||
		(request.Action != "approve" && request.Action != "revise") {
		writeError(w, http.StatusBadRequest, "provide a 64-character brief_hash, reviewer, and action approve|revise")
		return
	}
	result, err := a.store.Decide(r.Context(), r.PathValue("id"), request.BriefHash, request.Reviewer, request.Action)
	if err != nil {
		a.writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, result)
}

func (a *API) revise(w http.ResponseWriter, r *http.Request) {
	packet, raw, err := readPacket(w, r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	result, err := a.store.CreateRevision(r.Context(), r.PathValue("id"), packet, raw)
	if err != nil {
		if errors.Is(err, ErrPacketID) {
			writeError(w, http.StatusBadRequest, ErrPacketID.Error())
			return
		}
		a.writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, result)
}

func readPacket(w http.ResponseWriter, r *http.Request) (review.Packet, []byte, error) {
	var packet review.Packet
	raw, err := decodeRawJSON(w, r, &packet)
	if err != nil {
		return review.Packet{}, nil, err
	}
	if err := validatePacket(packet); err != nil {
		return review.Packet{}, nil, err
	}
	return packet, raw, nil
}

func validatePacket(packet review.Packet) error {
	if packet.ID == "" || strings.TrimSpace(packet.ID) != packet.ID || len(packet.ID) > 128 {
		return fmt.Errorf("packet requires a trimmed ID of at most 128 characters")
	}
	for _, char := range packet.ID {
		if !((char >= 'a' && char <= 'z') || (char >= 'A' && char <= 'Z') ||
			(char >= '0' && char <= '9') || char == '-' || char == '_' || char == '.') {
			return fmt.Errorf("packet ID may contain only letters, digits, dot, underscore, and hyphen")
		}
	}
	for source, body := range packet.Documents {
		if source != "budget" && source != "confirmation" {
			return fmt.Errorf("unsupported document source %q", source)
		}
		if len(body) > 2000 {
			return fmt.Errorf("%s evidence exceeds 2000 bytes", source)
		}
	}
	return nil
}

func (a *API) writeStoreError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrNotFound):
		writeError(w, http.StatusNotFound, "case not found")
	case errors.Is(err, ErrStaleHash):
		writeError(w, http.StatusConflict, ErrStaleHash.Error())
	case errors.Is(err, ErrConflict):
		writeError(w, http.StatusConflict, ErrConflict.Error())
	default:
		log.Printf("workflow request failed: %v", err)
		writeError(w, http.StatusInternalServerError, "workflow storage error")
	}
}

func decodeJSON(w http.ResponseWriter, r *http.Request, target any) error {
	_, err := decodeRawJSON(w, r, target)
	return err
}

func decodeRawJSON(w http.ResponseWriter, r *http.Request, target any) ([]byte, error) {
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, fmt.Errorf("read request body: %w", err)
	}
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return nil, fmt.Errorf("invalid JSON body: %w", err)
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		if err == nil {
			return nil, fmt.Errorf("request body must contain one JSON value")
		}
		return nil, fmt.Errorf("invalid trailing JSON: %w", err)
	}
	return raw, nil
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	data, err := json.Marshal(value)
	if err != nil {
		log.Printf("encode HTTP response: %v", err)
		http.Error(w, "response encoding failed", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if _, err := w.Write(append(data, '\n')); err != nil {
		log.Printf("write HTTP response: %v", err)
	}
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"error": message})
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}
