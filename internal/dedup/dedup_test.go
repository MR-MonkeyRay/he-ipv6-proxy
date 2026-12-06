package dedup

import (
	"context"
	"sync"
	"testing"
	"time"
)

// clock returns a thread-safe controllable now function and an advance helper.
func clock(start time.Time) (func() time.Time, func(time.Duration)) {
	var mu sync.Mutex
	cur := start
	now := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return cur
	}
	adv := func(d time.Duration) {
		mu.Lock()
		cur = cur.Add(d)
		mu.Unlock()
	}
	return now, adv
}

func TestReserveRejectsUntilTTLExpires(t *testing.T) {
	now, advance := clock(time.Unix(0, 0))
	s := New(24 * time.Hour)
	s.SetClock(now)

	if !s.Reserve(42) {
		t.Fatal("first Reserve(42) = false, want true")
	}
	if s.Reserve(42) {
		t.Fatal("second Reserve(42) = true, want false within ttl")
	}
	advance(23 * time.Hour)
	if s.Reserve(42) {
		t.Fatal("Reserve(42) = true at 23h, want false")
	}
	advance(1 * time.Hour)
	if !s.Reserve(42) {
		t.Fatal("Reserve(42) = false at 24h, want true after ttl elapsed")
	}
	if !s.Reserve(7) {
		t.Fatal("unrelated suffix should be free")
	}
}

func TestSweepDropsExpired(t *testing.T) {
	now, advance := clock(time.Unix(0, 0))
	s := New(time.Hour)
	s.SetClock(now)

	s.Reserve(1)
	advance(30 * time.Minute)
	s.Reserve(2)
	advance(45 * time.Minute) // t=75m: suffix 1 expired, suffix 2 not

	if got := s.sweep(now()); got != 1 {
		t.Fatalf("sweep removed %d entries, want 1", got)
	}
	if s.Len() != 1 {
		t.Fatalf("Len() = %d, want 1", s.Len())
	}
	if s.Reserve(2) {
		t.Error("live suffix 2 was swept")
	}
	if !s.Reserve(1) {
		t.Error("expired suffix 1 remained blocked after sweep")
	}
}

func TestBoundedSetEvictsOldestWhenFull(t *testing.T) {
	now, _ := clock(time.Unix(1000, 0))
	s := NewBounded(24*time.Hour, 3)
	s.SetClock(now)

	for _, k := range []uint64{10, 20, 30} {
		if !s.Reserve(k) {
			t.Fatalf("Reserve(%d) failed", k)
		}
	}
	if got := s.Len(); got != 3 {
		t.Fatalf("Len() = %d, want 3", got)
	}

	// Inserting a 4th key must evict the oldest key (10) while keeping 20 and 30.
	if !s.Reserve(40) {
		t.Fatal("Reserve(40) failed")
	}
	if got := s.Len(); got != 3 {
		t.Fatalf("Len() after eviction = %d, want capped at 3", got)
	}
	if s.Reserve(20) || s.Reserve(30) || s.Reserve(40) {
		t.Fatal("newer keys should still be reserved")
	}
	if !s.Reserve(10) {
		t.Fatal("oldest key 10 should have been evicted to free capacity")
	}
}

func TestSweepCompactsShrunkShardMaps(t *testing.T) {
	now, advance := clock(time.Unix(2000, 0))
	s := NewBounded(time.Minute, 2048) // single shard with >1024 entries
	s.SetClock(now)

	for i := uint64(1); i <= 1500; i++ {
		if !s.Reserve(i) {
			t.Fatalf("Reserve(%d) failed", i)
		}
	}
	advance(2 * time.Minute)
	if removed := s.sweep(now()); removed != 1500 {
		t.Fatalf("sweep removed %d, want 1500", removed)
	}
	if s.Len() != 0 {
		t.Fatalf("Len() = %d, want 0", s.Len())
	}
}

// TestReserveIsExclusiveUnderConcurrency checks the mutual exclusion of
// Reserve: within the ttl window each key may be granted at most once, even
// when many goroutines race for it across 64 shards.
func TestReserveIsExclusiveUnderConcurrency(t *testing.T) {
	const keys, workers, rounds = 100, 8, 1000
	s := New(24 * time.Hour)

	var mu sync.Mutex
	grants := make(map[uint64]int, keys)
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(seed uint64) {
			defer wg.Done()
			for i := 0; i < rounds; i++ {
				k := (seed*rounds + uint64(i)) % keys
				if s.Reserve(k) {
					mu.Lock()
					grants[k]++
					mu.Unlock()
				}
			}
		}(uint64(w))
	}
	wg.Wait()

	total := 0
	for k, n := range grants {
		if n != 1 {
			t.Errorf("key %d granted %d times, want exactly 1", k, n)
		}
		total += n
	}
	if total != keys {
		t.Errorf("granted %d distinct keys, want %d", total, keys)
	}
}

func TestRunUsesConfiguredClockAndStopsOnContextCancel(t *testing.T) {
	// Start the fake clock far in the future so wall-clock time.Now() would NOT
	// expire the entry if Run accidentally ignored s.SetClock.
	future := time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC)
	now, advance := clock(future)
	s := New(time.Minute)
	s.SetClock(now)
	s.Reserve(9)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { s.Run(ctx, time.Millisecond); close(done) }()

	// Before advancing the fake clock, Run ticks must keep suffix 9 alive.
	time.Sleep(5 * time.Millisecond)
	if s.Len() != 1 {
		t.Fatalf("Run prematurely swept live entry using wall clock; Len() = %d", s.Len())
	}

	advance(2 * time.Minute)
	deadline := time.After(2 * time.Second)
	for s.Len() > 0 {
		select {
		case <-deadline:
			t.Fatal("Run never swept the expired entry after clock advanced")
		case <-time.After(time.Millisecond):
		}
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not return after context cancel")
	}

	// Non-positive interval must return immediately instead of panicking.
	s.Run(ctx, 0)
	s.Run(ctx, -time.Second)
}
