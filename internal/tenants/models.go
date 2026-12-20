// Package tenants owns installation identity: one Tenant per Atlassian Forge
// installation (keyed by cloudId). Every tenant-owned document carries the
// tenant id so queries can never cross installation boundaries.
package tenants

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.mongodb.org/mongo-driver/bson"
)

// Status values for a tenant record.
const (
	StatusActive      = "active"
	StatusUninstalled = "uninstalled"
)

// Tenant is one customer's Forge installation. ID is the Atlassian cloudId —
// stable, Atlassian-assigned, and the same value Forge puts in request
// context, so it is trustworthy when it arrives via the Forge-authenticated
// channel (never from raw frontend input).
type Tenant struct {
	ID             string `bson:"_id" json:"id"` // cloudId
	InstallationID string `bson:"installationId" json:"installationId"`
	SiteURL        string `bson:"siteUrl" json:"siteUrl"`
	SiteName       string `bson:"siteName" json:"siteName"`
	Status         string `bson:"status" json:"status"` // active | uninstalled
	// ProjectKey is the Jira project the tenant selected for discovery sync.
	ProjectKey string `bson:"projectKey" json:"projectKey"`
	// NotifyEmail is where tripwire alerts are sent ("" = no email).
	NotifyEmail string `bson:"notifyEmail,omitempty" json:"notifyEmail,omitempty"`
	// NotifyResolved controls whether resolution emails are sent.
	NotifyResolved bool      `bson:"notifyResolved" json:"notifyResolved"`
	CreatedAt      time.Time `bson:"createdAt" json:"createdAt"`
	UpdatedAt      time.Time `bson:"updatedAt" json:"updatedAt"`
	LastSeenAt     time.Time `bson:"lastSeenAt" json:"lastSeenAt"`
}

// contextKey is the private type used to stash the tenant id on requests.
type contextKey struct{}

// WithTenant returns a context carrying the tenant id. Repositories extract
// it via FromContext — this is what scopes every Mongo query.
func WithTenant(ctx context.Context, tenantID string) context.Context {
	return context.WithValue(ctx, contextKey{}, tenantID)
}

// FromContext returns the tenant id stored by the tenant middleware.
// Repositories must treat "" as an error — an unscoped query is a leak.
func FromContext(ctx context.Context) string {
	if v, ok := ctx.Value(contextKey{}).(string); ok {
		return v
	}
	return ""
}

// ErrMissingTenant is returned by repositories when a query runs without
// tenant context — it means the middleware was bypassed and the query would
// have been unscoped.
var ErrMissingTenant = errors.New("missing tenant context")

// Require returns the tenant id or ErrMissingTenant. Repositories call this
// at the top of every method.
func Require(ctx context.Context) (string, error) {
	id := FromContext(ctx)
	if id == "" {
		return "", ErrMissingTenant
	}
	return id, nil
}

// Filter returns the tenantId predicate every tenant-owned query must AND
// into its filter. Fails loudly rather than returning an unscoped query.
func Filter(ctx context.Context) (bson.D, error) {
	id, err := Require(ctx)
	if err != nil {
		return nil, err
	}
	return bson.D{{Key: "tenantId", Value: id}}, nil
}

// Scope merges the tenant predicate into an existing filter (e.g. an $or).
func Scope(ctx context.Context, extra bson.D) (bson.D, error) {
	tf, err := Filter(ctx)
	if err != nil {
		return nil, err
	}
	return append(tf, extra...), nil
}

// TenantID returns the tenant id for stamping documents on insert, or an
// error. Used by repositories before InsertOne/InsertMany.
func TenantID(ctx context.Context) (string, error) {
	id, err := Require(ctx)
	if err != nil {
		return "", fmt.Errorf("stamping tenant id: %w", err)
	}
	return id, nil
}
