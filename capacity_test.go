package main

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestAdmissionSettings(t *testing.T) {
	h, err := LoadHost(writeConfigDir(t, "", nil))
	if err != nil || h.VMOverheadMB != 512 || h.HoldAfter.Duration != 10*time.Minute || h.DiskBudgetGB != 0 {
		t.Fatalf("defaults = %d MB, %s, %d GB, %v", h.VMOverheadMB, h.HoldAfter, h.DiskBudgetGB, err)
	}
	h, err = LoadHost(writeConfigDir(t, "vm_overhead_mb = 0\nhold_after = \"0s\"\ndisk_budget_gb = 1300\n", nil))
	if err != nil || h.VMOverheadMB != 0 || h.HoldAfter.Duration != 0 || h.DiskBudgetGB != 1300 {
		t.Fatalf("set = %d MB, %s, %d GB, %v", h.VMOverheadMB, h.HoldAfter, h.DiskBudgetGB, err)
	}
	for _, bad := range []string{"vm_overhead_mb = -1\n", "disk_budget_gb = -1\n", "hold_after = \"-1m\"\n"} {
		if _, err := LoadHost(writeConfigDir(t, bad, nil)); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestMaxRunnersOptional(t *testing.T) {
	pool := func(extra string) string {
		return deploymentTOML("https://github.com/acme") + "\n[[pool]]\nname = \"x\"\nimage = \"ubuntu-24.04\"\ncpu = 2\nmemory_mb = 4096\n" + extra
	}
	for extra, wantErr := range map[string]string{
		"":                                "",
		"min_idle = 2\n":                  "",
		"max_runners = 0\n":               "",
		"max_runners = -1\n":              "max_runners must not be negative",
		"max_runners = 1\nmin_idle = 2\n": "min_idle must be between 0 and max_runners",
	} {
		_, err := LoadConfig(writeConfigDir(t, "", map[string]string{"acme": pool(extra)}))
		if (wantErr == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), wantErr)) {
			t.Errorf("%q: got %v, want %q", extra, err, wantErr)
		}
	}
}

// With labels, they are all a workflow can reach a pool by, so a blank,
// padded or repeated one is refused.
func TestPoolLabelsMustBeUsable(t *testing.T) {
	pool := func(labels string) string {
		return deploymentTOML("https://github.com/acme") + "\n[[pool]]\nname = \"x-7c1e\"\nimage = \"ubuntu-24.04\"\ncpu = 2\nmemory_mb = 4096\nlabels = " + labels + "\n"
	}
	for labels, wantErr := range map[string]string{
		`["x"]`:           "",
		`["x", "y"]`:      "",
		`[]`:              "",
		`[""]`:            "must be non-empty",
		`["  "]`:          "must be non-empty",
		`[" x"]`:          "no leading or trailing spaces",
		`["x", "x"]`:      "duplicate label",
		`["x", "X"]`:      "duplicate label",
		`["x", "y", "x"]`: "duplicate label",
	} {
		_, err := LoadConfig(writeConfigDir(t, "", map[string]string{"acme": pool(labels)}))
		if (wantErr == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), wantErr)) {
			t.Errorf("labels = %s: got %v, want %q", labels, err, wantErr)
		}
	}
}

// The startup check refuses a pool whose one VM can't fit an empty host on
// any budget the host counts.
func TestResolveBudgetEveryDimension(t *testing.T) {
	gib := int64(1 << 30)
	for _, c := range []struct {
		name    string
		host    HostConfig
		pool    Pool
		images  map[string]int64
		refused bool
	}{
		{"memory fits", HostConfig{MemoryBudgetMB: 16896, VCPUBudget: 8, VMOverheadMB: 512}, Pool{CPU: 4, MemoryMB: 16384}, nil, false},
		{"memory with overhead", HostConfig{MemoryBudgetMB: 16895, VCPUBudget: 8, VMOverheadMB: 512}, Pool{CPU: 4, MemoryMB: 16384}, nil, true},
		{"vcpu fits", HostConfig{MemoryBudgetMB: 65536, VCPUBudget: 8, VMOverheadMB: 512}, Pool{CPU: 8, MemoryMB: 4096}, nil, false},
		{"vcpu", HostConfig{MemoryBudgetMB: 65536, VCPUBudget: 8, VMOverheadMB: 512}, Pool{CPU: 9, MemoryMB: 4096}, nil, true},
		// 120 GiB is 128.8 GB.
		{"disk fits", HostConfig{MemoryBudgetMB: 65536, VCPUBudget: 8, DiskBudgetGB: 129, ImageDiskGB: 120}, Pool{CPU: 2, MemoryMB: 4096}, nil, false},
		{"disk", HostConfig{MemoryBudgetMB: 65536, VCPUBudget: 8, DiskBudgetGB: 128, ImageDiskGB: 120}, Pool{CPU: 2, MemoryMB: 4096}, nil, true},
		{"image built bigger", HostConfig{MemoryBudgetMB: 65536, VCPUBudget: 8, DiskBudgetGB: 129, ImageDiskGB: 120}, Pool{CPU: 2, MemoryMB: 4096}, map[string]int64{"ubuntu-24.04": 125 * gib}, true},
		{"disk not counted", HostConfig{MemoryBudgetMB: 65536, VCPUBudget: 8, ImageDiskGB: 120}, Pool{CPU: 2, MemoryMB: 4096}, nil, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			c.pool.Name, c.pool.Image = "p", "ubuntu-24.04"
			cfg := &Config{Host: c.host, Deployments: []*Deployment{{Name: "acme", Pools: []Pool{c.pool}}}}
			_, err := cfg.ResolveBudget(c.images)
			if refused := err != nil; refused != c.refused {
				t.Fatalf("err = %v, want refused %v", err, c.refused)
			}
			if err != nil && !strings.Contains(err.Error(), "acme/p: one VM") {
				t.Fatalf("err = %v", err)
			}
		})
	}
}

func TestMinIdleMustFitTogether(t *testing.T) {
	pools := []Pool{{Name: "a", CPU: 2, MemoryMB: 8192, MinIdle: 2}, {Name: "b", CPU: 2, MemoryMB: 8192, MinIdle: 2}}
	cfg := &Config{Host: HostConfig{MemoryBudgetMB: 3 * 8704, VCPUBudget: 64, VMOverheadMB: 512}, Deployments: []*Deployment{{Name: "acme", Pools: pools}}}
	if _, err := cfg.ResolveBudget(nil); err == nil || !strings.Contains(err.Error(), "min_idle") {
		t.Fatalf("four idle VMs in room for three: %v", err)
	}
	cfg.Host.MemoryBudgetMB = 4 * 8704
	if _, err := cfg.ResolveBudget(nil); err != nil {
		t.Fatal(err)
	}
}

// Idle VMs stay through a hold, so one VM of every pool must fit beside the
// other pools' idle VMs, or its hold could never end.
func TestPoolMustFitBesideOthersIdle(t *testing.T) {
	pools := []Pool{{Name: "small", CPU: 2, MemoryMB: 4096, MinIdle: 2}, {Name: "large", CPU: 4, MemoryMB: 16384}}
	cfg := &Config{Host: HostConfig{MemoryBudgetMB: 24576, VCPUBudget: 64, VMOverheadMB: 512}, Deployments: []*Deployment{{Name: "acme", Pools: pools}}}
	if _, err := cfg.ResolveBudget(nil); err == nil || !strings.Contains(err.Error(), "acme/large: one VM") || !strings.Contains(err.Error(), "beside") {
		t.Fatalf("a large VM that never fits beside 2 idle small ones: %v", err)
	}
	cfg.Host.MemoryBudgetMB = 2*4608 + 16896
	if _, err := cfg.ResolveBudget(nil); err != nil {
		t.Fatal(err)
	}
}

func TestCheckHoldBound(t *testing.T) {
	cfg := &Config{
		Host:        HostConfig{HoldAfter: Duration{10 * time.Minute}},
		Deployments: []*Deployment{{Name: "acme", JobTimeout: Duration{6 * time.Hour}}, {Name: "globex"}},
	}
	var out bytes.Buffer
	checkHoldBound(slog.New(slog.NewTextHandler(&out, nil)), cfg)
	if !strings.Contains(out.String(), "has no job_timeout") || !strings.Contains(out.String(), "deployment=globex") || strings.Contains(out.String(), "acme") {
		t.Fatalf("want one warning, for globex:\n%s", out.String())
	}
	out.Reset()
	cfg.Host.HoldAfter = Duration{}
	checkHoldBound(slog.New(slog.NewTextHandler(&out, nil)), cfg)
	if out.Len() != 0 {
		t.Fatalf(`warned with hold_after "0s":\n%s`, out.String())
	}
}

func TestDiskAtWorst(t *testing.T) {
	gib := int64(1 << 30)
	cfg := &Config{
		Host: HostConfig{VMOverheadMB: 512, ImageDiskGB: 80},
		Deployments: []*Deployment{{Name: "acme", Pools: []Pool{
			{Name: "small", Image: "ubuntu-24.04", CPU: 2, MemoryMB: 4096},
			{Name: "large", Image: "ubuntu-26.04", CPU: 4, MemoryMB: 16384},
		}}},
	}
	b := HostBudget{MemoryMB: 49152, VCPUs: 16}
	// Memory allows 10 small VMs, vCPUs 8.
	if got := mostVMs(cfg, b); got != 8 {
		t.Fatalf("mostVMs = %d, want 8", got)
	}
	// The largest disk any pool's image gives: a 100 GiB image beats image_disk_gb.
	images := map[string]int64{"ubuntu-24.04": 80 * gib, "ubuntu-26.04": 100 * gib}
	if got, want := diskAtWorst(cfg, b, images, 5*gib), 8*100*gib+5*gib; got != want {
		t.Fatalf("diskAtWorst = %d, want %d", got, want)
	}
	// With every pool capped, the caps bound it.
	cfg.Deployments[0].Pools[0].MaxRunners = 2
	cfg.Deployments[0].Pools[1].MaxRunners = 1
	if got := mostVMs(cfg, b); got != 3 {
		t.Fatalf("mostVMs with caps = %d, want 3", got)
	}
}

func TestCheckDiskBound(t *testing.T) {
	state := t.TempDir()
	if err := os.Mkdir(filepath.Join(state, "images"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := &Config{
		Host:        HostConfig{StateDir: state, VMOverheadMB: 512, ImageDiskGB: 80},
		Deployments: []*Deployment{{Name: "acme", Pools: []Pool{{Name: "small", Image: "ubuntu-24.04", CPU: 1, MemoryMB: 512}}}},
	}
	// A thousand VMs of 80 GiB each: more than any test machine's disk.
	b := HostBudget{MemoryMB: 1 << 20, VCPUs: 1000}
	var out bytes.Buffer
	checkDiskBound(slog.New(slog.NewTextHandler(&out, nil)), cfg, b, nil)
	if !strings.Contains(out.String(), "set disk_budget_gb") || !strings.Contains(out.String(), "vms=1000") {
		t.Fatalf("no warning:\n%s", out.String())
	}
	out.Reset()
	cfg.Host.DiskBudgetGB = 1000
	checkDiskBound(slog.New(slog.NewTextHandler(&out, nil)), cfg, b, nil)
	if out.Len() != 0 {
		t.Fatalf("warned with a disk budget set:\n%s", out.String())
	}
}
