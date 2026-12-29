package store_test

import (
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/matchmaker/internal/regions"
	"github.com/otomo-live/otomo/services/matchmaker/internal/store"
)

// The region-aware claim (design/43 §3) on the real queue: each region's queue is the parties
// eligible there, and the claim names the region it filled.
func TestClaimForMatchChoosesTheRegion(t *testing.T) {
	q, _, ctx := newQueue(t)
	pool := "pool-" + newID()
	enqueue := func(latency map[string]int) store.Entry {
		time.Sleep(2 * time.Millisecond)
		e, _, err := q.Enqueue(ctx, store.EnqueueRequest{PartyID: newID(), PoolID: pool,
			Settings: map[string]string{"mode": "standard"}, PartySize: 1, RegionLatency: latency})
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
	// The oldest party is far from eu-west; two later ones are close to it.
	far := enqueue(map[string]int{"ap-southeast": 30, "eu-west": 190})
	euA := enqueue(map[string]int{"eu-west": 20, "us-east": 90})
	euB := enqueue(map[string]int{"eu-west": 35})
	policy := sizeOf(2)
	policy.Regions = regions.Policy{Default: "eu-west", Placeable: []string{"eu-west", "us-east", "ap-southeast"},
		WidenAfter: time.Hour, MaxLatency: 150}

	claim, err := q.DB.ClaimForMatch(ctx, laneOf(pool), policy, newID(), time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if claim.Region != "eu-west" || len(claim.Entries) != 2 || claim.Entries[0].EntryID != euA.EntryID || claim.Entries[1].EntryID != euB.EntryID {
		t.Fatalf("claim %s %+v", claim.Region, claim.Entries)
	}
	if claim.Entries[0].RegionLatency["eu-west"] != 20 {
		t.Fatalf("the entry's latency was not read back: %v", claim.Entries[0].RegionLatency)
	}
	// The far party alone fills nothing: its region has nobody else and it has not widened.
	if _, err := q.DB.ClaimForMatch(ctx, laneOf(pool), policy, newID(), time.Minute); err == nil {
		t.Fatal("a match was claimed for one party")
	}
	_ = far
}
