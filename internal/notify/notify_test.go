package notify

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
	"testing"
	"time"

	"tripwireserver/internal/decisions"
)

// ---------------------------------------------------------------------------
// In-memory Store fake — mirrors the Mongo repo's semantics, including
// atomic claims (mutex-guarded) and dedupe-key uniqueness.
// ---------------------------------------------------------------------------

type fakeStore struct {
	mu   sync.Mutex
	jobs map[string]*Job // keyed by ID
	byDK map[string]string
}

func newFakeStore() *fakeStore {
	return &fakeStore{jobs: map[string]*Job{}, byDK: map[string]string{}}
}

func (f *fakeStore) Enqueue(_ context.Context, j *Job) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, dup := f.byDK[j.DedupeKey]; dup {
		return false, nil
	}
	if j.ID == "" {
		j.ID = fmt.Sprintf("job-%d", len(f.jobs)+1)
	}
	if j.MaxAttempts == 0 {
		j.MaxAttempts = MaxAttempts
	}
	if j.Status == "" {
		j.Status = JobPending
	}
	if j.CreatedAt.IsZero() {
		j.CreatedAt = time.Now().UTC()
	}
	if j.NextAttemptAt.IsZero() {
		j.NextAttemptAt = j.CreatedAt
	}
	cp := *j
	f.jobs[j.ID] = &cp
	f.byDK[j.DedupeKey] = j.ID
	return true, nil
}

func (f *fakeStore) ClaimDue(_ context.Context, now time.Time, lockFor time.Duration, limit int) ([]*Job, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var candidates []*Job
	for _, j := range f.jobs {
		due := (j.Status == JobPending || j.Status == JobFailed) && !j.NextAttemptAt.After(now)
		stuck := j.Status == JobProcessing && j.LockedUntil != nil && j.LockedUntil.Before(now)
		if due || stuck {
			candidates = append(candidates, j)
		}
	}
	sort.Slice(candidates, func(i, k int) bool { return candidates[i].NextAttemptAt.Before(candidates[k].NextAttemptAt) })
	out := []*Job{}
	for _, j := range candidates {
		if len(out) >= limit {
			break
		}
		lock := now.Add(lockFor)
		j.Status = JobProcessing
		j.LockedUntil = &lock
		cp := *j
		out = append(out, &cp)
	}
	return out, nil
}

func (f *fakeStore) MarkSent(_ context.Context, id string, at time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	j := f.jobs[id]
	j.Status = JobSent
	j.SentAt = &at
	j.LastAttemptAt = &at
	j.LockedUntil = nil
	j.LastError = ""
	return nil
}

func (f *fakeStore) MarkFailed(_ context.Context, id, attemptErr string, next time.Time, dead bool, at time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	j := f.jobs[id]
	j.Attempts++
	j.LastAttemptAt = &at
	j.LastError = attemptErr
	j.NextAttemptAt = next
	j.LockedUntil = nil
	j.AttemptHistory = append(j.AttemptHistory, AttemptRecord{At: at, Error: attemptErr})
	if dead {
		j.Status = JobDeadLetter
	} else {
		j.Status = JobFailed
	}
	return nil
}

func (f *fakeStore) Defer(_ context.Context, id, reason string, next time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	j := f.jobs[id]
	j.Status = JobPending
	j.LastError = reason
	j.NextAttemptAt = next
	j.LockedUntil = nil
	return nil
}

func (f *fakeStore) ReleaseLock(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	j := f.jobs[id]
	j.Status = JobPending
	j.LockedUntil = nil
	return nil
}

func (f *fakeStore) List(_ context.Context, tenantID, status string, limit int) ([]*Job, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []*Job
	for _, j := range f.jobs {
		if j.TenantID != tenantID {
			continue
		}
		if status != "" && string(j.Status) != status {
			continue
		}
		cp := *j
		out = append(out, &cp)
	}
	return out, nil
}

func (f *fakeStore) GetForTenant(_ context.Context, tenantID, id string) (*Job, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	j, ok := f.jobs[id]
	if !ok || j.TenantID != tenantID {
		return nil, nil
	}
	cp := *j
	return &cp, nil
}

func (f *fakeStore) RetryDeadLetter(_ context.Context, tenantID, id string, at time.Time) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	j, ok := f.jobs[id]
	if !ok || j.TenantID != tenantID {
		return false, nil
	}
	if j.Status != JobDeadLetter && j.Status != JobFailed {
		return false, nil
	}
	j.Status = JobPending
	j.Attempts = 0
	j.NextAttemptAt = at
	j.LastError = ""
	j.LockedUntil = nil
	j.AttemptHistory = append(j.AttemptHistory, AttemptRecord{At: at, Error: "manual retry requested"})
	return true, nil
}

func (f *fakeStore) get(id string) *Job {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.jobs[id]
}

// fakeSender fails a configurable number of times, then succeeds.
type fakeSender struct {
	mu       sync.Mutex
	failNext int
	sent     int
	err      error
}

func (s *fakeSender) SendEmail(_ context.Context, _, _, _ string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failNext > 0 {
		s.failNext--
		return errors.New("smtp timeout")
	}
	s.sent++
	return s.err
}

func testJob(tenant, dk string) *Job {
	return &Job{
		TenantID: tenant, Recipient: "ops@example.com",
		Subject: "[Tripwire] NEW FINDING — x", Body: "body",
		NotificationType: TypeNewFinding, FindingID: "f-1",
		DedupeKey: dk, Status: JobPending,
		NextAttemptAt: time.Now().UTC().Add(-time.Second),
		CreatedAt:     time.Now().UTC(),
	}
}

func cfgOK() Config {
	return Config{Host: "smtp.test", Port: "587", Username: "u", Password: "p", From: "t@t.com"}
}

// ---------------------------------------------------------------------------
// Tests
// ---------------------------------------------------------------------------

func TestSuccessfulDelivery(t *testing.T) {
	store := newFakeStore()
	sender := &fakeSender{}
	w := NewWorker(store, sender, cfgOK())
	j := testJob("t1", "dk1")
	if _, err := store.Enqueue(context.Background(), j); err != nil {
		t.Fatal(err)
	}
	w.processBatch(context.Background())
	got := store.get(j.ID)
	if got.Status != JobSent || got.SentAt == nil || sender.sent != 1 {
		t.Fatalf("expected sent job, got %+v sent=%d", got, sender.sent)
	}
}

func TestRetryAfterTemporaryFailure(t *testing.T) {
	store := newFakeStore()
	sender := &fakeSender{failNext: 1}
	w := NewWorker(store, sender, cfgOK())
	now := time.Now().UTC()
	w.SetClock(func() time.Time { return now })
	j := testJob("t1", "dk2")
	store.Enqueue(context.Background(), j)

	w.processBatch(context.Background())
	got := store.get(j.ID)
	if got.Status != JobFailed || got.Attempts != 1 {
		t.Fatalf("expected failed attempt 1, got %+v", got)
	}
	if !got.NextAttemptAt.After(now) {
		t.Fatal("retry should be scheduled in the future")
	}

	// Advance past the 1-minute backoff (+jitter max 20% → use 2min to be safe).
	now = now.Add(2 * time.Minute)
	w.processBatch(context.Background())
	got = store.get(j.ID)
	if got.Status != JobSent || sender.sent != 1 {
		t.Fatalf("expected sent after retry, got %+v", got)
	}
}

func TestFiveFailuresDeadLetter(t *testing.T) {
	store := newFakeStore()
	sender := &fakeSender{err: errors.New("smtp down")} // always fails via err path? no—failNext path
	// failNext counts down; set high and rely on err for permanent failure.
	sender.failNext = 0
	sender.err = errors.New("smtp down")
	// fakeSender returns s.err only when failNext==0 — but err return also
	// doesn't count as sent; good.
	w := NewWorker(store, sender, cfgOK())
	now := time.Now().UTC()
	w.SetClock(func() time.Time { return now })
	j := testJob("t1", "dk3")
	store.Enqueue(context.Background(), j)

	// Drive 5 attempts, jumping past each backoff.
	for i := 0; i < 5; i++ {
		w.processBatch(context.Background())
		got := store.get(j.ID)
		if i < 4 && got.Status == JobDeadLetter {
			t.Fatalf("dead-lettered too early at attempt %d", i+1)
		}
		now = now.Add(2 * time.Hour) // past every backoff incl. jitter
	}
	got := store.get(j.ID)
	if got.Status != JobDeadLetter {
		t.Fatalf("expected dead_letter after 5 attempts, got %s", got.Status)
	}
	if got.Attempts != 5 || len(got.AttemptHistory) != 5 {
		t.Fatalf("attempt history not preserved: attempts=%d history=%d", got.Attempts, len(got.AttemptHistory))
	}
}

func TestStuckProcessingJobRecovered(t *testing.T) {
	store := newFakeStore()
	sender := &fakeSender{}
	w := NewWorker(store, sender, cfgOK())
	past := time.Now().UTC().Add(-time.Hour)
	lock := time.Now().UTC().Add(-time.Minute) // expired lock
	j := testJob("t1", "dk4")
	j.Status = JobProcessing
	j.LockedUntil = &lock
	j.NextAttemptAt = past
	store.Enqueue(context.Background(), j)

	// Enqueue stores as pending — overwrite status directly for the test.
	store.mu.Lock()
	store.jobs[j.ID].Status = JobProcessing
	store.jobs[j.ID].LockedUntil = &lock
	store.mu.Unlock()

	w.processBatch(context.Background())
	if store.get(j.ID).Status != JobSent {
		t.Fatal("stuck processing job should be reclaimed and sent")
	}
}

func TestMissingSMTPKeepsPending(t *testing.T) {
	store := newFakeStore()
	w := NewWorker(store, nil, Config{}) // nothing configured
	j := testJob("t1", "dk5")
	store.Enqueue(context.Background(), j)
	before := store.get(j.ID).Attempts

	w.processBatch(context.Background())
	got := store.get(j.ID)
	if got.Status != JobPending {
		t.Fatalf("job should stay pending without SMTP, got %s", got.Status)
	}
	if got.Attempts != before {
		t.Fatal("missing SMTP must not consume attempts")
	}
	if got.LastError != "smtp not configured" {
		t.Fatalf("expected config-missing recorded, got %q", got.LastError)
	}
}

func TestDuplicateEnqueueSuppressed(t *testing.T) {
	store := newFakeStore()
	q := NewQueueNotifier(store)
	f := &decisions.Finding{ID: "f-9", Title: "t", Severity: "High"}
	ctx := context.Background()

	if err := q.SendAlert(ctx, "t1", "a@b.c", f, "Dec", "Tw", "created"); err != nil {
		t.Fatal(err)
	}
	// Same event again (re-evaluation) → suppressed.
	if err := q.SendAlert(ctx, "t1", "a@b.c", f, "Dec", "Tw", "created"); err != nil {
		t.Fatal(err)
	}
	jobs, _ := store.List(ctx, "t1", "", 10)
	if len(jobs) != 1 {
		t.Fatalf("expected 1 job after duplicate enqueue, got %d", len(jobs))
	}
	// Different event type → new job.
	if err := q.SendAlert(ctx, "t1", "a@b.c", f, "Dec", "Tw", "resolved"); err != nil {
		t.Fatal(err)
	}
	jobs, _ = store.List(ctx, "t1", "", 10)
	if len(jobs) != 2 {
		t.Fatalf("expected 2 jobs for distinct events, got %d", len(jobs))
	}
}

func TestTenantIsolation(t *testing.T) {
	store := newFakeStore()
	j1 := testJob("t1", "dkA")
	j2 := testJob("t2", "dkB")
	store.Enqueue(context.Background(), j1)
	store.Enqueue(context.Background(), j2)

	jobs, _ := store.List(context.Background(), "t1", "", 10)
	if len(jobs) != 1 || jobs[0].TenantID != "t1" {
		t.Fatal("tenant t1 must only see its own jobs")
	}
	// Cross-tenant retry must fail.
	ok, _ := store.RetryDeadLetter(context.Background(), "t1", j2.ID, time.Now())
	if ok {
		t.Fatal("t1 must not retry t2's job")
	}
	got, _ := store.GetForTenant(context.Background(), "t1", j2.ID)
	if got != nil {
		t.Fatal("cross-tenant GetForTenant must return nil")
	}
}

func TestManualRetryDeadLetter(t *testing.T) {
	store := newFakeStore()
	sender := &fakeSender{err: errors.New("down")}
	w := NewWorker(store, sender, cfgOK())
	j := testJob("t1", "dkC")
	store.Enqueue(context.Background(), j)
	// Force dead-letter directly.
	store.mu.Lock()
	store.jobs[j.ID].Status = JobDeadLetter
	store.jobs[j.ID].Attempts = 5
	store.mu.Unlock()

	ok, err := store.RetryDeadLetter(context.Background(), "t1", j.ID, time.Now().UTC())
	if err != nil || !ok {
		t.Fatalf("retry should succeed, ok=%v err=%v", ok, err)
	}
	got := store.get(j.ID)
	if got.Status != JobPending || got.Attempts != 0 {
		t.Fatalf("dead-letter retry should reset to pending, got %+v", got)
	}
	// Worker picks it up again.
	sender.err = nil
	w.processBatch(context.Background())
	if store.get(j.ID).Status != JobSent {
		t.Fatal("retried job should deliver")
	}
}

func TestConcurrentClaimSingleWinner(t *testing.T) {
	store := newFakeStore()
	sender := &fakeSender{}
	j := testJob("t1", "dkD")
	store.Enqueue(context.Background(), j)

	// Two workers race on the same job — only one may claim it.
	w1 := NewWorker(store, sender, cfgOK())
	w2 := NewWorker(store, sender, cfgOK())
	var wg sync.WaitGroup
	for _, w := range []*Worker{w1, w2} {
		wg.Add(1)
		go func(w *Worker) {
			defer wg.Done()
			w.processBatch(context.Background())
		}(w)
	}
	wg.Wait()
	if sender.sent != 1 {
		t.Fatalf("job delivered %d times — duplicate send!", sender.sent)
	}
}

func TestBackoffSchedule(t *testing.T) {
	want := []time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute, time.Hour, 0}
	for i, w := range want {
		if got := retryDelay(i + 1); got != w {
			t.Fatalf("attempt %d backoff = %v, want %v", i+1, got, w)
		}
	}
}
