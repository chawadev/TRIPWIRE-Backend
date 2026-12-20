package notify

import (
	"context"
	"errors"
	"time"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

// jobCollection is the durable notification queue.
const jobCollection = "notification_jobs"

// JobRepository persists notification jobs in MongoDB.
type JobRepository struct {
	col *mongo.Collection
}

// NewJobRepository wires the repository to the database.
func NewJobRepository(db *mongo.Database) *JobRepository {
	return &JobRepository{col: db.Collection(jobCollection)}
}

// EnsureIndexes creates the indexes the worker and admin endpoints need:
// a unique dedupe key (idempotency), the due-job scan, and tenant listing.
func (r *JobRepository) EnsureIndexes(ctx context.Context) error {
	_, err := r.col.Indexes().CreateMany(ctx, []mongo.IndexModel{
		{
			Keys:    bson.D{{Key: "dedupeKey", Value: 1}},
			Options: options.Index().SetUnique(true),
		},
		{
			// Worker scan: claimable jobs ordered by due time.
			Keys: bson.D{{Key: "status", Value: 1}, {Key: "nextAttemptAt", Value: 1}},
		},
		{
			Keys: bson.D{{Key: "tenantId", Value: 1}, {Key: "status", Value: 1}},
		},
	})
	return err
}

// Enqueue inserts a job unless its DedupeKey already exists. Duplicate-key
// errors are treated as successful no-ops — idempotent by design.
func (r *JobRepository) Enqueue(ctx context.Context, j *Job) (bool, error) {
	if j.ID == "" {
		j.ID = primitive.NewObjectID().Hex()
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
	_, err := r.col.InsertOne(ctx, j)
	if err != nil {
		var we mongo.WriteException
		if errors.As(err, &we) && len(we.WriteErrors) > 0 && we.WriteErrors[0].Code == 11000 {
			return false, nil // duplicate dedupeKey — already queued
		}
		return false, err
	}
	return true, nil
}

// ClaimDue atomically claims up to limit due jobs. Claimable means:
//   - status pending or failed with nextAttemptAt <= now, OR
//   - status processing whose lock expired (worker crashed mid-send).
//
// Each claim flips the job to processing with lockedUntil = now+lockFor so
// concurrent workers/restarts can never deliver the same email twice.
func (r *JobRepository) ClaimDue(ctx context.Context, now time.Time, lockFor time.Duration, limit int) ([]*Job, error) {
	lockUntil := now.Add(lockFor)

	claimable := bson.A{
		bson.D{
			{Key: "status", Value: bson.D{{Key: "$in", Value: bson.A{JobPending, JobFailed}}}},
			{Key: "nextAttemptAt", Value: bson.D{{Key: "$lte", Value: now}}},
		},
		bson.D{
			{Key: "status", Value: JobProcessing},
			{Key: "lockedUntil", Value: bson.D{{Key: "$lt", Value: now}}},
		},
	}
	filter := bson.D{{Key: "$or", Value: claimable}}
	opts := options.FindOneAndUpdate().
		SetSort(bson.D{{Key: "nextAttemptAt", Value: 1}}).
		SetReturnDocument(options.After)

	out := make([]*Job, 0, limit)
	for len(out) < limit {
		var j Job
		err := r.col.FindOneAndUpdate(ctx, filter,
			bson.D{{Key: "$set", Value: bson.D{
				{Key: "status", Value: JobProcessing},
				{Key: "lockedUntil", Value: lockUntil},
			}}}, opts).Decode(&j)
		if err == mongo.ErrNoDocuments {
			break
		}
		if err != nil {
			return nil, err
		}
		out = append(out, &j)
		filter = append(filter, bson.E{Key: "_id", Value: bson.D{{Key: "$ne", Value: j.ID}}})
	}
	return out, nil
}

// MarkSent records a successful delivery and clears the processing lock.
func (r *JobRepository) MarkSent(ctx context.Context, id string, at time.Time) error {
	_, err := r.col.UpdateOne(ctx,
		bson.D{{Key: "_id", Value: id}},
		bson.D{{Key: "$set", Value: bson.D{
			{Key: "status", Value: JobSent},
			{Key: "sentAt", Value: at},
			{Key: "lastAttemptAt", Value: at},
			{Key: "lockedUntil", Value: nil},
			{Key: "lastError", Value: ""},
		}}},
	)
	return err
}

// MarkFailed records one failed attempt. `dead` forces dead_letter
// regardless of the attempts counter (used when MaxAttempts is reached).
func (r *JobRepository) MarkFailed(ctx context.Context, id string, attemptErr string, nextAttemptAt time.Time, dead bool, at time.Time) error {
	status := JobFailed
	if dead {
		status = JobDeadLetter
	}
	_, err := r.col.UpdateOne(ctx,
		bson.D{{Key: "_id", Value: id}},
		bson.D{
			{Key: "$inc", Value: bson.D{{Key: "attempts", Value: 1}}},
			{Key: "$set", Value: bson.D{
				{Key: "status", Value: status},
				{Key: "lastAttemptAt", Value: at},
				{Key: "lastError", Value: attemptErr},
				{Key: "nextAttemptAt", Value: nextAttemptAt},
				{Key: "lockedUntil", Value: nil},
			}},
			{Key: "$push", Value: bson.D{{Key: "attemptHistory", Value: AttemptRecord{At: at, Error: attemptErr}}}},
		},
	)
	return err
}

// Defer returns a claimed job to pending without counting an attempt —
// used when SMTP isn't configured so a config gap never burns retries.
func (r *JobRepository) Defer(ctx context.Context, id, reason string, nextAttemptAt time.Time) error {
	_, err := r.col.UpdateOne(ctx,
		bson.D{{Key: "_id", Value: id}},
		bson.D{{Key: "$set", Value: bson.D{
			{Key: "status", Value: JobPending},
			{Key: "lastError", Value: reason},
			{Key: "nextAttemptAt", Value: nextAttemptAt},
			{Key: "lockedUntil", Value: nil},
		}}},
	)
	return err
}

// ReleaseLock clears the processing lock without touching status.
func (r *JobRepository) ReleaseLock(ctx context.Context, id string) error {
	_, err := r.col.UpdateOne(ctx,
		bson.D{{Key: "_id", Value: id}},
		bson.D{
			{Key: "$set", Value: bson.D{{Key: "status", Value: JobPending}}},
			{Key: "$unset", Value: bson.D{{Key: "lockedUntil", Value: ""}}},
		},
	)
	return err
}

// List returns jobs for one tenant, newest first.
func (r *JobRepository) List(ctx context.Context, tenantID, status string, limit int) ([]*Job, error) {
	filter := bson.D{{Key: "tenantId", Value: tenantID}}
	if status != "" {
		filter = append(filter, bson.E{Key: "status", Value: JobStatus(status)})
	}
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	cur, err := r.col.Find(ctx, filter,
		options.Find().SetSort(bson.D{{Key: "createdAt", Value: -1}}).SetLimit(int64(limit)))
	if err != nil {
		return nil, err
	}
	defer cur.Close(ctx)
	var out []*Job
	for cur.Next(ctx) {
		var j Job
		if err := cur.Decode(&j); err != nil {
			return nil, err
		}
		out = append(out, &j)
	}
	return out, cur.Err()
}

// GetForTenant fetches one job scoped to its tenant — cross-tenant reads
// simply find nothing.
func (r *JobRepository) GetForTenant(ctx context.Context, tenantID, id string) (*Job, error) {
	var j Job
	err := r.col.FindOne(ctx, bson.D{
		{Key: "_id", Value: id},
		{Key: "tenantId", Value: tenantID},
	}).Decode(&j)
	if err == mongo.ErrNoDocuments {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &j, nil
}

// RetryDeadLetter resets a dead_letter or failed job to pending with a
// fresh attempt budget. Scoped by tenant; returns false when the job isn't
// found for this tenant or isn't in a retryable state.
func (r *JobRepository) RetryDeadLetter(ctx context.Context, tenantID, id string, at time.Time) (bool, error) {
	res, err := r.col.UpdateOne(ctx,
		bson.D{
			{Key: "_id", Value: id},
			{Key: "tenantId", Value: tenantID},
			{Key: "status", Value: bson.D{{Key: "$in", Value: bson.A{JobDeadLetter, JobFailed}}}},
		},
		bson.D{
			{Key: "$set", Value: bson.D{
				{Key: "status", Value: JobPending},
				{Key: "attempts", Value: 0},
				{Key: "nextAttemptAt", Value: at},
				{Key: "lastError", Value: ""},
				{Key: "lockedUntil", Value: nil},
			}},
			{Key: "$push", Value: bson.D{{Key: "attemptHistory", Value: AttemptRecord{
				At:    at,
				Error: "manual retry requested",
			}}}},
		},
	)
	if err != nil {
		return false, err
	}
	return res.ModifiedCount == 1, nil
}
