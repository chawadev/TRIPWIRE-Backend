// Package database owns the MongoDB connection lifecycle.
package database

import (
	"context"
	"fmt"
	"time"

	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
	"go.mongodb.org/mongo-driver/mongo/readpref"

	"tripwireserver/internal/util"
)

const (
	// connectTimeout bounds how long Connect may block.
	connectTimeout = 10 * time.Second
	// pingTimeout bounds the post-connect health check.
	pingTimeout = 5 * time.Second
)

// Connect establishes a MongoDB connection, verifies it with a ping, and
// returns the client plus a handle to the configured database.
//
// The caller is responsible for calling client.Disconnect on shutdown.
func Connect(ctx context.Context, uri, dbName string) (*mongo.Client, *mongo.Database, error) {
	connectCtx, cancel := context.WithTimeout(ctx, connectTimeout)
	defer cancel()

	client, err := mongo.Connect(connectCtx, options.Client().ApplyURI(uri))
	if err != nil {
		return nil, nil, fmt.Errorf("mongo connect: %w", err)
	}

	// Verify the connection is actually usable before we accept traffic.
	pingCtx, pingCancel := context.WithTimeout(ctx, pingTimeout)
	defer pingCancel()
	if err := client.Ping(pingCtx, readpref.Primary()); err != nil {
		_ = client.Disconnect(ctx)
		return nil, nil, fmt.Errorf("mongo ping: %w", err)
	}

	db := client.Database(dbName)
	util.Info("connected to mongodb", "database", dbName)
	return client, db, nil
}
