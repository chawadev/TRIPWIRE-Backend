package decisions

import (
	"context"
	"errors"
	"time"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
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
			// Fast lookup by human-facing ticket key (NXP-12, etc).
			Keys:    bson.D{{Key: "reference", Value: 1}},
			Options: options.Index().SetUnique(false),
		},
		{
			// Health filtering on the Decisions page.
			Keys:    bson.D{{Key: "health", Value: 1}},
			Options: options.Index().SetSparse(false),
		},
	}
	_, err := r.col.Indexes().CreateMany(ctx, indexes)
	return err
}

// FindAll returns every decision, newest first.
func (r *Repository) FindAll(ctx context.Context) ([]Decision, error) {
	opts := options.Find().SetSort(bson.D{{Key: "createdAt", Value: -1}})
	cursor, err := r.col.Find(ctx, bson.D{}, opts)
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
	filter := bson.D{
		{Key: "$or", Value: bson.A{
			bson.D{{Key: "id", Value: idOrRef}},
			bson.D{{Key: "reference", Value: idOrRef}},
		}},
	}
	var d Decision
	err := r.col.FindOne(ctx, filter).Decode(&d)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &d, nil
}

// Create inserts a new decision document.
func (r *Repository) Create(ctx context.Context, d *Decision) error {
	_, err := r.col.InsertOne(ctx, d)
	return err
}

// SetTripwires replaces a decision's embedded tripwire list. Used by the
// tripwires domain after Gemini-generated candidates are validated.
func (r *Repository) SetTripwires(ctx context.Context, id string, tripwires []Tripwire) error {
	_, err := r.col.UpdateOne(ctx,
		bson.D{{Key: "id", Value: id}},
		bson.D{{Key: "$set", Value: bson.D{{Key: "tripwires", Value: tripwires}}}},
	)
	return err
}

// Update writes the editable fields of an existing decision and appends the
// supplied history entry in the same operation.
func (r *Repository) Update(ctx context.Context, d *Decision, entry HistoryEntry) error {
	_, err := r.col.UpdateOne(ctx,
		bson.D{{Key: "id", Value: d.ID}},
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

// nowDate returns today's date as YYYY-MM-DD (UTC).
func nowDate() string {
	return time.Now().UTC().Format("2006-01-02")
}
