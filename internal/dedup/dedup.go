// Package dedup tracks recently used source-address suffixes so that no source
// address is reused within a configurable window. State is in-memory by design:
// the data is explicitly non-critical and is allowed to reset on restart.
package dedup

import (
	"context"
	"sync"
	"sync/atomic"
	"time"
)

// DefaultMaxEntries bounds memory usage when callers construct a Set via New.
const DefaultMaxEntries = 1_000_000

const (
	numShards           = 64
	minEntriesForShards = numShards * 16
	mapShrinkPeakFloor  = 1024
)

type ringEntry struct {
	suffix uint64
	at     int64
}

type shard struct {
	mu     sync.Mutex
	seen   map[uint64]int64
	ring   []ringEntry
	head   int
	count  int
	maxCap int
	peak   int
}

// Set records the last use time of each 64-bit interface-identifier suffix
// across bounded, sharded maps.
type Set struct {
	shards []*shard
	mask   uint64
	ttlNs  int64
	nowFn  atomic.Value // func() time.Time
}

type clockFunc func() time.Time

// New returns an empty Set with DefaultMaxEntries capacity that refuses to
// re-issue a suffix until ttl has elapsed since it was last reserved.
func New(ttl time.Duration) *Set {
	return NewBounded(ttl, DefaultMaxEntries)
}

// NewBounded returns an empty Set capped at maxEntries total live suffixes.
// When full, the oldest reservations are evicted in FIFO order.
func NewBounded(ttl time.Duration, maxEntries int) *Set {
	if maxEntries <= 0 {
		maxEntries = DefaultMaxEntries
	}
	shardCount := 1
	perShard := maxEntries
	if maxEntries >= minEntriesForShards {
		shardCount = numShards
		perShard = (maxEntries + numShards - 1) / numShards
	}
	shards := make([]*shard, shardCount)
	for i := range shards {
		shards[i] = &shard{
			seen:   make(map[uint64]int64),
			maxCap: perShard,
		}
	}
	s := &Set{
		shards: shards,
		mask:   uint64(shardCount - 1),
		ttlNs:  int64(ttl),
	}
	s.SetClock(time.Now)
	return s
}

// SetClock overrides the time source used by Reserve and Run (intended for tests).
func (s *Set) SetClock(fn func() time.Time) {
	s.nowFn.Store(clockFunc(fn))
}

func (s *Set) nowNano() int64 {
	fn, _ := s.nowFn.Load().(clockFunc)
	if fn == nil {
		return time.Now().UnixNano()
	}
	return fn().UnixNano()
}

func (s *Set) shardFor(suffix uint64) *shard {
	if s.mask == 0 {
		return s.shards[0]
	}
	// Mix high and low bits so sequential keys in tests spread across shards.
	h := suffix ^ (suffix >> 32)
	h *= 0x9e3779b97f4a7c15
	return s.shards[(h>>58)&s.mask]
}

// Reserve records suffix as used and reports whether it was still free. It
// returns false when suffix was reserved within the last ttl.
func (s *Set) Reserve(suffix uint64) bool {
	if s.ttlNs <= 0 {
		return true
	}
	now := s.nowNano()
	sh := s.shardFor(suffix)

	sh.mu.Lock()
	defer sh.mu.Unlock()

	if at, ok := sh.seen[suffix]; ok && now-at < s.ttlNs {
		return false
	}

	sh.evictExpiredFront(now, s.ttlNs)
	for len(sh.seen) >= sh.maxCap && sh.count > 0 {
		front := sh.popFront()
		if cur, ok := sh.seen[front.suffix]; ok && cur == front.at {
			delete(sh.seen, front.suffix)
		}
	}

	sh.seen[suffix] = now
	if len(sh.seen) > sh.peak {
		sh.peak = len(sh.seen)
	}
	sh.pushBack(ringEntry{suffix: suffix, at: now})
	return true
}

// Len returns the current number of tracked suffixes across all shards.
func (s *Set) Len() int {
	total := 0
	for _, sh := range s.shards {
		sh.mu.Lock()
		total += len(sh.seen)
		sh.mu.Unlock()
	}
	return total
}

// sweep drops every suffix whose reservation has expired across all shards,
// locking one shard at a time and compacting shrunk maps so Go's runtime can
// release historical bucket arrays.
func (s *Set) sweep(now time.Time) int {
	if s.ttlNs <= 0 {
		return 0
	}
	nowNs := now.UnixNano()
	removed := 0
	for _, sh := range s.shards {
		sh.mu.Lock()
		for suffix, at := range sh.seen {
			if nowNs-at >= s.ttlNs {
				delete(sh.seen, suffix)
				removed++
			}
		}
		sh.evictExpiredFront(nowNs, s.ttlNs)
		if sh.peak >= mapShrinkPeakFloor && len(sh.seen)*4 < sh.peak {
			fresh := make(map[uint64]int64, len(sh.seen))
			for k, v := range sh.seen {
				fresh[k] = v
			}
			sh.seen = fresh
			sh.peak = len(sh.seen)
		}
		sh.mu.Unlock()
	}
	return removed
}

// Run sweeps expired entries every interval until ctx is done. It returns when
// ctx is cancelled or immediately when interval is non-positive.
func (s *Set) Run(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		return
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			fn, _ := s.nowFn.Load().(clockFunc)
			now := time.Now()
			if fn != nil {
				now = fn()
			}
			s.sweep(now)
		}
	}
}

func (sh *shard) evictExpiredFront(nowNs, ttlNs int64) {
	for sh.count > 0 {
		front := sh.ring[sh.head]
		if nowNs-front.at < ttlNs {
			break
		}
		sh.popFront()
		if cur, ok := sh.seen[front.suffix]; ok && cur == front.at {
			delete(sh.seen, front.suffix)
		}
	}
}

func (sh *shard) popFront() ringEntry {
	e := sh.ring[sh.head]
	sh.ring[sh.head] = ringEntry{}
	sh.head++
	if sh.head == len(sh.ring) {
		sh.head = 0
	}
	sh.count--
	if sh.count == 0 {
		sh.head = 0
	}
	return e
}

func (sh *shard) pushBack(e ringEntry) {
	if sh.count == len(sh.ring) {
		sh.growOrCompactRing()
	}
	idx := sh.head + sh.count
	if idx >= len(sh.ring) {
		idx -= len(sh.ring)
	}
	sh.ring[idx] = e
	sh.count++
}

func (sh *shard) growOrCompactRing() {
	// Drop stale ring entries that were superseded by later reservations before
	// growing the backing slice.
	maxRing := sh.maxCap * 2
	if maxRing < 16 {
		maxRing = 16
	}
	nextCap := len(sh.ring) * 2
	if nextCap < 16 {
		nextCap = 16
	}
	if nextCap > maxRing {
		nextCap = maxRing
	}
	next := make([]ringEntry, nextCap)
	kept := 0
	for i := 0; i < sh.count; i++ {
		idx := sh.head + i
		if idx >= len(sh.ring) {
			idx -= len(sh.ring)
		}
		item := sh.ring[idx]
		if cur, ok := sh.seen[item.suffix]; ok && cur == item.at {
			if kept < nextCap {
				next[kept] = item
				kept++
			}
		}
	}
	sh.ring = next
	sh.head = 0
	sh.count = kept
}
