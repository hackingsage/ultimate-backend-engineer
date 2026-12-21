package main

import (
	"cmp"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"slices"
)

// ANCHOR: ring

// pointsPerShard is how often each shard is on the ring. With one point each, the largest of three shards gets eight
// times as much as the smallest. With 200, three to five shards all get within a tenth of a fair share.
const pointsPerShard = 200

// ring says which shard has a key. Imagine all hashes on a circle: a key belongs to the next point after it.
type ring struct {
	points []point // sorted by hash
}

type point struct {
	hash  uint64
	shard int
}

func newRing(shards, points int) *ring {
	r := &ring{}
	for s := range shards {
		for p := range points {
			// A shard's points don't depend on how many shards there are. So a new shard only adds points, and
			// a key either stays where it is or moves to the new shard.
			r.points = append(r.points, point{ringHash(fmt.Sprintf("shard %d point %d", s, p)), s})
		}
	}
	slices.SortFunc(r.points, func(a, b point) int { return cmp.Compare(a.hash, b.hash) })
	return r
}

func (r *ring) shard(key string) int {
	i, _ := slices.BinarySearchFunc(r.points, ringHash(key), func(p point, hash uint64) int {
		return cmp.Compare(p.hash, hash)
	})
	return r.points[i%len(r.points)].shard // after the last point comes the first one again
}

// ringHash must give the same result on every node and in every run. Go's hash/maphash doesn't, on purpose.
func ringHash(s string) uint64 {
	sum := sha256.Sum256([]byte(s))
	return binary.BigEndian.Uint64(sum[:8])
}

// ANCHOR_END: ring
