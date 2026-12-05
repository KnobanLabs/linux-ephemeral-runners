package main

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeClock moves only when a test moves it, firing due timers in order.
type fakeClock struct {
	mu     sync.Mutex
	now    time.Time
	timers []*fakeTimer
}

type fakeTimer struct {
	at      time.Time
	f       func()
	stopped bool
}

func newFakeClock() *fakeClock { return &fakeClock{now: time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC)} }

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) AfterFunc(d time.Duration, f func()) func() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	t := &fakeTimer{at: c.now.Add(d), f: f}
	c.timers = append(c.timers, t)
	return func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		was := !t.stopped
		t.stopped = true
		return was
	}
}

// step fires the next timer due by until, moving the clock to it, and
// reports whether there was one.
func (c *fakeClock) step(until time.Time) bool {
	c.mu.Lock()
	c.timers = slices.DeleteFunc(c.timers, func(t *fakeTimer) bool { return t.stopped })
	if len(c.timers) == 0 {
		c.mu.Unlock()
		return false
	}
	next := slices.MinFunc(c.timers, func(a, b *fakeTimer) int { return a.at.Compare(b.at) })
	if next.at.After(until) {
		c.mu.Unlock()
		return false
	}
	if next.at.After(c.now) {
		c.now = next.at
	}
	next.stopped = true
	c.mu.Unlock()
	next.f()
	return true
}

// Advance moves the clock by d, firing every timer due on the way.
func (c *fakeClock) Advance(d time.Duration) {
	until := c.Now().Add(d)
	for c.step(until) {
	}
	c.mu.Lock()
	c.now = until
	c.mu.Unlock()
}

func testHost(t *testing.T, budget HostBudget, holdAfter time.Duration) (*Host, *fakeClock, *syncBuffer) {
	t.Helper()
	clk := newFakeClock()
	logs := &syncBuffer{}
	return newHost(budget, holdAfter, slog.New(slog.NewTextHandler(logs, nil)), clk), clk, logs
}

func granted(r *hostRequest) bool {
	select {
	case <-r.done:
		return r.lease != nil
	default:
		return false
	}
}

func lease(t *testing.T, r *hostRequest) *Lease {
	t.Helper()
	if !granted(r) {
		t.Fatalf("request for %s not granted", r.pool)
	}
	return r.lease
}

var (
	small = Demand{MemoryMB: 4096, CPU: 2}
	large = Demand{MemoryMB: 16384, CPU: 4}
)

func TestHostSmallPassesBig(t *testing.T) {
	h, clk, _ := testHost(t, HostBudget{MemoryMB: 24576, VCPUs: 16}, 10*time.Minute)
	running := h.Request("large", large)
	big := h.Request("large", large)
	if granted(big) {
		t.Fatal("a second large VM doesn't fit")
	}
	// 8 GB is free: the small VM starts although the big one came first.
	clk.Advance(time.Minute)
	s1 := h.Request("small", small)
	s2 := h.Request("small", small)
	if !granted(s1) || !granted(s2) {
		t.Fatal("small VMs that fit waited behind a big one")
	}
	if granted(big) {
		t.Fatal("big VM granted without room")
	}
	h.Release(lease(t, running))
	h.Release(lease(t, s1))
	if !granted(big) {
		t.Fatal("big VM not granted once it fit")
	}
}

func TestHostHold(t *testing.T) {
	h, clk, logs := testHost(t, HostBudget{MemoryMB: 24576, VCPUs: 16}, 10*time.Minute)
	running := h.Request("large", large)
	big := h.Request("large", large)
	clk.Advance(9 * time.Minute)
	if s := h.Request("small", small); !granted(s) {
		t.Fatal("before hold_after, a small VM that fits starts")
	}
	clk.Advance(time.Minute)
	if !strings.Contains(logs.String(), "Holding for large since 2026-01-05T00:10:00Z") {
		t.Fatalf("no hold logged at hold_after:\n%s", logs.String())
	}
	// 4 GB is free, enough for a small VM, but the host is held.
	held := h.Request("small", small)
	if granted(held) {
		t.Fatal("a VM started while another request held the host")
	}
	if got := h.Extra("small", small); got != 0 {
		t.Fatalf("Extra for another pool during a hold = %d, want 0 (its next job is already waiting)", got)
	}
	if got := h.Extra("medium", Demand{MemoryMB: 2048, CPU: 1}); got != 1 {
		t.Fatalf("Extra for an idle pool during a hold = %d, want 1 (one job in hand)", got)
	}
	clk.Advance(5 * time.Minute)
	h.Release(lease(t, running))
	if !granted(big) {
		t.Fatal("the held VM didn't start once it fit")
	}
	if !granted(held) {
		t.Fatal("the hold didn't release the VMs behind it")
	}
	if !strings.Contains(logs.String(), `msg="Hold released after 5m0s" pool=large started=true`) {
		t.Fatalf("no release logged:\n%s", logs.String())
	}
}

func TestHostHoldOnlyTheOldest(t *testing.T) {
	h, clk, logs := testHost(t, HostBudget{MemoryMB: 16896, VCPUs: 16}, 10*time.Minute)
	running := h.Request("a", Demand{MemoryMB: 16896, CPU: 4})
	first := h.Request("a", Demand{MemoryMB: 16896, CPU: 4})
	clk.Advance(time.Minute)
	second := h.Request("b", Demand{MemoryMB: 16896, CPU: 4})
	clk.Advance(20 * time.Minute)
	if n := strings.Count(logs.String(), "Holding for"); n != 1 || !strings.Contains(logs.String(), "Holding for a ") {
		t.Fatalf("want one hold, for the oldest:\n%s", logs.String())
	}
	h.Release(lease(t, running))
	if !granted(first) || granted(second) {
		t.Fatal("the oldest overdue request must start first")
	}
	if !strings.Contains(logs.String(), "Holding for b ") {
		t.Fatalf("the next overdue request didn't take the hold:\n%s", logs.String())
	}
	h.Release(lease(t, first))
	if !granted(second) {
		t.Fatal("second never started")
	}
}

func TestHostNoHold(t *testing.T) {
	h, clk, logs := testHost(t, HostBudget{MemoryMB: 24576, VCPUs: 16}, 0)
	h.Request("large", large)
	big := h.Request("large", large)
	clk.Advance(24 * time.Hour)
	if s := h.Request("small", small); !granted(s) {
		t.Fatal(`hold_after = "0s" is pure greedy`)
	}
	if granted(big) || strings.Contains(logs.String(), "Holding") {
		t.Fatalf("held with hold_after 0:\n%s", logs.String())
	}
}

func TestHostCanceledWaiterReleasesHold(t *testing.T) {
	h, clk, logs := testHost(t, HostBudget{MemoryMB: 24576, VCPUs: 16}, 10*time.Minute)
	h.Request("large", large)
	ctx, cancel := context.WithCancel(context.Background())
	big := h.Request("large", large)
	clk.Advance(10 * time.Minute)
	waiting := h.Request("small", small)
	if granted(waiting) {
		t.Fatal("expected a hold")
	}
	cancel()
	if _, err := h.Wait(ctx, big); !errors.Is(err, context.Canceled) {
		t.Fatalf("Wait = %v", err)
	}
	if !granted(waiting) {
		t.Fatal("a canceled holder didn't release the hold")
	}
	if !strings.Contains(logs.String(), `msg="Hold released after 0s" pool=large started=false`) {
		t.Fatalf("no release logged:\n%s", logs.String())
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.waiting) != 0 {
		t.Fatal("canceled request left in queue")
	}
}

func TestHostWaitGrantedAsCanceled(t *testing.T) {
	h, _, _ := testHost(t, HostBudget{MemoryMB: 4096, VCPUs: 2}, 0)
	r := h.Request("small", small)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	// Wait may see either; either way the capacity mustn't leak.
	if l, err := h.Wait(ctx, r); err == nil {
		h.Release(l)
	}
	if again := h.Request("small", small); !granted(again) {
		t.Fatal("a lease granted as its wait was canceled leaked")
	}
}

func TestHostWaitBlocks(t *testing.T) {
	h := NewHost(HostBudget{MemoryMB: 4096, VCPUs: 2}, time.Minute, slog.New(slog.DiscardHandler))
	first, err := h.Acquire(context.Background(), "small", small)
	if err != nil {
		t.Fatal(err)
	}
	got := make(chan *Lease)
	go func() {
		l, _ := h.Acquire(context.Background(), "small", small)
		got <- l
	}()
	select {
	case <-got:
		t.Fatal("second VM started without room")
	case <-time.After(20 * time.Millisecond):
	}
	h.Release(first)
	if l := <-got; l == nil {
		t.Fatal("second VM never started")
	}
}

func TestHostExtra(t *testing.T) {
	h, _, _ := testHost(t, HostBudget{MemoryMB: 40960, VCPUs: 16}, 10*time.Minute)
	if got := h.Extra("small", small); got != 8 {
		t.Fatalf("empty host: Extra = %d, want the 8 that fit by vCPU", got)
	}
	h.Request("large", large)
	h.Request("large", large)
	// 8 GB and 8 vCPUs left: 2 small fit, no large.
	if got := h.Extra("small", small); got != 2 {
		t.Fatalf("Extra(small) = %d, want 2", got)
	}
	if got := h.Extra("large", large); got != 1 {
		t.Fatalf("Extra(large) with nothing waiting = %d, want 1 job in hand", got)
	}
	h.Request("large", large)
	if got := h.Extra("large", large); got != 0 {
		t.Fatalf("Extra(large) with one waiting = %d, want 0", got)
	}
}

func TestInHandExtra(t *testing.T) {
	for _, c := range []struct{ startable, waiting, want int }{
		{3, 0, 3}, {1, 0, 1}, {0, 0, 1}, {0, 1, 0}, {0, 2, 0},
	} {
		if got := inHandExtra(c.startable, c.waiting); got != c.want {
			t.Errorf("inHandExtra(%d, %d) = %d, want %d", c.startable, c.waiting, got, c.want)
		}
	}
}

func TestHostOverheadCounted(t *testing.T) {
	cfg := HostConfig{VMOverheadMB: 512}
	need := cfg.Demand(Pool{CPU: 4, MemoryMB: 16384}, 0)
	if need.MemoryMB != 16896 {
		t.Fatalf("Demand = %+v, want memory_mb + vm_overhead_mb", need)
	}
	// 3 × 16384 fits 50,000 MB without the overhead, but not with it.
	h, _, _ := testHost(t, HostBudget{MemoryMB: 50000, VCPUs: 48}, 0)
	for range 2 {
		if r := h.Request("large", need); !granted(r) {
			t.Fatal("two VMs fit")
		}
	}
	if r := h.Request("large", need); granted(r) {
		t.Fatal("a third VM overbooked memory once overhead is counted")
	}
}

// Each budget the host counts, at grant time: a request that can't fit an
// empty host is declined at once, never held, and others still start.
func TestHostDeclinesWhatNeverFits(t *testing.T) {
	budget := HostBudget{MemoryMB: 32768, VCPUs: 8, DiskBytes: 300e9}
	for name, need := range map[string]Demand{
		"memory": {MemoryMB: 32769, CPU: 1, DiskBytes: 1},
		"vcpu":   {MemoryMB: 1024, CPU: 9, DiskBytes: 1},
		"disk":   {MemoryMB: 1024, CPU: 1, DiskBytes: 300e9 + 1},
	} {
		t.Run(name, func(t *testing.T) {
			h, clk, logs := testHost(t, budget, time.Minute)
			r := h.Request("grown", need)
			select {
			case <-r.done:
			default:
				t.Fatal("not declined at once")
			}
			if _, err := h.Wait(context.Background(), r); !errors.Is(err, errNeverFits) {
				t.Fatalf("err = %v", err)
			}
			done, cancel := context.WithCancel(context.Background())
			cancel()
			if _, err := h.Wait(done, r); !errors.Is(err, errNeverFits) {
				t.Fatalf("err with ctx done = %v", err)
			}
			clk.Advance(time.Hour)
			if s := h.Request("small", Demand{MemoryMB: 1024, CPU: 1, DiskBytes: 1}); !granted(s) {
				t.Fatal("another pool stopped behind a request that can't fit")
			}
			if !strings.Contains(logs.String(), "Declined a VM that can't fit even an empty host") || strings.Contains(logs.String(), "Holding") {
				t.Fatalf("logs:\n%s", logs.String())
			}
			if h.FitsEmpty(need) {
				t.Fatal("FitsEmpty")
			}
		})
	}
}

func TestHostDiskBudget(t *testing.T) {
	disk := int64(120 << 30)
	h, _, _ := testHost(t, HostBudget{MemoryMB: 1 << 20, VCPUs: 1000, DiskBytes: 300e9}, 0)
	need := Demand{MemoryMB: 4096, CPU: 2, DiskBytes: disk}
	if got := h.Extra("small", need); got != 2 {
		t.Fatalf("Extra = %d, want the 2 the disk budget allows", got)
	}
	h.Request("small", need)
	h.Request("small", need)
	if r := h.Request("small", need); granted(r) {
		t.Fatal("disk budget exceeded")
	}
	// Without a disk budget, disk isn't counted.
	h, _, _ = testHost(t, HostBudget{MemoryMB: 1 << 20, VCPUs: 1000}, 0)
	for range 5 {
		if r := h.Request("small", need); !granted(r) {
			t.Fatal("disk counted without a disk budget")
		}
	}
}

func TestWatchWriterSplitNeedle(t *testing.T) {
	found := make(chan struct{})
	w := &watchWriter{w: discard{}, needle: []byte("Listening for Jobs"), found: found}
	w.Write([]byte("√ Connected to GitHub\nListening f"))
	w.Write([]byte("or Jobs\n"))
	select {
	case <-found:
	default:
		t.Fatal("needle split across writes was missed")
	}
}

type discard struct{}

func (discard) Write(p []byte) (int, error) { return len(p), nil }
