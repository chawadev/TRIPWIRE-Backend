package main

import (
	"context"
	"fmt"
	"os"
	"time"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

func main() {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	client, _ := mongo.Connect(ctx, options.Client().ApplyURI(os.Getenv("MONGODB_URI")))
	defer client.Disconnect(ctx)
	db := client.Database(os.Getenv("MONGODB_DATABASE"))
	cur, _ := db.Collection("tenants").Find(ctx, bson.M{})
	var ts []bson.M
	cur.All(ctx, &ts)
	for _, t := range ts {
		fmt.Printf("siteUrl=%v siteName=%v status=%v\n", t["siteUrl"], t["siteName"], t["status"])
	}
}
