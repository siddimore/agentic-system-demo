package workflow

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"time"

	"github.com/cloudwego/eino/components/model"
	"grant-review-agent/internal/review"
)

type JobStore interface {
	ClaimJob(context.Context) (*Job, error)
	CompleteJob(context.Context, Job, []byte) (string, error)
	FailJob(context.Context, Job, error) error
}

type Brief struct {
	CaseID    string        `json:"case_id"`
	Policy    string        `json:"policy"`
	Model     string        `json:"model"`
	InputHash string        `json:"input_hash"`
	Draft     review.Result `json:"draft"`
	Verified  review.Result `json:"verified"`
}

type Worker struct {
	store     JobStore
	chatModel model.ToolCallingChatModel
	modelName string
	logger    *log.Logger
}

func NewWorker(store JobStore, chatModel model.ToolCallingChatModel, modelName string, logger *log.Logger) *Worker {
	if logger == nil {
		logger = log.Default()
	}
	return &Worker{store: store, chatModel: chatModel, modelName: modelName, logger: logger}
}

func (w *Worker) Run(ctx context.Context) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		worked, err := w.ProcessOne(ctx)
		if err != nil {
			w.logger.Printf("worker job error: %v", err)
		}
		if !worked {
			timer := time.NewTimer(time.Second)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
		}
	}
}

func (w *Worker) ProcessOne(ctx context.Context) (bool, error) {
	job, err := w.store.ClaimJob(ctx)
	if err != nil {
		return false, fmt.Errorf("claim job: %w", err)
	}
	if job == nil {
		return false, nil
	}
	if err := ctx.Err(); err != nil {
		return true, w.fail(*job, err)
	}

	draft, err := review.Run(ctx, w.chatModel, job.Packet, nil)
	if err != nil {
		return true, w.fail(*job, fmt.Errorf("draft: %w", err))
	}
	verified, err := review.Run(ctx, w.chatModel, job.Packet, &draft.Finding)
	if err != nil {
		return true, w.fail(*job, fmt.Errorf("independent check: %w", err))
	}
	data, err := json.Marshal(Brief{
		CaseID: job.Packet.ID, Policy: review.Policy, Model: w.modelName,
		InputHash: job.InputHash, Draft: draft, Verified: verified,
	})
	if err != nil {
		return true, w.fail(*job, fmt.Errorf("encode brief: %w", err))
	}
	hash, err := w.store.CompleteJob(ctx, *job, data)
	if err != nil {
		if err := w.fail(*job, err); err != nil {
			return true, err
		}
		return true, nil
	}
	w.logger.Printf("case %s v%d awaiting review (brief sha256 %s)", job.CaseID, job.Version, hash)
	return true, nil
}

func (w *Worker) fail(job Job, cause error) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := w.store.FailJob(ctx, job, cause); err != nil {
		return fmt.Errorf("%v; persist job failure: %w", cause, err)
	}
	return cause
}
