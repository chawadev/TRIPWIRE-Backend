package decisions

import (
	"context"
	"errors"
	"time"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"

	"tripwireserver/internal/tenants"
)

// Collection is the MongoDB collection backing this domain.
const Collection = "decisions"

// Repository is the persistence layer for decisions. It is deliberately thin:
// all queries and writes live here so the service layer never touches bson.
type Repository struct {
	col *mongo.Collection
}

// NewRepository wires a repository to the database handle.
func NewRepository(db *mongo.Database) *Repository {
	return &Repository{col: db.Collection(Collection)}
}

// EnsureIndexes creates the indexes this domain relies on. Safe to call on
// every boot — MongoDB ignores duplicate index definitions.
func (r *Repository) EnsureIndexes(ctx context.Context) error {
	indexes := []mongo.IndexModel{
		{
			// Tenant-scoped lookup by human-facing ticket key (NXP-12, etc).
			// References like "NXP-1" are only unique within one installation.
			Keys: bson.D{
				{Key: "tenantId", Value: 1},
				{Key: "reference", Value: 1},
			},
			Options: options.Index().SetUnique(false),
		},
		{
			// Tenant-scoped health filtering on the Decisions page.
			Keys: bson.D{
				{Key: "tenantId", Value: 1},
				{Key: "health", Value: 1},
			},
			Options: options.Index().SetSparse(false),
		},
		{
			// Tenant-scoped list ordering.
			Keys: bson.D{
				{Key: "tenantId", Value: 1},
				{Key: "createdAt", Value: -1},
			},
		},
	}
	_, err := r.col.Indexes().CreateMany(ctx, indexes)
	return err
}

// FindAll returns every decision for the requesting tenant, newest first.
func (r *Repository) FindAll(ctx context.Context) ([]Decision, error) {
	filter, err := tenants.Filter(ctx)
	if err != nil {
		return nil, err
	}
	opts := options.Find().SetSort(bson.D{{Key: "createdAt", Value: -1}})
	cursor, err := r.col.Find(ctx, filter, opts)
	if err != nil {
		return nil, err
	}
	defer cursor.Close(ctx)

	var out []Decision
	if err := cursor.All(ctx, &out); err != nil {
		return nil, err
	}
	if out == nil {
		out = []Decision{} // never return null to the frontend
	}
	return out, nil
}

// FindByIDOrReference looks a decision up by internal id OR its human-facing
// reference (the frontend accepts both, e.g. "d-1" or "NXP-12").
func (r *Repository) FindByIDOrReference(ctx context.Context, idOrRef string) (*Decision, error) {
	filter, err := tenants.Scope(ctx, bson.D{
		{Key: "$or", Value: bson.A{
			bson.D{{Key: "id", Value: idOrRef}},
			bson.D{{Key: "reference", Value: idOrRef}},
		}},
	})
	if err != nil {
		return nil, err
	}
	var d Decision
	err = r.col.FindOne(ctx, filter).Decode(&d)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &d, nil
}

// Create inserts a new decision document stamped with the request's tenant.
func (r *Repository) Create(ctx context.Context, d *Decision) error {
	tid, err := tenants.TenantID(ctx)
	if err != nil {
		return err
	}
	d.TenantID = tid
	_, err = r.col.InsertOne(ctx, d)
	return err
}

// SetTripwires replaces a decision's embedded tripwire list. Used by the
// tripwires domain after Gemini-generated candidates are validated.
func (r *Repository) SetTripwires(ctx context.Context, id string, tripwires []Tripwire) error {
	filter, err := tenants.Scope(ctx, bson.D{{Key: "id", Value: id}})
	if err != nil {
		return err
	}
	_, err = r.col.UpdateOne(ctx,
		filter,
		bson.D{{Key: "$set", Value: bson.D{{Key: "tripwires", Value: tripwires}}}},
	)
	return err
}

// Update writes the editable fields of an existing decision and appends the
// supplied history entry in the same operation.
func (r *Repository) Update(ctx context.Context, d *Decision, entry HistoryEntry) error {
	filter, err := tenants.Scope(ctx, bson.D{{Key: "id", Value: d.ID}})
	if err != nil {
		return err
	}
	_, err = r.col.UpdateOne(ctx,
		filter,
		bson.D{
			{Key: "$set", Value: bson.D{
				{Key: "title", Value: d.Title},
				{Key: "whatDecided", Value: d.WhatDecided},
				{Key: "whyDecided", Value: d.WhyDecided},
				{Key: "owner", Value: d.Owner},
				{Key: "ownerRole", Value: d.OwnerRole},
				{Key: "lifecycle", Value: d.Lifecycle},
				{Key: "nextReview", Value: d.NextReview},
				{Key: "project", Value: d.Project},
				{Key: "alternatives", Value: d.Alternatives},
				{Key: "assumptions", Value: d.Assumptions},
				{Key: "lastReviewed", Value: d.LastReviewed},
			}},
			{Key: "$push", Value: bson.D{{Key: "history", Value: entry}}},
		},
	)
	return err
}

// SetFindings replaces a decision's embedded findings list. Used by the
// findings domain when a finding's status changes.
func (r *Repository) SetFindings(ctx context.Context, id string, findings []Finding) error {
	filter, err := tenants.Scope(ctx, bson.D{{Key: "id", Value: id}})
	if err != nil {
		return err
	}
	_, err = r.col.UpdateOne(ctx,
		filter,
		bson.D{{Key: "$set", Value: bson.D{{Key: "findings", Value: findings}}}},
	)
	return err
}

// AppendHistory pushes one audit-trail entry onto a decision.
func (r *Repository) AppendHistory(ctx context.Context, id string, entry HistoryEntry) error {
	filter, err := tenants.Scope(ctx, bson.D{{Key: "id", Value: id}})
	if err != nil {
		return err
	}
	_, err = r.col.UpdateOne(ctx,
		filter,
		bson.D{{Key: "$push", Value: bson.D{{Key: "history", Value: entry}}}},
	)
	return err
}

// nowDate returns today's date as YYYY-MM-DD (UTC).
func nowDate() string {
	return time.Now().UTC().Format("2006-01-02")
}
