package workflow

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"grant-review-agent/internal/review"
)

type fakeAPIStore struct {
	created     StoredCase
	decision    Decision
	createErr   error
	decideErr   error
	revision    StoredCase
	revisionErr error
}

func (s *fakeAPIStore) Ping(context.Context) error { return nil }
func (s *fakeAPIStore) CreateCase(_ context.Context, packet review.Packet, raw []byte) (StoredCase, error) {
	if s.createErr != nil {
		return StoredCase{}, s.createErr
	}
	result := s.created
	result.ID = packet.ID
	result.InputHash = Hash(raw)
	result.Status = "queued"
	return result, nil
}
func (s *fakeAPIStore) GetCase(context.Context, string) (StoredCase, error) {
	return s.created, nil
}
func (s *fakeAPIStore) Decide(_ context.Context, _, _, _, _ string) (Decision, error) {
	return s.decision, s.decideErr
}
func (s *fakeAPIStore) CreateRevision(_ context.Context, _ string, _ review.Packet, _ []byte) (StoredCase, error) {
	return s.revision, s.revisionErr
}

func TestCreateCaseValidatesAndEnqueuesPacket(t *testing.T) {
	store := &fakeAPIStore{}
	handler := NewAPI(store)
	request := httptest.NewRequest(http.MethodPost, "/v1/cases",
		strings.NewReader(`{"id":"case-1","documents":{"budget":"Signature: present"}}`))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusAccepted {
		t.Fatalf("status = %d, body = %s", response.Code, response.Body)
	}
	var result StoredCase
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if result.ID != "case-1" || result.Status != "queued" || result.InputHash == "" {
		t.Fatalf("unexpected case response: %+v", result)
	}
}

func TestCreateCaseRejectsUnsupportedSourceAndUnknownFields(t *testing.T) {
	for _, body := range []string{
		`{"id":"case-1","documents":{"identity":"secret"}}`,
		`{"id":"case/1","documents":{}}`,
		`{"id":"case-1","documents":{},"unexpected":true}`,
		`{"id":"case-1","documents":{}} {}`,
	} {
		request := httptest.NewRequest(http.MethodPost, "/v1/cases", strings.NewReader(body))
		response := httptest.NewRecorder()
		NewAPI(&fakeAPIStore{}).ServeHTTP(response, request)
		if response.Code != http.StatusBadRequest {
			t.Errorf("body %s: expected 400, got %d: %s", body, response.Code, response.Body)
		}
	}
}

func TestDecisionRejectsStaleHash(t *testing.T) {
	store := &fakeAPIStore{decideErr: ErrStaleHash}
	request := httptest.NewRequest(http.MethodPost, "/v1/cases/case-1/decision",
		strings.NewReader(`{"brief_hash":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","reviewer":"reviewer-1","action":"approve"}`))
	response := httptest.NewRecorder()
	NewAPI(store).ServeHTTP(response, request)
	if response.Code != http.StatusConflict {
		t.Fatalf("expected 409 for stale brief, got %d: %s", response.Code, response.Body)
	}
}

func TestDecisionRejectsInvalidAction(t *testing.T) {
	request := httptest.NewRequest(http.MethodPost, "/v1/cases/case-1/decision",
		strings.NewReader(`{"brief_hash":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","reviewer":"reviewer-1","action":"delete"}`))
	response := httptest.NewRecorder()
	NewAPI(&fakeAPIStore{}).ServeHTTP(response, request)
	if response.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid action, got %d: %s", response.Code, response.Body)
	}
}

func TestRevisionRejectsMismatchedPacketID(t *testing.T) {
	store := &fakeAPIStore{revisionErr: ErrPacketID}
	request := httptest.NewRequest(http.MethodPut, "/v1/cases/case-1/revision",
		strings.NewReader(`{"id":"different-case","documents":{}}`))
	response := httptest.NewRecorder()
	NewAPI(store).ServeHTTP(response, request)
	if response.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for mismatched revision ID, got %d: %s", response.Code, response.Body)
	}
}
