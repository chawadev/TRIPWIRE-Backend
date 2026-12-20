package tenants

import (
	"context"
	"errors"
	"time"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
)

// Collection is the MongoDB collection backing this domain.
const Collection = "tenants"

// Repository is the persistence layer for tenant/installation records.
type Repository struct {
	col *mongo.Collection
}

// NewRepository wires a repository to the database handle.
func NewRepository(db *mongo.Database) *Repository {
	return &Repository{col: db.Collection(Collection)}
}

// EnsureIndexes is a no-op: the tenants collection is keyed by _id (the
// cloudId), which MongoDB indexes uniquely and automatically.
func (r *Repository) EnsureIndexes(ctx context.Context) error {
	return nil
}

// Upsert registers or refreshes a tenant on first authenticated contact.
// It never downgrades an existing record's fields with empty values and
// never resurrects an uninstalled tenant — lifecycle transitions go through
// MarkUninstalled/SetStatus explicitly.
func (r *Repository) Upsert(ctx context.Context, t *Tenant) error {
	now := time.Now().UTC()
	existing, err := r.FindByID(ctx, t.ID)
	if err != nil {
		return err
	}
	if existing == nil {
		t.Status = StatusActive
		t.CreatedAt = now
		t.UpdatedAt = now
		t.LastSeenAt = now
		if _, err = r.col.InsertOne(ctx, t); err != nil {
			// Two concurrent first-requests can both see "no tenant" and race
			// the insert — the loser gets E11000. Fall through to the update
			// path instead of failing the request.
			if !mongo.IsDuplicateKeyError(err) {
				return err
			}
		} else {
			return nil
		}
	}

	set := bson.D{
		{Key: "lastSeenAt", Value: now},
		{Key: "updatedAt", Value: now},
	}
	if t.InstallationID != "" {
		set = append(set, bson.E{Key: "installationId", Value: t.InstallationID})
	}
	if t.SiteURL != "" {
		set = append(set, bson.E{Key: "siteUrl", Value: t.SiteURL})
	}
	if t.SiteName != "" {
		set = append(set, bson.E{Key: "siteName", Value: t.SiteName})
	}
	_, err = r.col.UpdateOne(ctx,
		bson.D{{Key: "_id", Value: t.ID}},
		bson.D{{Key: "$set", Value: set}},
	)
	return err
}

// FindByID returns one tenant, or nil when absent.
func (r *Repository) FindByID(ctx context.Context, id string) (*Tenant, error) {
	var t Tenant
	err := r.col.FindOne(ctx, bson.D{{Key: "_id", Value: id}}).Decode(&t)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &t, nil
}

// SetProjectKey records the Jira project the tenant chose for discovery.
func (r *Repository) SetProjectKey(ctx context.Context, tenantID, projectKey string) error {
	_, err := r.col.UpdateOne(ctx,
		bson.D{{Key: "_id", Value: tenantID}},
		bson.D{{Key: "$set", Value: bson.D{
			{Key: "projectKey", Value: projectKey},
			{Key: "updatedAt", Value: time.Now().UTC()},
		}}},
	)
	return err
}

// MarkUninstalled records that the Forge app was removed from the site.
// Tenant data is retained (recoverable if reinstalled) but the tenant can no
// longer authenticate — see middleware.Resolve.
func (r *Repository) MarkUninstalled(ctx context.Context, tenantID string) error {
	_, err := r.col.UpdateOne(ctx,
		bson.D{{Key: "_id", Value: tenantID}},
		bson.D{{Key: "$set", Value: bson.D{
			{Key: "status", Value: StatusUninstalled},
			{Key: "updatedAt", Value: time.Now().UTC()},
		}}},
	)
	return err
}

// SetNotifyPrefs records where tripwire alert emails go and whether
// resolution notifications are enabled.
func (r *Repository) SetNotifyPrefs(ctx context.Context, tenantID, email string, notifyResolved bool) error {
	_, err := r.col.UpdateOne(ctx,
		bson.D{{Key: "_id", Value: tenantID}},
		bson.D{{Key: "$set", Value: bson.D{
			{Key: "notifyEmail", Value: email},
			{Key: "notifyResolved", Value: notifyResolved},
			{Key: "updatedAt", Value: time.Now().UTC()},
		}}},
	)
	return err
}
