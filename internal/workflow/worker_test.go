package workflow

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"testing"

	"grant-review-agent/internal/review"
)

type fakeJobStore struct {
	job       *Job
	brief     []byte
	completed bool
	failed    error
}

func (s *fakeJobStore) ClaimJob(context.Context) (*Job, error) {
	job := s.job
	s.job = nil
	return job, nil
}

func (s *fakeJobStore) CompleteJob(_ context.Context, _ Job, brief []byte) (string, error) {
	s.completed = true
	s.brief = append([]byte(nil), brief...)
	return Hash(brief), nil
}

func (s *fakeJobStore) FailJob(_ context.Context, _ Job, err error) error {
	s.failed = err
	return nil
}

func TestWorkerProcessesAndPersistsBrief(t *testing.T) {
	store := &fakeJobStore{job: &Job{
		ID: 1, CaseID: "case-1", Version: 1, Attempt: 1,
		InputHash: "input-hash",
		Packet: review.Packet{ID: "case-1", Documents: map[string]string{
			"budget": "Budget total: 20000 units. Signature: present.",
		}},
	}}
	worker := NewWorker(store, review.Scripted{}, "scripted", log.New(io.Discard, "", 0))
	worked, err := worker.ProcessOne(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !worked || !store.completed || store.failed != nil {
		t.Fatalf("unexpected worker result: worked=%t completed=%t failed=%v", worked, store.completed, store.failed)
	}
	var brief Brief
	if err := json.Unmarshal(store.brief, &brief); err != nil {
		t.Fatal(err)
	}
	if brief.CaseID != "case-1" || brief.InputHash != "input-hash" ||
		brief.Draft.Finding.Status != "supported" || brief.Verified.Finding.Status != "supported" {
		t.Fatalf("unexpected persisted brief: %+v", brief)
	}
}
