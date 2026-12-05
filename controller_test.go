package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/actions/scaleset"
)

// A pool with labels registers them alone, so its name isn't one of them; a
// pool without labels registers its name. A scale set registered the old
// way, with the name added, differs and is brought into line at start.
func TestScaleSetLabels(t *testing.T) {
	label := func(names ...string) []scaleset.Label {
		out := make([]scaleset.Label, len(names))
		for i, n := range names {
			out[i] = scaleset.Label{Name: n}
		}
		return out
	}
	for _, c := range []struct {
		name     string
		pool     Pool
		want     []string
		existing []scaleset.Label // what GitHub holds
		update   bool
	}{
		{"no labels: the name", Pool{Name: "kvm-ubuntu-x64"}, []string{"kvm-ubuntu-x64"}, label("kvm-ubuntu-x64"), false},
		{"labels alone", Pool{Name: "acme-small-7c1e", Labels: []string{"acme-small"}}, []string{"acme-small"}, label("acme-small"), false},
		{"several labels", Pool{Name: "acme-large-7c1e", Labels: []string{"acme-large", "acme-default"}},
			[]string{"acme-default", "acme-large"}, label("acme-default", "acme-large"), false},
		{"the name listed as a label stays", Pool{Name: "acme-small-7c1e", Labels: []string{"acme-small-7c1e", "acme-small"}},
			[]string{"acme-small", "acme-small-7c1e"}, label("acme-small-7c1e", "acme-small"), false},
		{"registered with the name too: updated", Pool{Name: "acme-small-7c1e", Labels: []string{"acme-small"}},
			[]string{"acme-small"}, label("acme-small-7c1e", "acme-small"), true},
		{"labels changed: updated", Pool{Name: "acme-small-7c1e", Labels: []string{"acme-small"}},
			[]string{"acme-small"}, label("acme-tiny"), true},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := scaleSetLabels(c.pool)
			if names := labelNames(got); !slices.Equal(names, c.want) {
				t.Fatalf("labels = %v, want %v", names, c.want)
			}
			if update := !sameLabels(c.existing, got); update != c.update {
				t.Fatalf("update = %v, want %v", update, c.update)
			}
		})
	}
}

// Scaling down withdraws a waiting VM from the host at once, so the capacity
// sent next still holds the pool's one job in hand, and it keeps the oldest
// waiting VM, which may be holding the host.
func TestPoolScaleDownKeepsOldestWaiting(t *testing.T) {
	clk := newFakeClock()
	h := newHost(HostBudget{MemoryMB: 4608, VCPUs: 32}, 10*time.Minute, slog.New(slog.DiscardHandler), clk)
	blocker := h.Request("other", Demand{MemoryMB: 4608, CPU: 1})
	c, out, _ := testPool(t, h, Pool{Name: "small", CPU: 2, MemoryMB: 4096}, HostConfig{VMOverheadMB: 512})
	ctx := context.Background()
	c.HandleDesiredRunnerCount(ctx, 1)
	clk.Advance(time.Minute)
	// Over-assigned: a second job waits too.
	c.spawn(c.demand(ctx))
	h.mu.Lock()
	oldest := h.waiting[0]
	h.mu.Unlock()
	// Demand never dropped, so nothing waits out takeBackGrace: the
	// over-assigned VM goes at once, the newest first.
	if got, _ := c.HandleDesiredRunnerCount(ctx, 1); got != 1 {
		t.Fatalf("desired %d, want 1", got)
	}
	h.mu.Lock()
	waiting := append([]*hostRequest(nil), h.waiting...)
	h.mu.Unlock()
	if len(waiting) != 1 || waiting[0] != oldest {
		t.Fatalf("waiting = %v, want only the oldest request", waiting)
	}
	if out.last != 1 {
		t.Fatalf("capacity %d right after scaling down, want 1", out.last)
	}
	// Down to none: a drop, so the VM stays for takeBackGrace, then goes,
	// and the capacity is at once the one job in hand again.
	c.HandleDesiredRunnerCount(ctx, 0)
	if c.active() != 1 {
		t.Fatalf("active = %d within takeBackGrace of a drop, want 1", c.active())
	}
	clk.Advance(takeBackGrace)
	c.HandleDesiredRunnerCount(ctx, 0)
	if c.active() != 0 || out.last != 1 {
		t.Fatalf("active %d, capacity %d after takeBackGrace; want 0, 1", c.active(), out.last)
	}
	h.Release(blocker.lease)
}

// GitHub takes back a job whose runner hasn't come, then assigns it again
// about a second later, 5 and 10 minutes after first assigning it. The VM
// waiting for it keeps its place, so the hold still comes at hold_after from
// the first assignment, not from the last re-assignment.
func TestPoolTakeBackKeepsTheHold(t *testing.T) {
	clk := newFakeClock()
	logs := &syncBuffer{}
	h := newHost(HostBudget{MemoryMB: 4608, VCPUs: 32}, 10*time.Minute, slog.New(slog.NewTextHandler(logs, nil)), clk)
	h.Request("other", Demand{MemoryMB: 4608, CPU: 1}) // the host is full
	c, _, _ := testPool(t, h, Pool{Name: "small", CPU: 2, MemoryMB: 4096}, HostConfig{VMOverheadMB: 512})
	ctx := context.Background()
	c.HandleDesiredRunnerCount(ctx, 1) // the job in hand
	h.mu.Lock()
	first := h.waiting[0]
	h.mu.Unlock()
	for range 2 {
		clk.Advance(5 * time.Minute)
		c.HandleDesiredRunnerCount(ctx, 0) // taken back
		clk.Advance(time.Second)
		c.HandleDesiredRunnerCount(ctx, 1) // assigned again
	}
	h.mu.Lock()
	waiting := append([]*hostRequest(nil), h.waiting...)
	h.mu.Unlock()
	if len(waiting) != 1 || waiting[0] != first {
		t.Fatalf("waiting = %v, want the first request kept", waiting)
	}
	if !strings.Contains(logs.String(), "Holding for acme/small since 2026-01-05T00:10:00Z") {
		t.Fatalf("the hold didn't come at hold_after from the first assignment:\n%s", logs.String())
	}
	// The second take-back came after the hold began, and didn't end it.
	if strings.Contains(logs.String(), "Hold released") {
		t.Fatalf("a take-back released the hold:\n%s", logs.String())
	}
}

// Each drop in demand gets its own grace. One job really goes a minute before
// another's take-back: the first job's VM goes, and the second's keeps its
// place and its hold.
func TestPoolTakeBackAfterAnotherDrop(t *testing.T) {
	clk := newFakeClock()
	logs := &syncBuffer{}
	h := newHost(HostBudget{MemoryMB: 4608, VCPUs: 32}, 10*time.Minute, slog.New(slog.NewTextHandler(logs, nil)), clk)
	h.Request("other", Demand{MemoryMB: 4608, CPU: 1}) // the host is full
	c, _, _ := testPool(t, h, Pool{Name: "small", CPU: 2, MemoryMB: 4096}, HostConfig{VMOverheadMB: 512})
	ctx := context.Background()
	start := clk.Now()
	c.HandleDesiredRunnerCount(ctx, 1) // job A in hand
	h.mu.Lock()
	a := h.waiting[0]
	h.mu.Unlock()
	clk.Advance(time.Minute)
	c.spawn(c.demand(ctx)) // job B, over-assigned
	c.HandleDesiredRunnerCount(ctx, 2)
	clk.Advance(start.Add(8*time.Minute + 55*time.Second).Sub(clk.Now()))
	c.HandleDesiredRunnerCount(ctx, 1) // B really goes
	clk.Advance(50 * time.Second)
	c.HandleDesiredRunnerCount(ctx, 1) // an idle poll, inside B's grace
	clk.Advance(start.Add(10 * time.Minute).Sub(clk.Now()))
	c.HandleDesiredRunnerCount(ctx, 0) // A taken back, past B's grace
	clk.Advance(time.Second)
	c.HandleDesiredRunnerCount(ctx, 1) // A assigned again
	h.mu.Lock()
	waiting := append([]*hostRequest(nil), h.waiting...)
	h.mu.Unlock()
	if len(waiting) != 1 || waiting[0] != a {
		t.Fatalf("waiting = %v, want A's request alone", waiting)
	}
	if !strings.Contains(logs.String(), "Holding for acme/small since 2026-01-05T00:10:00Z") || strings.Contains(logs.String(), "Hold released") {
		t.Fatalf("A's hold didn't come at 10 minutes and last:\n%s", logs.String())
	}
}

// A job that really goes, taken back and not assigned again, lets its VM go
// once takeBackGrace has passed; a job that comes after starts afresh.
func TestPoolTakeBackPastGrace(t *testing.T) {
	clk := newFakeClock()
	h := newHost(HostBudget{MemoryMB: 4608, VCPUs: 32}, 10*time.Minute, slog.New(slog.DiscardHandler), clk)
	h.Request("other", Demand{MemoryMB: 4608, CPU: 1})
	c, _, _ := testPool(t, h, Pool{Name: "small", CPU: 2, MemoryMB: 4096}, HostConfig{VMOverheadMB: 512})
	ctx := context.Background()
	c.HandleDesiredRunnerCount(ctx, 1)
	c.HandleDesiredRunnerCount(ctx, 0)
	clk.Advance(takeBackGrace - time.Second)
	c.HandleDesiredRunnerCount(ctx, 0)
	if c.active() != 1 {
		t.Fatalf("active = %d before takeBackGrace, want 1", c.active())
	}
	clk.Advance(time.Second)
	c.HandleDesiredRunnerCount(ctx, 0)
	h.mu.Lock()
	n := len(h.waiting)
	h.mu.Unlock()
	if c.active() != 0 || n != 0 {
		t.Fatalf("active %d, waiting %d after takeBackGrace; want 0, 0", c.active(), n)
	}
	clk.Advance(5 * time.Minute)
	c.HandleDesiredRunnerCount(ctx, 1)
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.waiting) != 1 || !h.waiting[0].since.Equal(clk.Now()) {
		t.Fatal("a job that comes later doesn't start a fresh wait")
	}
}

// A pool whose VM stops fitting an empty host, a rebuild having grown its
// image past the disk budget, lets its waiting VMs go at once: no job can
// come back for them.
func TestPoolThatStopsFittingKeepsNothing(t *testing.T) {
	dir := t.TempDir()
	img := filepath.Join(dir, "qemu-img")
	size := filepath.Join(dir, "size")
	if err := os.WriteFile(img, []byte("#!/bin/sh\nprintf '{\"virtual-size\": %s}' \"$(cat "+size+")\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(size, []byte(fmt.Sprint(int64(80)<<30)), 0o644)
	clk := newFakeClock()
	h := newHost(HostBudget{MemoryMB: 4608, VCPUs: 32, DiskBytes: 300e9}, 10*time.Minute, slog.New(slog.DiscardHandler), clk)
	h.Request("other", Demand{MemoryMB: 4608, CPU: 1, DiskBytes: 1}) // the host is full
	hostCfg := HostConfig{VMOverheadMB: 512, DiskBudgetGB: 300, ImageDiskGB: 80}
	c, _, _ := testPool(t, h, Pool{Name: "small", Image: "ubuntu-24.04", CPU: 2, MemoryMB: 4096}, hostCfg)
	c.qemu = &QEMU{ImgBin: img}
	ctx := context.Background()
	c.HandleDesiredRunnerCount(ctx, 1)
	if c.active() != 1 {
		t.Fatalf("active = %d, want the job in hand", c.active())
	}
	os.WriteFile(size, []byte(fmt.Sprint(int64(400)<<30)), 0o644) // rebuilt bigger
	c.HandleDesiredRunnerCount(ctx, 1)
	h.mu.Lock()
	waiting := len(h.waiting)
	h.mu.Unlock()
	if c.active() != 0 || waiting != 0 {
		t.Fatalf("active %d, waiting %d once the VM can't fit; want 0, 0 at once", c.active(), waiting)
	}
}

// A VM granted after a rebuild grew its image past what it was charged gives
// its room back instead of starting.
func TestServeRefusesAGrownImage(t *testing.T) {
	dir := t.TempDir()
	img := filepath.Join(dir, "qemu-img")
	size := filepath.Join(dir, "size")
	script := "#!/bin/sh\nprintf '{\"virtual-size\": %s}' \"$(cat " + size + ")\"\n"
	if err := os.WriteFile(img, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(size, []byte(fmt.Sprint(int64(80)<<30)), 0o644)
	hostCfg := HostConfig{VMOverheadMB: 512, DiskBudgetGB: 300, ImageDiskGB: 80}
	h := newHost(HostBudget{MemoryMB: 100000, VCPUs: 100, DiskBytes: 300e9}, 0, slog.New(slog.DiscardHandler), newFakeClock())
	c, _, _ := testPool(t, h, Pool{Name: "small", Image: "ubuntu-24.04", CPU: 2, MemoryMB: 4096}, hostCfg)
	c.qemu = &QEMU{ImgBin: img}
	ctx := context.Background()
	r := &runner{name: "r", request: h.Request(c.key, c.demand(ctx))}
	os.WriteFile(size, []byte(fmt.Sprint(int64(100)<<30)), 0o644)
	if err := c.serve(ctx, c.log, r); err == nil || !strings.Contains(err.Error(), "grew") {
		t.Fatalf("serve = %v", err)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.free != h.total {
		t.Fatalf("the lease wasn't returned: free %+v", h.free)
	}
}

// capacityRecorder stands in for the listener.
type capacityRecorder struct{ last int }

func (c *capacityRecorder) SetMaxRunners(n int) { c.last = n }

// testPool is a pool controller on host h whose runners only wait for the
// host and then hold their lease until stopped, so no VM boots.
func testPool(t *testing.T, h *Host, pool Pool, hostCfg HostConfig) (*poolController, *capacityRecorder, *syncBuffer) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	logs := &syncBuffer{}
	out := &capacityRecorder{last: -1}
	c := &poolController{
		deployment:  "acme",
		pool:        pool,
		key:         "acme/" + pool.Name,
		hostConfig:  hostCfg,
		host:        h,
		qemu:        &QEMU{ImgBin: "/nonexistent/qemu-img"},
		log:         slog.New(slog.NewTextHandler(logs, nil)),
		runnersCtx:  ctx,
		runners:     map[string]*runner{},
		capacityOut: out,
	}
	c.startVM = func(ctx context.Context, r *runner) {
		if l, err := h.Wait(ctx, r.request); err == nil {
			<-ctx.Done()
			h.Release(l)
		}
		r.setState(stateDone)
		c.forget(r)
	}
	t.Cleanup(func() {
		cancel()
		c.wg.Wait()
	})
	return c, out, logs
}

func waitActive(t *testing.T, c *poolController, n int) {
	t.Helper()
	for range 200 {
		if c.active() == n {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("active = %d, want %d", c.active(), n)
}

func TestPoolCapacity(t *testing.T) {
	hostCfg := HostConfig{VMOverheadMB: 512}
	// Three 4 GB VMs fit by memory, with their overhead.
	clk := newFakeClock()
	h := newHost(HostBudget{MemoryMB: 3 * 4608, VCPUs: 32}, 10*time.Minute, slog.New(slog.DiscardHandler), clk)
	c, out, _ := testPool(t, h, Pool{Name: "small", CPU: 2, MemoryMB: 4096}, hostCfg)
	ctx := context.Background()

	// Idle: everything that fits.
	if got, _ := c.HandleDesiredRunnerCount(ctx, 0); got != 0 || out.last != 3 {
		t.Fatalf("idle: desired %d, capacity %d; want 0, 3", got, out.last)
	}
	// Five jobs: three start, and the capacity is theirs plus one in hand.
	if got, _ := c.HandleDesiredRunnerCount(ctx, 5); got != 3 || out.last != 4 {
		t.Fatalf("busy: desired %d, capacity %d; want 3, 4", got, out.last)
	}
	// The job in hand waits on the host; the capacity stays.
	if got, _ := c.HandleDesiredRunnerCount(ctx, 5); got != 4 || out.last != 4 {
		t.Fatalf("one in hand: desired %d, capacity %d; want 4, 4", got, out.last)
	}
	h.mu.Lock()
	waiting := len(h.waiting)
	h.mu.Unlock()
	if waiting != 1 {
		t.Fatalf("%d VMs wait on the host, want the 1 in hand", waiting)
	}
	// Demand falls: surplus runners go, once it has lasted takeBackGrace.
	c.HandleDesiredRunnerCount(ctx, 1)
	if c.active() != 4 {
		t.Fatalf("active = %d within takeBackGrace, want all 4 kept", c.active())
	}
	clk.Advance(takeBackGrace)
	if got, _ := c.HandleDesiredRunnerCount(ctx, 1); got != 1 {
		t.Fatalf("desired %d, want 1", got)
	}
	waitActive(t, c, 1)
	c.HandleDesiredRunnerCount(ctx, 0)
	clk.Advance(takeBackGrace)
	c.HandleDesiredRunnerCount(ctx, 0)
	// Stopped runners return their capacity as their VMs go.
	for range 200 {
		h.mu.Lock()
		free := h.free
		h.mu.Unlock()
		if free == h.total {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if c.HandleDesiredRunnerCount(ctx, 0); out.last != 3 {
		t.Fatalf("capacity %d once the host is free again, want 3", out.last)
	}
}

func TestPoolMaxRunnersCaps(t *testing.T) {
	h := newHost(HostBudget{MemoryMB: 100000, VCPUs: 100}, 0, slog.New(slog.DiscardHandler), newFakeClock())
	c, out, _ := testPool(t, h, Pool{Name: "small", CPU: 2, MemoryMB: 4096, MaxRunners: 2}, HostConfig{VMOverheadMB: 512})
	if got, _ := c.HandleDesiredRunnerCount(context.Background(), 10); got != 2 || out.last != 2 {
		t.Fatalf("desired %d, capacity %d; want both capped at max_runners 2", got, out.last)
	}
}

func TestPoolThatCantFitTakesNoJobs(t *testing.T) {
	// A 120 GiB image disk against a 100 GB disk budget.
	hostCfg := HostConfig{VMOverheadMB: 512, DiskBudgetGB: 100, ImageDiskGB: 120}
	h := newHost(HostBudget{MemoryMB: 100000, VCPUs: 100, DiskBytes: 100e9}, time.Minute, slog.New(slog.DiscardHandler), newFakeClock())
	c, out, logs := testPool(t, h, Pool{Name: "grown", Image: "ubuntu-24.04", CPU: 2, MemoryMB: 4096}, hostCfg)
	if got, _ := c.HandleDesiredRunnerCount(context.Background(), 3); got != 0 || out.last != 0 || c.active() != 0 {
		t.Fatalf("desired %d, capacity %d, active %d; want none", got, out.last, c.active())
	}
	if !strings.Contains(logs.String(), "can't fit even an empty host") {
		t.Fatalf("not logged:\n%s", logs.String())
	}
	// Another pool on the same host is unaffected.
	other, otherOut, _ := testPool(t, h, Pool{Name: "small", Image: "ubuntu-24.04", CPU: 2, MemoryMB: 4096}, HostConfig{VMOverheadMB: 512, DiskBudgetGB: 100, ImageDiskGB: 20})
	if got, _ := other.HandleDesiredRunnerCount(context.Background(), 1); got != 1 || otherOut.last < 1 {
		t.Fatalf("other pool: desired %d, capacity %d", got, otherOut.last)
	}
}
