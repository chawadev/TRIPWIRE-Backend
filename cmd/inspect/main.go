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
	client, err := mongo.Connect(ctx, options.Client().ApplyURI(os.Getenv("MONGODB_URI")))
	if err != nil { panic(err) }
	defer client.Disconnect(ctx)
	db := client.Database(os.Getenv("MONGODB_DATABASE"))

	cur, _ := db.Collection("tenants").Find(ctx, bson.M{})
	var ts []bson.M
	cur.All(ctx, &ts)
	for _, t := range ts {
		fmt.Printf("tenant notifyEmail=%v notifyResolved=%v\n", t["notifyEmail"], t["notifyResolved"])
	}

	cur2, _ := db.Collection("notification_jobs").Find(ctx, bson.M{}, options.Find().SetSort(bson.M{"createdAt": -1}).SetLimit(10))
	var jobs []bson.M
	cur2.All(ctx, &jobs)
	fmt.Printf("\nnotification_jobs: %d\n", len(jobs))
	for _, j := range jobs {
		fmt.Printf("  status=%v attempts=%v type=%v to=%v err=%v hist=%v\n",
			j["status"], j["attempts"], j["notificationType"], j["recipient"], j["lastError"], j["attemptHistory"])
	}

	// NEX-12 decision + findings
	cur3, _ := db.Collection("decisions").Find(ctx, bson.M{"reference": "NEX-12"})
	var ds []bson.M
	cur3.All(ctx, &ds)
	for _, d := range ds {
		fmt.Printf("\nNEX-12 whatDecided=%q\n", d["whatDecided"])
		if a, ok := d["assumptions"].(bson.A); ok {
			for _, x := range a {
				xm, _ := x.(bson.M)
				fmt.Printf("  assumption: %q\n", xm["statement"])
			}
		}
		if tw, ok := d["tripwires"].(bson.A); ok { fmt.Printf("  tripwires: %d\n", len(tw)) }
		if f, ok := d["findings"].(bson.A); ok {
			for _, x := range f {
				xm, _ := x.(bson.M)
				fmt.Printf("  finding: %q sev=%v status=%v\n", xm["title"], xm["severity"], xm["status"])
			}
		}
	}
	// all findings across decisions
	cur4, _ := db.Collection("decisions").Find(ctx, bson.M{"findings.0": bson.M{"$exists": true}})
	var all []bson.M
	cur4.All(ctx, &all)
	for _, d := range all {
		if f, ok := d["findings"].(bson.A); ok {
			for _, x := range f {
				xm, _ := x.(bson.M)
				fmt.Printf("FINDING dec=%v title=%q sev=%v status=%v tripwire=%v\n", d["reference"], xm["title"], xm["severity"], xm["status"], xm["tripwireId"])
			}
		}
	}
}
