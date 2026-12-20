package monitor

import (
	"context"
	"time"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

// stateCollection holds per-(tenant, tripwire) evaluation bookkeeping.
const stateCollection = "tripwire_states"

// StateRepository persists TripwireState docs. Claims use findOneAndUpdate
// so two app instances can never evaluate the same tripwire concurrently.
type StateRepository struct {
	col *mongo.Collection
}

// NewStateRepository wires the repository to the database.
func NewStateRepository(db *mongo.Database) *StateRepository {
	return &StateRepository{col: db.Collection(stateCollection)}
}

// EnsureIndexes creates the indexes the scheduler relies on.
func (r *StateRepository) EnsureIndexes(ctx context.Context) error {
	_, err := r.col.Indexes().CreateMany(ctx, []mongo.IndexModel{
		{
			Keys:    bson.D{{Key: "tenantId", Value: 1}, {Key: "tripwireId", Value: 1}},
			Options: options.Index().SetUnique(true),
		},
		{
			// Scheduler scan: due tripwires across all tenants.
			Keys: bson.D{{Key: "nextEvalAt", Value: 1}},
		},
	})
	return err
}

// ClaimDue atomically claims up to limit due tripwires: states whose
// nextEvalAt is in the past (or missing) and whose lock has expired. The
// lock prevents duplicate concurrent evaluation across restarts/instances.
// Each claimed state gets lockUntil = now + lockFor and nextEvalAt pushed
// forward optimistically; the caller updates them again after evaluating.
func (r *StateRepository) ClaimDue(ctx context.Context, now time.Time, lockFor time.Duration, limit int) ([]TripwireState, error) {
	lockUntil := now.Add(lockFor)
	// Push nextEvalAt forward by the lock window so a crashed evaluator
	// doesn't hot-loop the same tripwire — it becomes due again after
	// lockFor even if the result was never recorded.
	next := now.Add(lockFor)

	filter := bson.D{
		{Key: "$or", Value: bson.A{
			bson.D{{Key: "nextEvalAt", Value: bson.D{{Key: "$lte", Value: now}}}},
			bson.D{{Key: "nextEvalAt", Value: bson.D{{Key: "$exists", Value: false}}}},
		}},
		{Key: "$or", Value: bson.A{
			bson.D{{Key: "lockUntil", Value: bson.D{{Key: "$exists", Value: false}}}},
			bson.D{{Key: "lockUntil", Value: bson.D{{Key: "$lt", Value: now}}}},
			bson.D{{Key: "lockUntil", Value: nil}},
		}},
	}
	opts := options.FindOneAndUpdate().
		SetSort(bson.D{{Key: "nextEvalAt", Value: 1}}).
		SetReturnDocument(options.After).
		SetUpsert(false)

	out := make([]TripwireState, 0, limit)
	for len(out) < limit {
		var st TripwireState
		err := r.col.FindOneAndUpdate(ctx, filter,
			bson.D{{Key: "$set", Value: bson.D{
				{Key: "lockUntil", Value: lockUntil},
				{Key: "nextEvalAt", Value: next},
			}}}, opts).Decode(&st)
		if err == mongo.ErrNoDocuments {
			break
		}
		if err != nil {
			return nil, err
		}
		out = append(out, st)
		// Exclude the just-claimed doc from the next iteration.
		filter = append(filter, bson.E{Key: "_id", Value: bson.D{{Key: "$ne", Value: st.ID}}})
	}
	return out, nil
}

// RecordResult writes the post-evaluation timestamps and outcome, clearing
// the lock. Called after a successful (or failed) evaluation.
func (r *StateRepository) RecordResult(ctx context.Context, stateID primitive.ObjectID, evalAt, nextEvalAt time.Time, outcome string) error {
	_, err := r.col.UpdateOne(ctx,
		bson.D{{Key: "_id", Value: stateID}},
		bson.D{{Key: "$set", Value: bson.D{
			{Key: "lastEvalAt", Value: evalAt},
			{Key: "nextEvalAt", Value: nextEvalAt},
			{Key: "lastOutcome", Value: outcome},
			{Key: "lockUntil", Value: nil},
		}}},
	)
	return err
}

// ReleaseLock clears the lock without recording a result — used when the
// evaluation itself failed so the tripwire is retried on the next cycle
// instead of waiting out the lock window.
func (r *StateRepository) ReleaseLock(ctx context.Context, stateID primitive.ObjectID) {
	_, _ = r.col.UpdateOne(ctx,
		bson.D{{Key: "_id", Value: stateID}},
		bson.D{{Key: "$unset", Value: bson.D{{Key: "lockUntil", Value: ""}}}},
	)
}

// EnsureState creates the state doc for a tripwire that has never been
// evaluated (nextEvalAt zero → immediately due).
func (r *StateRepository) EnsureState(ctx context.Context, st TripwireState) error {
	_, err := r.col.UpdateOne(ctx,
		bson.D{
			{Key: "tenantId", Value: st.TenantID},
			{Key: "tripwireId", Value: st.TripwireID},
		},
		bson.D{
			{Key: "$setOnInsert", Value: bson.D{
				{Key: "tenantId", Value: st.TenantID},
				{Key: "tripwireId", Value: st.TripwireID},
				{Key: "decisionId", Value: st.DecisionID},
				{Key: "nextEvalAt", Value: time.Time{}},
			}},
		},
		options.Update().SetUpsert(true),
	)
	return err
}
