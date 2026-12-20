package discovery

import (
	"context"
	"errors"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"

	"tripwireserver/internal/monitor"
	"tripwireserver/internal/tenants"
)

// Collection is the MongoDB collection backing this domain.
const Collection = "discovery_candidates"

// syncedCollection tracks per-issue Jira state for incremental syncs.
const syncedCollection = "synced_issues"

// Repository is the persistence layer for discovery candidates and the
// synced-issue bookkeeping used by the incremental sync pipeline.
type Repository struct {
	col    *mongo.Collection
	synced *mongo.Collection
}

// NewRepository wires a repository to the database handle.
func NewRepository(db *mongo.Database) *Repository {
	return &Repository{
		col:    db.Collection(Collection),
		synced: db.Collection(syncedCollection),
	}
}

// EnsureIndexes creates indexes this domain relies on. Safe on every boot.
func (r *Repository) EnsureIndexes(ctx context.Context) error {
	_, err := r.col.Indexes().CreateMany(ctx, []mongo.IndexModel{
		{Keys: bson.D{
			{Key: "tenantId", Value: 1},
			{Key: "status", Value: 1},
		}},
		{Keys: bson.D{
			{Key: "tenantId", Value: 1},
			{Key: "sourceType", Value: 1},
		}},
	})
	if err != nil {
		return err
	}
	// Issue keys like "NXP-1" are only unique within one installation — the
	// unique constraint must be compound with tenantId or tenants collide.
	_, err = r.synced.Indexes().CreateMany(ctx, []mongo.IndexModel{
		{Keys: bson.D{
			{Key: "tenantId", Value: 1},
			{Key: "key", Value: 1},
		}, Options: options.Index().SetUnique(true)},
	})
	return err
}

// FindAll returns every candidate for the requesting tenant, newest first.
func (r *Repository) FindAll(ctx context.Context) ([]Candidate, error) {
	filter, err := tenants.Filter(ctx)
	if err != nil {
		return nil, err
	}
	opts := options.Find().SetSort(bson.D{{Key: "_id", Value: -1}})
	cursor, err := r.col.Find(ctx, filter, opts)
	if err != nil {
		return nil, err
	}
	defer cursor.Close(ctx)

	var out []Candidate
	if err := cursor.All(ctx, &out); err != nil {
		return nil, err
	}
	if out == nil {
		out = []Candidate{}
	}
	for i := range out {
		// Mongo omits empty arrays — normalise so the API never returns null.
		if out[i].SuggestedAssumptions == nil {
			out[i].SuggestedAssumptions = []string{}
		}
		if out[i].Evidence == nil {
			out[i].Evidence = []EvidenceItem{}
		}
	}
	return out, nil
}

// FindByID returns one candidate by its public id ("dc-...").
func (r *Repository) FindByID(ctx context.Context, id string) (*Candidate, error) {
	filter, err := tenants.Scope(ctx, bson.D{{Key: "id", Value: id}})
	if err != nil {
		return nil, err
	}
	var c Candidate
	err = r.col.FindOne(ctx, filter).Decode(&c)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &c, nil
}

// Update writes the editable fields of a candidate (human review edits).
// Evidence and status are managed by their own code paths.
func (r *Repository) Update(ctx context.Context, c *Candidate) error {
	filter, err := tenants.Scope(ctx, bson.D{{Key: "id", Value: c.ID}})
	if err != nil {
		return err
	}
	_, err = r.col.UpdateOne(ctx,
		filter,
		bson.D{{Key: "$set", Value: bson.D{
			{Key: "statement", Value: c.Statement},
			{Key: "rationale", Value: c.Rationale},
			{Key: "owner", Value: c.Owner},
			{Key: "confidence", Value: c.Confidence},
			{Key: "suggestedAssumptions", Value: c.SuggestedAssumptions},
		}}},
	)
	return err
}

// SetStatus transitions a candidate's review status and optionally records
// the decision it was confirmed into.
func (r *Repository) SetStatus(ctx context.Context, id, status, decisionID string) error {
	set := bson.D{{Key: "status", Value: status}}
	if decisionID != "" {
		set = append(set, bson.E{Key: "decisionId", Value: decisionID})
	}
	filter, err := tenants.Scope(ctx, bson.D{{Key: "id", Value: id}})
	if err != nil {
		return err
	}
	_, err = r.col.UpdateOne(ctx,
		filter,
		bson.D{{Key: "$set", Value: set}},
	)
	return err
}

// InsertMany stores validated candidates in one round trip, stamped with the
// requesting tenant.
func (r *Repository) InsertMany(ctx context.Context, candidates []Candidate) error {
	if len(candidates) == 0 {
		return nil
	}
	tid, err := tenants.TenantID(ctx)
	if err != nil {
		return err
	}
	docs := make([]any, len(candidates))
	for i := range candidates {
		candidates[i].TenantID = tid
		docs[i] = candidates[i]
	}
	_, err = r.col.InsertMany(ctx, docs)
	return err
}

// UpdateCandidate refreshes the mutable fields of an existing Pending
// candidate when a re-sync produces the same decision with newer evidence.
func (r *Repository) UpdateCandidate(ctx context.Context, id string, c Candidate) error {
	filter, err := tenants.Scope(ctx, bson.D{{Key: "id", Value: id}})
	if err != nil {
		return err
	}
	_, err = r.col.UpdateOne(ctx,
		filter,
		bson.D{{Key: "$set", Value: bson.D{
			{Key: "rationale", Value: c.Rationale},
			{Key: "source", Value: c.Source},
			{Key: "owner", Value: c.Owner},
			{Key: "confidence", Value: c.Confidence},
			{Key: "suggestedAssumptions", Value: c.SuggestedAssumptions},
			{Key: "evidence", Value: c.Evidence},
		}}},
	)
	return err
}

// FindSyncedByKeys returns the stored sync state for the given issue keys,
// keyed by issue key. Missing keys simply aren't in the map.
func (r *Repository) FindSyncedByKeys(ctx context.Context, keys []string) (map[string]SyncedIssue, error) {
	out := make(map[string]SyncedIssue, len(keys))
	if len(keys) == 0 {
		return out, nil
	}
	filter, err := tenants.Scope(ctx, bson.D{{Key: "key", Value: bson.D{{Key: "$in", Value: keys}}}})
	if err != nil {
		return nil, err
	}
	cursor, err := r.synced.Find(ctx, filter)
	if err != nil {
		return nil, err
	}
	defer cursor.Close(ctx)

	var docs []SyncedIssue
	if err := cursor.All(ctx, &docs); err != nil {
		return nil, err
	}
	for _, d := range docs {
		out[d.Key] = d
	}
	return out, nil
}

// UpsertSyncedIssues records the latest Jira state for each processed issue.
func (r *Repository) UpsertSyncedIssues(ctx context.Context, issues []SyncedIssue) error {
	tid, err := tenants.TenantID(ctx)
	if err != nil {
		return err
	}
	for _, issue := range issues {
		issue.TenantID = tid
		_, err := r.synced.ReplaceOne(ctx,
			bson.D{
				{Key: "tenantId", Value: tid},
				{Key: "key", Value: issue.Key},
			},
			issue,
			options.Replace().SetUpsert(true),
		)
		if err != nil {
			return err
		}
	}
	return nil
}

// Snapshots returns the stored issue snapshots for a tenant — the evidence
// the monitor evaluates against. Explicit tenantID (not ctx scope) because
// the scheduler runs outside request context.
func (r *Repository) Snapshots(ctx context.Context, tenantID string) ([]monitor.IssueSnapshot, error) {
	cursor, err := r.synced.Find(ctx,
		bson.D{
			{Key: "tenantId", Value: tenantID},
			{Key: "snapshot", Value: bson.D{{Key: "$ne", Value: nil}}},
		},
		options.Find().SetProjection(bson.D{{Key: "snapshot", Value: 1}}),
	)
	if err != nil {
		return nil, err
	}
	defer cursor.Close(ctx)

	var docs []struct {
		Snapshot *monitor.IssueSnapshot `bson:"snapshot"`
	}
	if err := cursor.All(ctx, &docs); err != nil {
		return nil, err
	}
	out := make([]monitor.IssueSnapshot, 0, len(docs))
	for _, d := range docs {
		if d.Snapshot != nil {
			out = append(out, *d.Snapshot)
		}
	}
	return out, nil
}
