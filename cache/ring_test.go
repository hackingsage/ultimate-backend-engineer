package main

import (
	"fmt"
	"slices"
	"testing"
)

const ringKeys = 50_000

func ringKey(i int) string { return fmt.Sprintf("user:%d", i) }

// ringShares returns the smallest and the largest shard, where 1 is a fair share.
func ringShares(shards, points int) (smallest, largest float64) {
	r := newRing(shards, points)
	count := make([]float64, shards)
	for i := range ringKeys {
		count[r.shard(ringKey(i))]++
	}
	fair := float64(ringKeys) / float64(shards)
	return slices.Min(count) / fair, slices.Max(count) / fair
}

func TestRingShares(t *testing.T) {
	for _, points := range []int{1, 10, 100, 200} {
		for _, shards := range []int{3, 4, 5} {
			smallest, largest := ringShares(shards, points)
			t.Logf("%3d points, %d shards: from %.2f to %.2f of a fair share", points, shards, smallest, largest)
			if points == pointsPerShard && (smallest < 0.9 || largest > 1.1) {
				t.Errorf("%d shards: shares from %.2f to %.2f", shards, smallest, largest)
			}
		}
	}
}

// ANCHOR: moved

func TestFourthShardMovesFewKeys(t *testing.T) {
	three, four := newRing(3, pointsPerShard), newRing(4, pointsPerShard)
	ring, modulo := 0, 0
	for i := range ringKeys {
		key := ringKey(i)
		if from, to := three.shard(key), four.shard(key); from != to {
			ring++
			if to != 3 {
				t.Fatalf("%s moved from shard %d to %d, and neither is new", key, from, to)
			}
		}
		if hash := ringHash(key); hash%3 != hash%4 {
			modulo++
		}
	}
	t.Logf("from 3 to 4 shards: the ring moves %.1f%% of the keys, hash %% n moves %.1f%%",
		100*float64(ring)/ringKeys, 100*float64(modulo)/ringKeys)
	if ring < ringKeys/5 || ring > ringKeys*3/10 {
		t.Errorf("the ring moved %d of %d keys, want about a quarter", ring, ringKeys)
	}
	if modulo < ringKeys*7/10 {
		t.Errorf("hash %% n moved only %d of %d keys", modulo, ringKeys)
	}
}

// ANCHOR_END: moved

// If these change, nodes with the old and the new program disagree about where a key is.
func TestRingIsTheSameEverywhere(t *testing.T) {
	r := newRing(3, pointsPerShard)
	var got []int
	for i := range 12 {
		got = append(got, r.shard(ringKey(i)))
	}
	if want := []int{1, 1, 2, 1, 1, 1, 0, 1, 0, 0, 1, 1}; !slices.Equal(got, want) {
		t.Errorf("shards %v, want %v", got, want)
	}
}
