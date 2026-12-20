package notify

import (
	"context"
	"math/rand"
	"time"

	"tripwireserver/internal/util"
)

// Sender is the delivery primitive the worker needs — *Mailer satisfies it.
// Kept as an interface so tests can substitute a fake SMTP server.
type Sender interface {
	SendEmail(ctx context.Context, to, subject, body string) error
}

// Worker is the background delivery loop for notification_jobs. It claims
// due jobs atomically (safe across replicas/restarts), sends via SMTP, and
// schedules exponential-backoff retries. It never blocks evaluation — jobs
// are enqueued by the monitor and drained here independently.
type Worker struct {
	store   Store
	sender  Sender // nil when SMTP isn't configured
	cfg     Config
	batch   int
	lockFor time.Duration
	now     func() time.Time
}

// NewWorker wires the delivery worker. sender may be nil — jobs then stay
// pending with "smtp not configured" recorded until config appears.
func NewWorker(store Store, sender Sender, cfg Config) *Worker {
	return &Worker{
		store: store, sender: sender, cfg: cfg,
		batch: 25, lockFor: 2 * time.Minute, now: time.Now,
	}
}

// SetClock overrides the clock — tests only.
func (w *Worker) SetClock(now func() time.Time) { w.now = now }

// Run loops until ctx is cancelled, processing due jobs every interval.
func (w *Worker) Run(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = 30 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	util.Info("notification worker started", "interval", interval.String())
	for {
		select {
		case <-ctx.Done():
			util.Info("notification worker stopped")
			return
		case <-ticker.C:
			w.processBatch(ctx)
		}
	}
}

// processBatch claims and delivers one batch of due jobs. Every failure is
// per-job — one bad job never stalls the queue.
func (w *Worker) processBatch(ctx context.Context) {
	now := w.now().UTC()
	jobs, err := w.store.ClaimDue(ctx, now, w.lockFor, w.batch)
	if err != nil {
		util.Error("notification claim failed", "error", err)
		return
	}
	for _, j := range jobs {
		w.deliver(ctx, j, now)
	}
}

// deliver handles one claimed job: send, mark sent, or schedule retry.
func (w *Worker) deliver(ctx context.Context, j *Job, now time.Time) {
	// SMTP not configured → don't burn an attempt. Record why and retry
	// shortly; jobs survive until credentials are added.
	if w.sender == nil || !w.cfg.Configured() {
		next := now.Add(30 * time.Second)
		if err := w.store.Defer(ctx, j.ID, "smtp not configured", next); err != nil {
			util.Error("notification defer failed", "job", j.ID, "error", err)
		}
		return
	}

	err := w.sender.SendEmail(ctx, j.Recipient, j.Subject, j.Body)
	if err == nil {
		if merr := w.store.MarkSent(ctx, j.ID, w.now().UTC()); merr != nil {
			util.Error("notification mark-sent failed", "job", j.ID, "error", merr)
		}
		return
	}

	// Failed attempt: attempts becomes j.Attempts+1 inside MarkFailed.
	attempts := j.Attempts + 1
	dead := attempts >= j.MaxAttempts || attempts >= MaxAttempts
	var next time.Time
	if !dead {
		next = now.Add(withJitter(retryDelay(attempts)))
	}
	if err := w.store.MarkFailed(ctx, j.ID, err.Error(), next, dead, now); err != nil {
		util.Error("notification mark-failed failed", "job", j.ID, "error", err)
		return
	}
	util.Warn("notification delivery failed",
		"job", j.ID, "attempt", attempts, "dead", dead, "error", err)
}

// withJitter adds ±20% randomness so retries across many jobs don't align
// into a thundering herd against the SMTP server.
func withJitter(d time.Duration) time.Duration {
	if d <= 0 {
		return d
	}
	spread := float64(d) * 0.2
	delta := (rand.Float64()*2 - 1) * spread
	return d + time.Duration(delta)
}
