package store

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"slices"
	"strings"

	"github.com/Zbot21/AGE/pkg/abi"
)

// HashVersion identifies the state-hash format recorded in every save file.
const HashVersion = "AGE_MERKLE16_V1"

const (
	emptyBucketDomain = "AGE_EMPTY_BUCKET_V1"
	nodeDomain        = "AGE_NODE_V1"
	eventsDomain      = "AGE_EVENTS_V1"

	numBuckets = 1 << 16
	fanout     = 16
)

// Digest is a SHA-256 hash.
type Digest [sha256.Size]byte

func (d Digest) String() string { return hex.EncodeToString(d[:]) }

// EventsHash hashes a step's ordered chronicle events.
func EventsHash(evs []abi.Event) Digest {
	return sha256.Sum256(abi.AppendEvents([]byte(eventsDomain), evs))
}

type leaf struct {
	key    string
	digest Digest
}

// WorldHasher maintains the 4-level 16-way Merkle tree over all state records.
// Updating K records rehashes at most K buckets and their ancestors.
type WorldHasher struct {
	buckets [numBuckets][]leaf
	level0  [numBuckets]Digest
	level1  [numBuckets / fanout]Digest
	level2  [numBuckets / fanout / fanout]Digest
	level3  [fanout]Digest
	buf     []byte
	touched []int
}

// NewWorldHasher returns the hasher of a world with no records at all.
func NewWorldHasher() *WorldHasher {
	h := &WorldHasher{}
	fill := func(level []Digest, d Digest) Digest {
		for i := range level {
			level[i] = d
		}
		b := []byte(nodeDomain)
		for range fanout {
			b = append(b, d[:]...)
		}
		return sha256.Sum256(b)
	}
	d := fill(h.level0[:], sha256.Sum256([]byte(emptyBucketDomain)))
	d = fill(h.level1[:], d)
	d = fill(h.level2[:], d)
	fill(h.level3[:], d)
	return h
}

func bucketIndex(key string) int {
	sum := sha256.Sum256([]byte(key))
	return int(binary.BigEndian.Uint32(sum[0:4]) & 0xFFFF)
}

// Update applies record changes and rehashes the affected paths.
func (h *WorldHasher) Update(changes []Change) {
	h.touched = h.touched[:0]
	for _, c := range changes {
		key := c.Key()
		b := bucketIndex(key)
		bucket := h.buckets[b]
		i, found := slices.BinarySearchFunc(bucket, key, func(l leaf, k string) int { return strings.Compare(l.key, k) })
		switch {
		case c.Rec == nil && !found:
			continue
		case c.Rec == nil:
			if h.buckets[b] = slices.Delete(bucket, i, i+1); len(bucket) == 1 {
				h.buckets[b] = nil // do not hoard one spare slot per bucket ever used
			}
		default:
			_, h.buf = EncodeRecord(h.buf[:0], c.Rec)
			d := Digest(sha256.Sum256(h.buf))
			if found {
				bucket[i].digest = d
			} else {
				h.buckets[b] = slices.Insert(bucket, i, leaf{key, d})
			}
		}
		h.touched = append(h.touched, b)
	}
	h.ascend(func(b int) { h.level0[b] = h.hashBucket(h.buckets[b]) })
	h.ascend(func(i int) { h.level1[i] = h.hashNode(h.level0[i*fanout:]) })
	h.ascend(func(i int) { h.level2[i] = h.hashNode(h.level1[i*fanout:]) })
	h.ascend(func(i int) { h.level3[i] = h.hashNode(h.level2[i*fanout:]) })
}

// ascend rehashes each distinct touched node, then replaces the touched list
// with the nodes' parents.
func (h *WorldHasher) ascend(rehash func(i int)) {
	slices.Sort(h.touched)
	h.touched = slices.Compact(h.touched)
	for n, i := range h.touched {
		rehash(i)
		h.touched[n] = i / fanout
	}
}

func (h *WorldHasher) hashBucket(leaves []leaf) Digest {
	if len(leaves) == 0 {
		return sha256.Sum256([]byte(emptyBucketDomain))
	}
	b := h.buf[:0]
	for i := range leaves {
		b = binary.BigEndian.AppendUint32(b, uint32(len(leaves[i].key)))
		b = append(b, leaves[i].key...)
		b = append(b, leaves[i].digest[:]...)
	}
	h.buf = b
	return sha256.Sum256(b)
}

func (h *WorldHasher) hashNode(children []Digest) Digest {
	b := append(h.buf[:0], nodeDomain...)
	for i := range fanout {
		b = append(b, children[i][:]...)
	}
	h.buf = b
	return sha256.Sum256(b)
}

// Root returns the state hash of the current records at the given game time.
func (h *WorldHasher) Root(time uint64) Digest {
	b := append(h.buf[:0], HashVersion...)
	b = binary.BigEndian.AppendUint64(b, time)
	for i := range h.level3 {
		b = append(b, h.level3[i][:]...)
	}
	h.buf = b
	return sha256.Sum256(b)
}

// HashWorld builds a hasher for g from scratch in O(world).
func HashWorld(g *WorldGraph) *WorldHasher {
	h := NewWorldHasher()
	h.Update(AllChanges(g))
	return h
}

// AllChanges lists every record of g as if newly created. It is O(world).
func AllChanges(g *WorldGraph) []Change {
	var changes []Change
	g.Records(func(rec any) { changes = append(changes, changeOf(rec)) })
	eng := g.Engine()
	return append(changes, changeOf(&eng))
}

func changeOf(rec any) Change {
	switch r := rec.(type) {
	case *abi.Entity:
		return Change{abi.TagEntity, r.ID, r}
	case *abi.Relation:
		return Change{abi.TagRelation, abi.RelationID(r.FromID, r.RelType, r.ToID), r}
	case *abi.ActorRecord:
		return Change{abi.TagActor, r.ActorID, r}
	case *abi.ScheduledEvent:
		return Change{abi.TagScheduledEvent, r.EventID, r}
	}
	return Change{abi.TagEngineState, "", rec}
}
