package notify

import (
	"context"
	"time"
)

// JobStatus is the lifecycle state of a notification job.
type JobStatus string

const (
	JobPending    JobStatus = "pending"
	JobProcessing JobStatus = "processing"
	JobSent       JobStatus = "sent"
	JobFailed     JobStatus = "failed"
	JobDeadLetter JobStatus = "dead_letter"
)

// MaxAttempts is the number of send attempts before a job is dead-lettered.
const MaxAttempts = 5

// Notification types recorded on each job.
const (
	TypeNewFinding = "new_finding"
	TypeSeverityUp = "severity_escalation"
	TypeResolution = "resolution"
)

// AttemptRecord preserves one failed delivery attempt for audit.
type AttemptRecord struct {
	At    time.Time `bson:"at" json:"at"`
	Error string    `bson:"error" json:"error"`
}

// Job is one queued alert email. It is persisted BEFORE any send is
// attempted, so a crash or SMTP outage never loses a notification.
type Job struct {
	ID               string `bson:"_id,omitempty" json:"id,omitempty"`
	TenantID         string `bson:"tenantId" json:"tenantId"`
	Recipient        string `bson:"recipient" json:"recipient"`
	Subject          string `bson:"subject" json:"subject"`
	Body             string `bson:"body" json:"body"`
	NotificationType string `bson:"notificationType" json:"notificationType"`
	FindingID        string `bson:"findingId,omitempty" json:"findingId,omitempty"`
	// DedupeKey is the idempotency anchor: tenant+finding+type+version.
	// The unique index makes repeat enqueues for the same event a no-op.
	DedupeKey      string          `bson:"dedupeKey" json:"dedupeKey"`
	Status         JobStatus       `bson:"status" json:"status"`
	Attempts       int             `bson:"attempts" json:"attempts"`
	MaxAttempts    int             `bson:"maxAttempts" json:"maxAttempts"`
	NextAttemptAt  time.Time       `bson:"nextAttemptAt" json:"nextAttemptAt"`
	LastAttemptAt  *time.Time      `bson:"lastAttemptAt,omitempty" json:"lastAttemptAt,omitempty"`
	LastError      string          `bson:"lastError,omitempty" json:"lastError,omitempty"`
	AttemptHistory []AttemptRecord `bson:"attemptHistory,omitempty" json:"attemptHistory,omitempty"`
	LockedUntil    *time.Time      `bson:"lockedUntil,omitempty" json:"-" json:"-"`
	CreatedAt      time.Time       `bson:"createdAt" json:"createdAt"`
	SentAt         *time.Time      `bson:"sentAt,omitempty" json:"sentAt,omitempty"`
}

// Store is the persistence contract the queue notifier, worker and admin
// endpoints share. *JobRepository (Mongo) and test fakes both implement it.
type Store interface {
	// Enqueue inserts a job unless DedupeKey already exists. Returns
	// inserted=false for duplicates — never an error.
	Enqueue(ctx context.Context, j *Job) (bool, error)
	// ClaimDue atomically claims up to limit due jobs for processing,
	// including processing jobs whose lock expired (worker crash recovery)
	// and pending/failed jobs whose nextAttemptAt has arrived.
	ClaimDue(ctx context.Context, now time.Time, lockFor time.Duration, limit int) ([]*Job, error)
	// MarkSent records a successful delivery.
	MarkSent(ctx context.Context, id string, at time.Time) error
	// MarkFailed records a failed attempt: appends to history, sets
	// lastError/nextAttemptAt, and dead-letters once attempts are exhausted.
	MarkFailed(ctx context.Context, id string, attemptErr string, nextAttemptAt time.Time, dead bool, at time.Time) error
	// Defer returns a claimed job to pending without counting an attempt —
	// used when SMTP isn't configured so config gaps never burn retries.
	Defer(ctx context.Context, id, reason string, nextAttemptAt time.Time) error
	// ReleaseLock clears the processing lock without touching status —
	// used when the worker itself fails mid-batch.
	ReleaseLock(ctx context.Context, id string) error
	// List returns jobs for one tenant, newest first, optionally filtered
	// by status ("" = all).
	List(ctx context.Context, tenantID, status string, limit int) ([]*Job, error)
	// GetForTenant fetches one job scoped to its tenant.
	GetForTenant(ctx context.Context, tenantID, id string) (*Job, error)
	// RetryDeadLetter resets a dead_letter/failed job to pending so the
	// worker picks it up again. Tenant-scoped; returns false when the job
	// doesn't exist for this tenant or isn't retryable.
	RetryDeadLetter(ctx context.Context, tenantID, id string, at time.Time) (bool, error)
}

// retryDelay returns the wait before the NEXT attempt after `failedAttempts`
// failures have been recorded. Schedule: 1m, 5m, 15m, 1h — the fifth failure
// dead-letters instead of scheduling.
func retryDelay(failedAttempts int) time.Duration {
	switch failedAttempts {
	case 1:
		return time.Minute
	case 2:
		return 5 * time.Minute
	case 3:
		return 15 * time.Minute
	case 4:
		return time.Hour
	default:
		return 0
	}
}
