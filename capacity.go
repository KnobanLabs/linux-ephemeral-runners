package main

import (
	"context"
	"log/slog"
	"os"
	"syscall"
)

// imageSizes reads each built golden image's disk size, by name. A missing
// image is left out, for checkImages to report.
func imageSizes(ctx context.Context, log *slog.Logger, cfg *Config, q *QEMU) map[string]int64 {
	sizes := map[string]int64{}
	for _, name := range cfg.Images() {
		if _, err := os.Stat(cfg.Host.ImagePath(name)); err != nil {
			continue
		}
		size, err := q.virtualSize(ctx, cfg.Host.ImagePath(name))
		if err != nil {
			log.Warn("Can't tell the image's disk size; counting image_disk_gb", slog.String("image", name), slog.Any("error", err))
			continue
		}
		sizes[name] = size
	}
	return sizes
}

// mostVMs is the most VMs the budgets let run at once, whatever their mix:
// the budgets over the smallest pool's memory and vCPUs, within the pools'
// max_runners when every pool has one.
func mostVMs(cfg *Config, b HostBudget) int {
	minMem, minCPU, caps, capped := 0, 0, 0, true
	for _, d := range cfg.Deployments {
		for _, p := range d.Pools {
			need := cfg.Host.Demand(p, 0)
			if minMem == 0 || need.MemoryMB < minMem {
				minMem = need.MemoryMB
			}
			if minCPU == 0 || need.CPU < minCPU {
				minCPU = need.CPU
			}
			caps += p.MaxRunners
			capped = capped && p.MaxRunners > 0
		}
	}
	if minMem <= 0 || minCPU <= 0 {
		return 0
	}
	n := min(b.MemoryMB/minMem, b.VCPUs/minCPU)
	if capped {
		n = min(n, caps)
	}
	return n
}

// diskAtWorst is how much of state_dir's filesystem VMs and a rebuild could
// take with no disk budget: the most VMs at once, each growing to the
// largest disk any pool's image gives, plus room for a rebuild's new copy of
// every golden image.
func diskAtWorst(cfg *Config, b HostBudget, imageBytes map[string]int64, goldenBytes int64) int64 {
	var charge int64
	for _, d := range cfg.Deployments {
		for _, p := range d.Pools {
			charge = max(charge, cfg.Host.diskCharge(imageBytes[p.Image]))
		}
	}
	return int64(mostVMs(cfg, b))*charge + goldenBytes
}

// checkDiskBound warns when disk_budget_gb is 0 and the VMs could fill
// state_dir's filesystem: nothing then stops them before it's full.
func checkDiskBound(log *slog.Logger, cfg *Config, b HostBudget, imageBytes map[string]int64) {
	if cfg.Host.DiskBudgetGB > 0 {
		return
	}
	free, err := fsFree(cfg.Host.StateDir)
	if err != nil {
		log.Warn("Can't tell how much disk state_dir has free", slog.Any("error", err))
		return
	}
	var golden int64
	for _, name := range cfg.Images() {
		if fi, err := os.Stat(cfg.Host.ImagePath(name)); err == nil {
			golden += fi.Size()
		}
	}
	if worst := diskAtWorst(cfg, b, imageBytes, golden); worst > free {
		log.Warn("The VMs the budgets allow could fill state_dir's filesystem; set disk_budget_gb to bound them",
			slog.Int("vms", mostVMs(cfg, b)), slog.Int64("worstGB", worst/1_000_000_000), slog.Int64("freeGB", free/1_000_000_000))
	}
}

// checkHoldBound warns about each deployment with no job_timeout while the
// host holds: a held VM waits for running jobs to end, and job_timeout is
// what bounds them.
func checkHoldBound(log *slog.Logger, cfg *Config) {
	if cfg.Host.HoldAfter.Duration <= 0 {
		return
	}
	for _, d := range cfg.Deployments {
		if d.JobTimeout.Duration <= 0 {
			log.Warn("A deployment has no job_timeout, so a hold can last as long as one of its jobs runs",
				slog.String("deployment", d.Name))
		}
	}
}

// fsFree is the space, in bytes, an unprivileged user can still write on the
// filesystem holding path.
func fsFree(path string) (int64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, err
	}
	return int64(uint64(st.Bavail) * uint64(st.Bsize)), nil
}
