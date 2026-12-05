package main

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"
)

// A day of jobs of three sizes on one host, through the host and a model of
// each pool's controller: GitHub hands a pool only the jobs its capacity
// asks for, and the rest wait in GitHub's queue. No VM may wait on the host
// longer than hold_after plus the longest job, and the budgets must hold
// throughout. Each seed is another day.
//
// GitHub takes back a job whose runner hasn't come 5 and 10 minutes after
// assigning it, and assigns it again within a second. The controller keeps
// the waiting VM through that (takeBackGrace), so the host sees nothing,
// which is the day above. The "restarted" days show what a VM that went and
// came back would cost: its wait starting over at each take-back, a bound
// 10 minutes longer.
func TestHostDayOfJobs(t *testing.T) {
	for seed := range uint64(20) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) { simulateDay(t, seed, false) })
		t.Run(fmt.Sprint(seed, "/restarted"), func(t *testing.T) { simulateDay(t, seed, true) })
	}
}

func simulateDay(t *testing.T, seed uint64, restarted bool) {
	const (
		holdAfter = 10 * time.Minute
		longest   = 60 * time.Minute
	)
	type size struct {
		name     string
		need     Demand
		share    float64 // of jobs
		min, max time.Duration
	}
	sizes := []size{
		{"small", Demand{MemoryMB: 4096 + 512, CPU: 2}, 0.4, 2 * time.Minute, 15 * time.Minute},
		{"medium", Demand{MemoryMB: 8192 + 512, CPU: 4}, 0.4, 5 * time.Minute, 30 * time.Minute},
		{"large", Demand{MemoryMB: 16384 + 512, CPU: 4}, 0.2, 10 * time.Minute, longest},
	}
	budget := HostBudget{MemoryMB: 98304, VCPUs: 32}
	h, clk, logs := testHost(t, budget, holdAfter)
	start := clk.Now()

	type vm struct {
		req       *hostRequest
		requested time.Time
		run       time.Duration
		started   bool
		finished  bool
	}
	type pool struct {
		size
		queue  []time.Duration // jobs at GitHub, by run time
		active []*vm
	}
	pools := make([]*pool, len(sizes))
	for i, s := range sizes {
		pools[i] = &pool{size: s}
	}

	// Arrivals: about 20 an hour overnight and 45 an hour from 08:00 to
	// 18:00, which more than fills the host at its peak.
	rng := rand.New(rand.NewPCG(seed, 2))
	jobs := 0
	for at := time.Duration(0); at < 24*time.Hour; {
		rate := 20.0
		if h := at.Hours(); h >= 8 && h < 18 {
			rate = 45
		}
		at += time.Duration(rng.ExpFloat64() / rate * float64(time.Hour))
		x, p := rng.Float64(), pools[len(pools)-1]
		for _, q := range pools {
			if x < q.share {
				p = q
				break
			}
			x -= q.share
		}
		run := p.min + time.Duration(rng.Int64N(int64(p.max-p.min)))
		clk.AfterFunc(at, func() { p.queue = append(p.queue, run) })
		jobs++
	}

	var waits []time.Duration
	var worst time.Duration
	passed := 0 // a smaller VM started while an older, larger one waited
	poll := func() {
		now := clk.Now()
		for _, p := range pools {
			for _, v := range p.active {
				if v.started || !granted(v.req) {
					continue
				}
				v.started = true
				wait := now.Sub(v.requested)
				waits = append(waits, wait)
				worst = max(worst, wait)
				for _, o := range pools {
					for _, w := range o.active {
						if !w.started && w.req.need.MemoryMB > v.req.need.MemoryMB && w.requested.Before(v.requested) {
							passed++
						}
					}
				}
				l := v.req.lease
				clk.AfterFunc(v.run, func() { h.Release(l); v.finished = true })
			}
			p.active = slices.DeleteFunc(p.active, func(v *vm) bool { return v.finished })
		}
		for _, p := range pools {
			capacity := len(p.active) + h.Extra(p.name, p.need)
			desired := min(capacity, len(p.queue)+len(p.active))
			for len(p.active) < desired {
				v := &vm{req: h.Request(p.name, p.need), requested: now, run: p.queue[0]}
				p.queue = p.queue[1:]
				p.active = append(p.active, v)
				if restarted {
					for _, at := range []time.Duration{5 * time.Minute, 10 * time.Minute} {
						clk.AfterFunc(at, func() {
							if !granted(v.req) {
								h.Withdraw(v.req)
								v.req = h.Request(p.name, p.need)
							}
						})
					}
				}
			}
		}
		h.mu.Lock()
		free := h.free
		h.mu.Unlock()
		if free.MemoryMB < 0 || free.CPU < 0 {
			t.Fatalf("budget exceeded at %s: free %+v", now.Sub(start), free)
		}
	}
	for clk.step(start.Add(72 * time.Hour)) {
		poll()
		poll() // VMs granted by the first poll's requests
	}

	if len(waits) != jobs {
		t.Fatalf("%d of %d jobs started", len(waits), jobs)
	}
	limit := holdAfter + longest
	if restarted {
		limit += 10 * time.Minute
	}
	if worst > limit {
		t.Errorf("a VM waited %s on the host, past its bound (%s)", worst, limit)
	}
	holds := strings.Count(logs.String(), "Holding for")
	if holds == 0 || passed == 0 {
		t.Errorf("the day never exercised a hold (%d) or a small VM passing a large one (%d)", holds, passed)
	}
	slices.Sort(waits)
	t.Logf("%d jobs; host wait p50 %s, p99 %s, worst %s; %d holds; %d passes",
		jobs, waits[len(waits)/2], waits[len(waits)*99/100], worst, holds, passed)
}

// A steady stream of small jobs never leaves room for a large one, so with
// pure greedy admission it waits as long as the stream lasts. The hold
// starts it within hold_after plus the longest running job.
func TestHostHoldEndsStarvation(t *testing.T) {
	for _, c := range []struct {
		holdAfter time.Duration
		bounded   bool
	}{{10 * time.Minute, true}, {0, false}} {
		h, clk, _ := testHost(t, HostBudget{MemoryMB: 32768, VCPUs: 32}, c.holdAfter)
		const smallRun = 5 * time.Minute
		var smalls []*hostRequest
		started := func() {
			smalls = slices.DeleteFunc(smalls, func(r *hostRequest) bool {
				if granted(r) {
					clk.AfterFunc(smallRun, func() { h.Release(r.lease) })
					return true
				}
				return false
			})
		}
		// One small job a minute for four hours: five run at once, 23 GB
		// of the 32 GB.
		for at := time.Duration(0); at < 4*time.Hour; at += time.Minute {
			clk.AfterFunc(at, func() { smalls = append(smalls, h.Request("small", small)) })
		}
		start := clk.Now()
		for clk.step(start.Add(10 * time.Minute)) {
			started()
		}
		big := h.Request("large", large)
		requested := clk.Now()
		for !granted(big) && clk.step(requested.Add(5*time.Hour)) {
			started()
		}
		waited := clk.Now().Sub(requested)
		if bounded := granted(big) && waited <= c.holdAfter+smallRun; bounded != c.bounded {
			t.Errorf("hold_after %s: the large VM waited %s (started: %v)", c.holdAfter, waited, granted(big))
		}
		t.Logf("hold_after %s: the large VM waited %s", c.holdAfter, waited)
	}
}
