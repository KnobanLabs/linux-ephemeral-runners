package main

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// runReserve runs images/eph-reserve with settings, against fakes of the
// commands that would change the disk, and a df whose nth call reports the
// nth of avail's words as the bytes free. failing names a fake that fails.
// It returns what the script printed and the commands it ran.
func runReserve(t *testing.T, settings, avail, failing string) (string, []string) {
	t.Helper()
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}
	bin := t.TempDir()
	calls := filepath.Join(t.TempDir(), "calls")
	fake := "#!/bin/sh\necho \"${0##*/} $*\" >>\"$CALLS\"\n"
	for _, cmd := range []string{"fallocate", "chmod", "mkswap", "swapon", "install", "chattr", "rm"} {
		body := fake
		if cmd == failing {
			body += "exit 1\n"
		}
		if err := os.WriteFile(filepath.Join(bin, cmd), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	df := fake + "n=$(grep -c '^df ' \"$CALLS\")\nset -- $AVAIL\nshift $((n - 1))\nprintf '        Avail\\n %s\\n' \"$1\"\n"
	if err := os.WriteFile(filepath.Join(bin, "df"), []byte(df), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(sh, "images/eph-reserve", settings)
	cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"), "CALLS="+calls, "AVAIL="+avail)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("eph-reserve %q: %v: %s", settings, err, stderr.String())
	}
	data, err := os.ReadFile(calls)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	var ran []string
	if s := strings.TrimSpace(string(data)); s != "" {
		ran = strings.Split(s, "\n")
	}
	return strings.TrimSpace(string(out)), ran
}

func TestReserveScript(t *testing.T) {
	swap := []string{"fallocate -l 3072MiB /swapfile", "chmod 0600 /swapfile", "mkswap /swapfile", "swapon /swapfile"}
	df := "df -B1 --output=avail /"
	reserve := func(n string) []string {
		return []string{"install -d -m 0700 /var/lib/eph-reserve", "fallocate -l " + n + " /var/lib/eph-reserve/reserve",
			"chmod 0000 /var/lib/eph-reserve/reserve", "chattr +i /var/lib/eph-reserve/reserve"}
	}
	join := func(parts ...[]string) []string { return slices.Concat(parts...) }
	for _, c := range []struct {
		name, settings, avail, failing, out string
		ran                                 []string
	}{
		{"swap, then all but 14 GB reserved", "free_disk_gb=14 swap_mb=3072", "61000000000 14000004096", "",
			"EPH-RESERVE free=14000004096 reserved=47000000000", join(swap, []string{df}, reserve("47000000000"), []string{df})},
		{"exactly 14 GB free", "free_disk_gb=14 swap_mb=0", "14000000000", "",
			"EPH-RESERVE free=14000000000 reserved=0", []string{df}},
		{"already short", "free_disk_gb=14 swap_mb=0", "12000000000", "",
			"EPH-RESERVE short=2000000000", []string{df}},
		{"swap alone", "free_disk_gb=0 swap_mb=3072", "61000000000", "", "", swap},
		{"a swapfile that can't be made, and the reserve all the same", "free_disk_gb=14 swap_mb=3072", "61000000000 14000000000", "mkswap",
			"EPH-RESERVE swap failed\nEPH-RESERVE free=14000000000 reserved=47000000000",
			join(swap[:3], []string{"rm -f /swapfile", df}, reserve("47000000000"), []string{df})},
		{"an older controller's disk", "", "61000000000", "", "", nil},
		{"settings in another order, and one unknown", "swap_mb=0 future=1 free_disk_gb=1", "1000000001 1000000000", "",
			"EPH-RESERVE free=1000000000 reserved=1", join([]string{df}, reserve("1"), []string{df})},
		{"settings that aren't numbers", "free_disk_gb=1x swap_mb=-1", "61000000000", "", "", nil},
		{"an empty setting", "free_disk_gb= swap_mb=", "61000000000", "", "", nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			out, ran := runReserve(t, c.settings, c.avail, c.failing)
			if out != c.out {
				t.Errorf("printed %q, want %q", out, c.out)
			}
			if strings.Join(ran, "\n") != strings.Join(c.ran, "\n") {
				t.Errorf("ran\n%s\nwant\n%s", strings.Join(ran, "\n"), strings.Join(c.ran, "\n"))
			}
		})
	}
}

// The guest reads both lines of the registration disk the host writes, and
// a disk from an older controller, which has no second line, gives it no
// settings.
func TestPrepareReadsTheSettings(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}
	script, err := os.ReadFile("images/eph-runner-prepare")
	if err != nil {
		t.Fatal(err)
	}
	const first, second = `head -n 1 /dev/eph-jit | tr -d '\000'`, `sed -n 2p /dev/eph-jit | tr -d '\000'`
	for _, line := range []string{first, second} {
		if !strings.Contains(string(script), line) {
			t.Fatalf("eph-runner-prepare no longer reads the disk with %s", line)
		}
	}
	read := func(disk []byte, line string) string {
		path := filepath.Join(t.TempDir(), "jit.raw")
		if err := os.WriteFile(path, disk, 0o600); err != nil {
			t.Fatal(err)
		}
		out, err := exec.Command(sh, "-c", strings.ReplaceAll(line, "/dev/eph-jit", `"$1"`), "sh", path).Output()
		if err != nil {
			t.Fatal(err)
		}
		return string(out)
	}
	disk := jitDisk("abc", "free_disk_gb=14 swap_mb=3072")
	if got := read(disk, first); got != "abc\n" {
		t.Errorf("first line = %q", got)
	}
	if got := read(disk, second); got != "free_disk_gb=14 swap_mb=3072\n" {
		t.Errorf("second line = %q", got)
	}
	old := append([]byte("abc\n"), make([]byte, 508)...)
	if got := read(old, second); got != "" {
		t.Errorf("an older controller's disk gave settings %q", got)
	}
}

func TestDiskFree(t *testing.T) {
	console := filepath.Join(t.TempDir(), "console.log")
	write := func(body string) {
		if err := os.WriteFile(console, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("[   12.3] cloud-init[812]: + echo EPH-DISK-FREE=1\nEPH-RUNNER-VERSION=2.338.0\nEPH-DISK-FREE=6571[  3.1] kernel\nEPH-DISK-FREE=65712345088\r\nEPH-BUILD-OK\n")
	if free, ok := diskFree(console); !ok || free != 65712345088 {
		t.Fatalf("diskFree = %d, %v", free, ok)
	}
	write("EPH-BUILD-OK\n")
	if _, ok := diskFree(console); ok {
		t.Fatal("diskFree found a size in a log without one")
	}
}

func TestCheckImageDisks(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}
	state := t.TempDir()
	if err := os.Mkdir(filepath.Join(state, "images"), 0o755); err != nil {
		t.Fatal(err)
	}
	// A qemu-img that reports each image's size from a file beside it, and
	// fails for an image without one.
	img := filepath.Join(t.TempDir(), "qemu-img")
	script := "#!/bin/sh\n[ \"$1 $2 $3\" = 'info -U --output=json' ] || exit 2\nsize=$(LC_ALL=C cat \"$4.size\") || exit 1\nprintf '{\"virtual-size\": %s, \"format\": \"qcow2\"}' \"$size\"\n"
	if err := os.WriteFile(img, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := &Config{
		Host: HostConfig{StateDir: state, ImageDiskGB: 120},
		Deployments: []*Deployment{{Name: "acme", Pools: []Pool{
			{Name: "a", Image: "ubuntu-24.04"}, {Name: "b", Image: "ubuntu-26.04"},
			{Name: "c", Image: "ubuntu-22.04"}, {Name: "d", Image: "custom"},
		}}},
	}
	for image, size := range map[string]int64{"ubuntu-24.04": 80 << 30, "ubuntu-26.04": 120 << 30, "custom": 20 << 30} {
		if err := os.WriteFile(cfg.Host.ImagePath(image)+".size", []byte(fmt.Sprint(size)), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// Every image but ubuntu-20.04 exists; qemu-img can't read ubuntu-22.04.
	cfg.Deployments[0].Pools = append(cfg.Deployments[0].Pools, Pool{Name: "e", Image: "ubuntu-20.04"})
	for _, image := range []string{"ubuntu-24.04", "ubuntu-26.04", "ubuntu-22.04", "custom"} {
		if err := os.WriteFile(cfg.Host.ImagePath(image), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	var out bytes.Buffer
	checkImageDisks(context.Background(), slog.New(slog.NewTextHandler(&out, nil)), cfg, &QEMU{ImgBin: img})
	got := out.String()
	if !strings.Contains(got, `image=ubuntu-24.04 diskGiB=80 imageDiskGB=120`) || !strings.Contains(got, "ephemeral-runners-images") {
		t.Errorf("no warning for the 80 GiB image:\n%s", got)
	}
	if strings.Contains(got, "image=ubuntu-26.04") || strings.Contains(got, "image=custom") {
		t.Errorf("warned about an image at the size, or a custom one:\n%s", got)
	}
	if !strings.Contains(got, `msg="Can't tell the image's disk size" image=ubuntu-22.04`) || !strings.Contains(got, "No such file") {
		t.Errorf("no warning, with qemu-img's error, for an image it can't read:\n%s", got)
	}
	if strings.Contains(got, "image=ubuntu-20.04") {
		t.Errorf("warned about a missing image, which checkImages reports:\n%s", got)
	}
}

func TestCheckFreeDisk(t *testing.T) {
	state := t.TempDir()
	if err := os.Mkdir(filepath.Join(state, "images"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := &Config{
		Host: HostConfig{StateDir: state},
		Deployments: []*Deployment{{Name: "acme", Pools: []Pool{
			{Name: "fits", Image: "ubuntu-24.04", FreeDiskGB: 14, SwapMB: 3072},
			{Name: "short", Image: "ubuntu-26.04", FreeDiskGB: 14, SwapMB: 3072},
			{Name: "norecord", Image: "ubuntu-22.04", FreeDiskGB: 14},
			{Name: "off", Image: "ubuntu-22.04"},
			{Name: "custom", Image: "custom", FreeDiskGB: 14},
		}}},
	}
	// ubuntu-26.04 leaves 14 GB, but not the swapfile's 3 GiB on top.
	for image, free := range map[string]string{"ubuntu-24.04": "61000000000\n", "ubuntu-26.04": "14000000000\n"} {
		if err := os.WriteFile(cfg.Host.FreeDiskRecordPath(image), []byte(free), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	var out bytes.Buffer
	checkFreeDisk(slog.New(slog.NewTextHandler(&out, nil)), cfg)
	warned := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		if !strings.Contains(line, "level=WARN") {
			if !strings.Contains(line, "freeDiskGB=") || !strings.Contains(line, "swapMB=") {
				t.Errorf("info line without the settings: %s", line)
			}
			continue
		}
		for _, f := range strings.Fields(line) {
			if name, ok := strings.CutPrefix(f, "pool="); ok {
				warned[name] = line
			}
		}
	}
	if len(warned) != 2 {
		t.Errorf("warned about %d pools, want short and norecord: %v", len(warned), warned)
	}
	if !strings.Contains(warned["short"], "imageFreeBytes=14000000000 neededBytes=17221225472") {
		t.Errorf("short: %q", warned["short"])
	}
	if !strings.Contains(warned["norecord"], "ephemeral-runners-images") {
		t.Errorf("norecord: %q", warned["norecord"])
	}
}
