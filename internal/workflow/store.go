package workflow

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"grant-review-agent/internal/review"
)

var (
	ErrNotFound  = errors.New("case not found")
	ErrConflict  = errors.New("case state conflict")
	ErrStaleHash = errors.New("brief hash does not match the current brief")
	ErrLeaseLost = errors.New("job lease was lost")
	ErrPacketID  = errors.New("revision packet ID must match case ID")
)

const (
	maxAttempts = 3
	leasePeriod = 3 * time.Minute
)

type Store struct {
	pool *pgxpool.Pool
}

type Decision struct {
	BriefHash string    `json:"brief_hash"`
	Reviewer  string    `json:"reviewer"`
	Action    string    `json:"action"`
	Time      time.Time `json:"time"`
}

type StoredCase struct {
	ID        string          `json:"id"`
	Version   int             `json:"version"`
	Status    string          `json:"status"`
	InputHash string          `json:"input_hash"`
	Brief     json.RawMessage `json:"brief,omitempty"`
	BriefHash string          `json:"brief_hash,omitempty"`
	Error     string          `json:"error,omitempty"`
	Decision  *Decision       `json:"decision,omitempty"`
	CreatedAt time.Time       `json:"created_at"`
	UpdatedAt time.Time       `json:"updated_at"`
}

type Job struct {
	ID        int64
	CaseID    string
	Version   int
	Attempt   int
	InputHash string
	Packet    review.Packet
}

func Open(ctx context.Context, databaseURL string) (*Store, error) {
	pool, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		return nil, fmt.Errorf("configure postgres: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("connect to postgres: %w", err)
	}
	store := &Store{pool: pool}
	if err := store.Migrate(ctx); err != nil {
		pool.Close()
		return nil, err
	}
	return store, nil
}

func (s *Store) Close() {
	s.pool.Close()
}

func (s *Store) Ping(ctx context.Context) error {
	return s.pool.Ping(ctx)
}

func (s *Store) Migrate(ctx context.Context) error {
	const schema = `
CREATE TABLE IF NOT EXISTS grant_cases (
    id text PRIMARY KEY,
    version integer NOT NULL CHECK (version > 0),
    packet jsonb NOT NULL,
    input_hash text NOT NULL,
    status text NOT NULL CHECK (status IN ('queued', 'processing', 'awaiting_review', 'approved', 'revision_requested', 'failed')),
    brief jsonb,
    brief_hash text,
    last_error text,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now()
);
CREATE TABLE IF NOT EXISTS review_jobs (
    id bigserial PRIMARY KEY,
    case_id text NOT NULL REFERENCES grant_cases(id),
    version integer NOT NULL,
    status text NOT NULL CHECK (status IN ('queued', 'processing', 'completed', 'failed')),
    attempts integer NOT NULL DEFAULT 0,
    available_at timestamptz NOT NULL DEFAULT now(),
    locked_until timestamptz,
    last_error text,
    created_at timestamptz NOT NULL DEFAULT now(),
    UNIQUE (case_id, version)
);
CREATE INDEX IF NOT EXISTS review_jobs_ready_idx
    ON review_jobs (available_at, id) WHERE status IN ('queued', 'processing');
CREATE TABLE IF NOT EXISTS review_decisions (
    id bigserial PRIMARY KEY,
    case_id text NOT NULL REFERENCES grant_cases(id),
    version integer NOT NULL,
    brief_hash text NOT NULL,
    reviewer text NOT NULL,
    action text NOT NULL CHECK (action IN ('approve', 'revise')),
    created_at timestamptz NOT NULL DEFAULT now(),
    UNIQUE (case_id, version)
);`
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin workflow migration: %w", err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(72419001)`); err != nil {
		return fmt.Errorf("lock workflow migration: %w", err)
	}
	if _, err := tx.Exec(ctx, schema); err != nil {
		return fmt.Errorf("migrate workflow database: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit workflow migration: %w", err)
	}
	return nil
}

func Hash(data []byte) string {
	digest := sha256.Sum256(data)
	return hex.EncodeToString(digest[:])
}

func (s *Store) CreateCase(ctx context.Context, packet review.Packet, raw []byte) (StoredCase, error) {
	encoded, err := json.Marshal(packet)
	if err != nil {
		return StoredCase{}, fmt.Errorf("encode packet: %w", err)
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return StoredCase{}, err
	}
	defer tx.Rollback(ctx)

	var result StoredCase
	err = tx.QueryRow(ctx, `
INSERT INTO grant_cases (id, version, packet, input_hash, status)
VALUES ($1, 1, $2, $3, 'queued')
RETURNING id, version, status, input_hash, created_at, updated_at`,
		packet.ID, encoded, Hash(raw),
	).Scan(&result.ID, &result.Version, &result.Status, &result.InputHash, &result.CreatedAt, &result.UpdatedAt)
	if err != nil {
		if isUniqueViolation(err) {
			return StoredCase{}, ErrConflict
		}
		return StoredCase{}, fmt.Errorf("create case: %w", err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO review_jobs (case_id, version, status) VALUES ($1, 1, 'queued')`, packet.ID); err != nil {
		return StoredCase{}, fmt.Errorf("enqueue review: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return StoredCase{}, fmt.Errorf("commit case: %w", err)
	}
	return result, nil
}

func (s *Store) GetCase(ctx context.Context, id string) (StoredCase, error) {
	var result StoredCase
	var brief []byte
	var briefHash, lastError *string
	err := s.pool.QueryRow(ctx, `
SELECT id, version, status, input_hash, brief, brief_hash, last_error, created_at, updated_at
FROM grant_cases WHERE id = $1`, id).Scan(
		&result.ID, &result.Version, &result.Status, &result.InputHash, &brief, &briefHash,
		&lastError, &result.CreatedAt, &result.UpdatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return StoredCase{}, ErrNotFound
	}
	if err != nil {
		return StoredCase{}, fmt.Errorf("read case: %w", err)
	}
	if len(brief) > 0 {
		result.Brief = append(json.RawMessage(nil), brief...)
	}
	if briefHash != nil {
		result.BriefHash = *briefHash
	}
	if lastError != nil {
		result.Error = *lastError
	}
	var decision Decision
	err = s.pool.QueryRow(ctx, `
SELECT brief_hash, reviewer, action, created_at
FROM review_decisions WHERE case_id = $1 AND version = $2`, id, result.Version,
	).Scan(&decision.BriefHash, &decision.Reviewer, &decision.Action, &decision.Time)
	if err == nil {
		result.Decision = &decision
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return StoredCase{}, fmt.Errorf("read decision: %w", err)
	}
	return result, nil
}

func (s *Store) Decide(ctx context.Context, id, expectedHash, reviewer, action string) (Decision, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Decision{}, err
	}
	defer tx.Rollback(ctx)
	var status, currentHash string
	var version int
	err = tx.QueryRow(ctx, `SELECT status, brief_hash, version FROM grant_cases WHERE id = $1 FOR UPDATE`, id).
		Scan(&status, &currentHash, &version)
	if errors.Is(err, pgx.ErrNoRows) {
		return Decision{}, ErrNotFound
	}
	if err != nil {
		return Decision{}, fmt.Errorf("read case for decision: %w", err)
	}
	if status != "awaiting_review" {
		return Decision{}, ErrConflict
	}
	if currentHash != expectedHash {
		return Decision{}, ErrStaleHash
	}
	var result Decision
	err = tx.QueryRow(ctx, `
INSERT INTO review_decisions (case_id, version, brief_hash, reviewer, action)
VALUES ($1, $2, $3, $4, $5)
RETURNING brief_hash, reviewer, action, created_at`, id, version, currentHash, reviewer, action).
		Scan(&result.BriefHash, &result.Reviewer, &result.Action, &result.Time)
	if err != nil {
		if isUniqueViolation(err) {
			return Decision{}, ErrConflict
		}
		return Decision{}, fmt.Errorf("save decision: %w", err)
	}
	status = "approved"
	if action == "revise" {
		status = "revision_requested"
	}
	if _, err := tx.Exec(ctx, `UPDATE grant_cases SET status = $2, updated_at = now() WHERE id = $1`, id, status); err != nil {
		return Decision{}, fmt.Errorf("update case decision: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return Decision{}, fmt.Errorf("commit decision: %w", err)
	}
	return result, nil
}

func (s *Store) CreateRevision(ctx context.Context, id string, packet review.Packet, raw []byte) (StoredCase, error) {
	if packet.ID != id {
		return StoredCase{}, ErrPacketID
	}
	encoded, err := json.Marshal(packet)
	if err != nil {
		return StoredCase{}, fmt.Errorf("encode revision: %w", err)
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return StoredCase{}, err
	}
	defer tx.Rollback(ctx)
	var version int
	var status string
	err = tx.QueryRow(ctx, `SELECT version, status FROM grant_cases WHERE id = $1 FOR UPDATE`, id).Scan(&version, &status)
	if errors.Is(err, pgx.ErrNoRows) {
		return StoredCase{}, ErrNotFound
	}
	if err != nil {
		return StoredCase{}, fmt.Errorf("read case for revision: %w", err)
	}
	if status != "revision_requested" {
		return StoredCase{}, ErrConflict
	}
	version++
	var result StoredCase
	err = tx.QueryRow(ctx, `
UPDATE grant_cases
SET version = $2, packet = $3, input_hash = $4, status = 'queued',
    brief = NULL, brief_hash = NULL, last_error = NULL, updated_at = now()
WHERE id = $1
RETURNING id, version, status, input_hash, created_at, updated_at`,
		id, version, encoded, Hash(raw),
	).Scan(&result.ID, &result.Version, &result.Status, &result.InputHash, &result.CreatedAt, &result.UpdatedAt)
	if err != nil {
		return StoredCase{}, fmt.Errorf("save revision: %w", err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO review_jobs (case_id, version, status) VALUES ($1, $2, 'queued')`, id, version); err != nil {
		return StoredCase{}, fmt.Errorf("enqueue revision: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return StoredCase{}, fmt.Errorf("commit revision: %w", err)
	}
	return result, nil
}

func (s *Store) ClaimJob(ctx context.Context) (*Job, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `
UPDATE review_jobs SET status = 'failed', last_error = 'worker lease expired after maximum attempts', locked_until = NULL
WHERE status = 'processing' AND attempts >= $1 AND locked_until <= now()`, maxAttempts); err != nil {
		return nil, fmt.Errorf("expire exhausted jobs: %w", err)
	}
	if _, err := tx.Exec(ctx, `
UPDATE grant_cases c SET status = 'failed', last_error = 'worker lease expired after maximum attempts', updated_at = now()
FROM review_jobs j
WHERE j.case_id = c.id AND j.version = c.version AND j.status = 'failed'
  AND c.status = 'processing' AND j.last_error = 'worker lease expired after maximum attempts'`); err != nil {
		return nil, fmt.Errorf("fail exhausted cases: %w", err)
	}

	job := &Job{}
	var packetJSON []byte
	err = tx.QueryRow(ctx, `
WITH candidate AS (
    SELECT id FROM review_jobs
    WHERE attempts < $1 AND available_at <= now()
      AND (status = 'queued' OR (status = 'processing' AND locked_until <= now()))
    ORDER BY available_at, id
    FOR UPDATE SKIP LOCKED
    LIMIT 1
)
UPDATE review_jobs j
SET status = 'processing', attempts = j.attempts + 1,
    locked_until = now() + make_interval(secs => $2::double precision)
FROM candidate, grant_cases c
WHERE j.id = candidate.id AND c.id = j.case_id AND c.version = j.version
RETURNING j.id, j.case_id, j.version, j.attempts, c.input_hash, c.packet`,
		maxAttempts, leasePeriod.Seconds(),
	).Scan(&job.ID, &job.CaseID, &job.Version, &job.Attempt, &job.InputHash, &packetJSON)
	if errors.Is(err, pgx.ErrNoRows) {
		if err := tx.Commit(ctx); err != nil {
			return nil, err
		}
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("claim review job: %w", err)
	}
	if err := json.Unmarshal(packetJSON, &job.Packet); err != nil {
		return nil, fmt.Errorf("decode job packet: %w", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE grant_cases SET status = 'processing', last_error = NULL, updated_at = now() WHERE id = $1 AND version = $2`, job.CaseID, job.Version); err != nil {
		return nil, fmt.Errorf("mark case processing: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit job claim: %w", err)
	}
	return job, nil
}

func (s *Store) CompleteJob(ctx context.Context, job Job, brief []byte) (string, error) {
	briefHash := Hash(brief)
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return "", err
	}
	defer tx.Rollback(ctx)
	tag, err := tx.Exec(ctx, `
UPDATE review_jobs SET status = 'completed', locked_until = NULL
WHERE id = $1 AND status = 'processing' AND attempts = $2 AND locked_until > now()`,
		job.ID, job.Attempt,
	)
	if err != nil {
		return "", fmt.Errorf("complete review job: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return "", ErrLeaseLost
	}
	tag, err = tx.Exec(ctx, `
UPDATE grant_cases SET status = 'awaiting_review', brief = $3, brief_hash = $4, last_error = NULL, updated_at = now()
WHERE id = $1 AND version = $2 AND status = 'processing'`,
		job.CaseID, job.Version, brief, briefHash,
	)
	if err != nil {
		return "", fmt.Errorf("save review brief: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return "", ErrLeaseLost
	}
	if err := tx.Commit(ctx); err != nil {
		return "", fmt.Errorf("commit completed review: %w", err)
	}
	return briefHash, nil
}

func (s *Store) FailJob(ctx context.Context, job Job, cause error) error {
	message := strings.TrimSpace(cause.Error())
	if len(message) > 1000 {
		message = message[:1000]
	}
	status := "queued"
	var delay time.Duration
	if job.Attempt >= maxAttempts {
		status = "failed"
	} else {
		delay = time.Duration(job.Attempt*job.Attempt) * time.Second
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	tag, err := tx.Exec(ctx, `
UPDATE review_jobs SET status = $3, last_error = $4, locked_until = NULL,
    available_at = now() + make_interval(secs => $5::double precision)
WHERE id = $1 AND status = 'processing' AND attempts = $2`,
		job.ID, job.Attempt, status, message, delay.Seconds(),
	)
	if err != nil {
		return fmt.Errorf("record failed review: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return ErrLeaseLost
	}
	caseStatus := "queued"
	if status == "failed" {
		caseStatus = "failed"
	}
	caseTag, err := tx.Exec(ctx, `
UPDATE grant_cases SET status = $3, last_error = $4, updated_at = now()
WHERE id = $1 AND version = $2 AND status = 'processing'`, job.CaseID, job.Version, caseStatus, message)
	if err != nil {
		return fmt.Errorf("record case failure: %w", err)
	}
	if caseTag.RowsAffected() != 1 {
		return ErrLeaseLost
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit failed review: %w", err)
	}
	return nil
}

func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}
