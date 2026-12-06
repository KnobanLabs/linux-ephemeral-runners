package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const testPools = `
[[pool]]
name = "ubuntu-x64"
image = "ubuntu-24.04"
cpu = 4
memory_mb = 16384
max_runners = 4

[[pool]]
name = "ubuntu-26.04-x64"
image = "ubuntu-26.04"
cpu = 2
memory_mb = 8192
max_runners = 8
`

func deploymentTOML(url string) string {
	return `registration_url = "` + url + `"
[github_app]
client_id = "Iv1.test"
installation_id = 1
private_key_path = "~/key.pem"
` + testPools
}

func writeConfigDir(t *testing.T, host string, deployments map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "deployments"), 0o700); err != nil {
		t.Fatal(err)
	}
	if host != "" {
		if err := os.WriteFile(filepath.Join(dir, "host.toml"), []byte(host), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for name, body := range deployments {
		if err := os.WriteFile(filepath.Join(dir, "deployments", name+".toml"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestLoadConfigMultipleDeployments(t *testing.T) {
	dir := writeConfigDir(t, `vm_prefix = "ci"
memory_budget_mb = 49152
vcpu_budget = 8
state_dir = "/srv/runners"
`, map[string]string{
		"acme":   deploymentTOML("https://github.com/acme"),
		"globex": deploymentTOML("https://github.com/globex"),
	})
	cfg, err := LoadConfig(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Deployments) != 2 || cfg.Deployments[0].Name != "acme" || cfg.Deployments[1].Name != "globex" {
		t.Fatalf("deployments = %+v", cfg.Deployments)
	}
	if cfg.Host.VMPrefix != "ci" || cfg.Host.QEMU != "qemu-system-x86_64" {
		t.Fatalf("host = %+v", cfg.Host)
	}
	home, _ := os.UserHomeDir()
	if got := cfg.Deployments[0].GitHubApp.PrivateKeyPath; got != filepath.Join(home, "key.pem") {
		t.Fatalf("key path not expanded: %s", got)
	}
	if got := cfg.Host.ImagePath("ubuntu-24.04"); got != "/srv/runners/images/ubuntu-24.04.qcow2" {
		t.Fatalf("ImagePath = %s", got)
	}
	if got := cfg.Images(); !slices.Equal(got, []string{"ubuntu-24.04", "ubuntu-26.04"}) {
		t.Fatalf("Images = %v", got)
	}
	b, err := cfg.ResolveBudget(nil)
	if err != nil || b.MemoryMB != 49152 || b.VCPUs != 8 {
		t.Fatalf("budget = %+v, %v", b, err)
	}
}

func TestLoadConfigRejectsSameScaleSetTwice(t *testing.T) {
	dir := writeConfigDir(t, "", map[string]string{
		"one": deploymentTOML("https://github.com/acme"),
		"two": deploymentTOML("https://github.com/Acme/"),
	})
	_, err := LoadConfig(dir)
	if err == nil || !strings.Contains(err.Error(), "both define pool") {
		t.Fatalf("expected duplicate scale set error, got %v", err)
	}
	// A pool name differing only in case is the same scale set to GitHub,
	// in any runner group.
	other := strings.ReplaceAll(deploymentTOML("https://github.com/acme"), `name = "ubuntu-x64"`, `name = "Ubuntu-X64"`)
	other = strings.Replace(other, `[github_app]`, "runner_group = \"other\"\n[github_app]", 1)
	dir = writeConfigDir(t, "", map[string]string{"one": deploymentTOML("https://github.com/acme"), "two": other})
	if _, err := LoadConfig(dir); err == nil || !strings.Contains(err.Error(), "both define pool") {
		t.Fatalf("expected a duplicate scale set error for a name differing in case, got %v", err)
	}
}

// Pool names are what a runner name may hold, since a name also goes into
// the scale set lookup's query unescaped.
func TestPoolNames(t *testing.T) {
	for name, ok := range map[string]bool{
		"kvm-ubuntu-x64": true,
		"acme-ubuntu-24.04-x64-cpu4-ram8-disk32-7c1e": true,
		"acme_ubuntu.x64":   true,
		"Acme-Ubuntu":       true,
		"-starts-with-dash": false,
		".starts-with-dot":  false,
		"build#2":           false,
		"a&b":               false,
		"with space":        false,
		"slash/name":        false,
	} {
		body := deploymentTOML("https://github.com/acme") + "\n[[pool]]\nname = \"" + name + "\"\nimage = \"ubuntu-24.04\"\ncpu = 2\nmemory_mb = 4096\n"
		_, err := LoadConfig(writeConfigDir(t, "", map[string]string{"acme": body}))
		if got := err == nil; got != ok {
			t.Errorf("pool name %q: accepted %v, want %v (%v)", name, got, ok, err)
		}
	}
}

// Two pools of one deployment whose names differ only in case are the same
// scale set.
func TestPoolNamesDifferingInCase(t *testing.T) {
	body := deploymentTOML("https://github.com/acme") + "\n[[pool]]\nname = \"UBUNTU-X64\"\nimage = \"ubuntu-24.04\"\ncpu = 2\nmemory_mb = 4096\n"
	if _, err := LoadConfig(writeConfigDir(t, "", map[string]string{"acme": body})); err == nil || !strings.Contains(err.Error(), "duplicate name") {
		t.Fatalf("got %v", err)
	}
}

func TestLoadConfigRejectsBadNames(t *testing.T) {
	dir := writeConfigDir(t, "", map[string]string{"acme-corp": deploymentTOML("https://github.com/acme")})
	if _, err := LoadConfig(dir); err == nil || !strings.Contains(err.Error(), "lowercase letters and digits") {
		t.Fatalf("expected deployment name error, got %v", err)
	}
	// An image name must not be able to point outside the images directory.
	bad := strings.Replace(deploymentTOML("https://github.com/acme"), `"ubuntu-24.04"`, `"../../etc/x"`, 1)
	dir = writeConfigDir(t, "", map[string]string{"acme": bad})
	if _, err := LoadConfig(dir); err == nil || !strings.Contains(err.Error(), "plain name") {
		t.Fatalf("expected image name error, got %v", err)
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

func TestBudgetMustFitEveryPool(t *testing.T) {
	dir := writeConfigDir(t, "memory_budget_mb = 12000\nvcpu_budget = 16\n", map[string]string{
		"acme": deploymentTOML("https://github.com/acme"),
	})
	cfg, err := LoadConfig(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cfg.ResolveBudget(nil); err == nil || !strings.Contains(err.Error(), "acme/ubuntu-x64") {
		t.Fatalf("expected the 16 GB pool not to fit, got %v", err)
	}
}

func TestHostHardwareFromProc(t *testing.T) {
	dir := t.TempDir()
	meminfo := filepath.Join(dir, "meminfo")
	os.WriteFile(meminfo, []byte("MemTotal:       131072000 kB\nMemFree:        1 kB\n"), 0o600)
	if mb, err := memTotalMB(meminfo); err != nil || mb != 128000 {
		t.Fatalf("memTotalMB = %d, %v", mb, err)
	}
	// Two cores with two threads each: four processors, two cores.
	var cpuinfo strings.Builder
	for i, core := range []string{"0", "1", "0", "1"} {
		cpuinfo.WriteString("processor\t: " + string(rune('0'+i)) + "\nphysical id\t: 0\ncore id\t\t: " + core + "\n\n")
	}
	path := filepath.Join(dir, "cpuinfo")
	os.WriteFile(path, []byte(cpuinfo.String()), 0o600)
	if n, err := physicalCores(path); err != nil || n != 2 {
		t.Fatalf("physicalCores = %d, %v", n, err)
	}
}

func TestRepoConfigs(t *testing.T) {
	if _, err := LoadDeployment("config.example.toml"); err == nil || !strings.Contains(err.Error(), "YOUR-") {
		t.Fatalf("example config should be rejected until filled in, got %v", err)
	}
	host, err := os.ReadFile("host.example.toml")
	if err != nil {
		t.Fatal(err)
	}
	dir := writeConfigDir(t, string(host), map[string]string{"acme": deploymentTOML("https://github.com/acme")})
	if _, err := LoadConfig(dir); err != nil {
		t.Errorf("host.example.toml: %v", err)
	}
}

func TestImageDiskGB(t *testing.T) {
	h, err := LoadHost(writeConfigDir(t, "", nil))
	if err != nil || h.ImageDiskGB != 80 {
		t.Fatalf("default image_disk_gb = %d, %v", h.ImageDiskGB, err)
	}
	if h, err := LoadHost(writeConfigDir(t, "image_disk_gb = 120\n", nil)); err != nil || h.ImageDiskGB != 120 {
		t.Fatalf("image_disk_gb = %d, %v", h.ImageDiskGB, err)
	}
	if _, err := LoadHost(writeConfigDir(t, "image_disk_gb = 10\n", nil)); err == nil || !strings.Contains(err.Error(), "image_disk_gb") {
		t.Fatalf("expected image_disk_gb = 10 to be refused, got %v", err)
	}
}

func TestValidateConfig(t *testing.T) {
	dir := t.TempDir()
	a := filepath.Join(dir, "acme", "config.toml")
	b := filepath.Join(dir, "globex.toml")
	os.MkdirAll(filepath.Dir(a), 0o700)
	os.WriteFile(a, []byte(deploymentTOML("https://github.com/acme")), 0o600)
	os.WriteFile(b, []byte(deploymentTOML("https://github.com/globex")), 0o600)
	if err := validateConfig([]string{a, b}); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(b, []byte(deploymentTOML("https://github.com/acme")), 0o600)
	if err := validateConfig([]string{a, b}); err == nil || !strings.Contains(err.Error(), "both define pool") {
		t.Fatalf("expected duplicate scale set error, got %v", err)
	}
}

func TestDeploymentName(t *testing.T) {
	for path, want := range map[string]string{
		"deployments/acme/config.toml":                 "acme",
		"/etc/ephemeral-runners/deployments/acme.toml": "acme",
	} {
		if got := DeploymentName(path); got != want {
			t.Errorf("DeploymentName(%q) = %q, want %q", path, got, want)
		}
	}
}

func TestVMNameRoundTrip(t *testing.T) {
	runner := runnerName("ubuntu-26.04-x64", "1a2b3c4d")
	if runner != "ubuntu-26.04-x64-1a2b3c4d" {
		t.Fatalf("runnerName = %s", runner)
	}
	name := vmName("eph", "acme", runner)
	if name != "eph-acme-ubuntu-26.04-x64-1a2b3c4d" {
		t.Fatalf("vmName = %s", name)
	}
	// Reading a VM's name gives back what made it.
	if d, r, ok := vmDeployment("eph", name); !ok || d != "acme" || r != runner {
		t.Fatalf("vmDeployment = %q, %q, %v", d, r, ok)
	}
	for _, other := range []string{"ephx-acme-mac-1", "my-vm", "ephbuild-ubuntu-2404"} {
		if _, _, ok := vmDeployment("eph", other); ok {
			t.Errorf("%q should not belong to this controller", other)
		}
	}
}

// A runner registers under <pool>-<random>, well short of its VM's name for
// a long pool name; a leftover VM's runner is looked for under that name and
// then under the whole VM name, which earlier versions registered.
func TestRunnerNames(t *testing.T) {
	pool := "acme-ubuntu-24.04-x64-cpu4-ram16-disk90-7c1e"
	runner := runnerName(pool, "1a2b3c4d")
	vm := vmName("eph", "acmecorp", runner)
	if len(runner) != runnerNameLen(pool) || len(runner) != len(pool)+9 || len(runner) > maxRunnerName {
		t.Fatalf("runner name %q is %d characters", runner, len(runner))
	}
	if len(vm) <= maxRunnerName {
		t.Fatalf("the test's VM name %q should be past the limit", vm)
	}
	if got := leftoverRunnerNames("eph", vm); !slices.Equal(got, []string{runner, vm}) {
		t.Fatalf("leftoverRunnerNames = %v", got)
	}
	// An old VM, whose runner took the VM's name, is found by its second name.
	old := "eph-acmecorp-kvm-ubuntu-x64-1a2b3c4d"
	if got := leftoverRunnerNames("eph", old); !slices.Equal(got, []string{"kvm-ubuntu-x64-1a2b3c4d", old}) {
		t.Fatalf("leftoverRunnerNames(old) = %v", got)
	}
}

// A pool whose runners' names would pass maxRunnerName is refused.
func TestPoolNameFitsRunnerNameLimit(t *testing.T) {
	pool := func(name string) string {
		return deploymentTOML("https://github.com/acme") + "\n[[pool]]\nname = \"" + name + "\"\nimage = \"ubuntu-24.04\"\ncpu = 2\nmemory_mb = 4096\nlabels = [\"x\"]\n"
	}
	longest := strings.Repeat("p", maxRunnerName-9) // 55 + "-" + 8 hex = 64
	if _, err := LoadConfig(writeConfigDir(t, "", map[string]string{"acme": pool(longest)})); err != nil {
		t.Fatalf("a %d-character pool name was refused: %v", len(longest), err)
	}
	if _, err := LoadConfig(writeConfigDir(t, "", map[string]string{"acme": pool(longest + "p")})); err == nil || !strings.Contains(err.Error(), "runner") {
		t.Fatalf("a %d-character pool name was accepted: %v", len(longest)+1, err)
	}
	if err := validateConfig([]string{filepath.Join(writeConfigDir(t, "", map[string]string{"acme": pool(longest + "p")}), "deployments", "acme.toml")}); err == nil {
		t.Fatal("validate-config accepted it")
	}
}

func TestCloudConfigCarriesGuestFiles(t *testing.T) {
	data, err := cloudConfig("26.04", runnerRelease{Version: "2.338.0", SHA256: "abc"}, Preload{})
	if err != nil {
		t.Fatal(err)
	}
	s := string(data)
	if !strings.HasPrefix(s, "#cloud-config\n") {
		t.Fatal("missing #cloud-config header")
	}
	for _, want := range []string{
		"/var/lib/eph-build/guest/provision.sh", "/var/lib/eph-build/guest/eph-runner.service",
		"/var/lib/eph-build/guest/eph-runner-prepare", "/var/lib/eph-build/guest/eph-runner-start",
		`provision.sh, "26.04", "2.338.0", "abc"]`, "power_state:", "users: []",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("cloud-config missing %q", want)
		}
	}
	// The guest and host must agree on how the registration arrives.
	rule, _ := guestFiles.ReadFile("images/90-eph-runner.rules")
	if !strings.Contains(string(rule), `ATTRS{serial}=="`+jitDiskSerial+`"`) || !strings.Contains(string(rule), "eph-runner.service") {
		t.Error("the udev rule doesn't match the registration disk the host attaches")
	}
	if !strings.Contains(s, "/var/lib/eph-build/guest/90-eph-runner.rules") {
		t.Error("cloud-config is missing the udev rule")
	}
}

func TestJITDisk(t *testing.T) {
	settings := Pool{FreeDiskGB: 14, SwapMB: 3072}.guestSettings()
	d := jitDisk("abc", settings)
	want := "abc\nfree_disk_gb=14 swap_mb=3072\n"
	if len(d) != 512 || string(d[:len(want)]) != want || d[511] != 0 || strings.Trim(string(d[len(want):]), "\x00") != "" {
		t.Fatalf("jitDisk = %d bytes, starts %q", len(d), d[:len(want)])
	}
	if len(jitDisk(strings.Repeat("x", 600), settings)) != 1024 {
		t.Fatal("expected two sectors")
	}
}

func TestPoolDiskSettings(t *testing.T) {
	load := func(pools string) (*Deployment, error) {
		path := filepath.Join(t.TempDir(), "acme.toml")
		body := strings.Replace(deploymentTOML("https://github.com/acme"), testPools, pools, 1)
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return LoadDeployment(path)
	}
	pool := func(name, extra string) string {
		return "[[pool]]\nname = \"" + name + "\"\nimage = \"ubuntu-24.04\"\ncpu = 2\nmemory_mb = 8192\nmax_runners = 1\n" + extra
	}

	// Left out, both default to GitHub's ubuntu-24.04; 0 turns either off,
	// in any pool of the file.
	d, err := load(pool("p", "") + pool("off", "free_disk_gb = 0\nswap_mb = 0\n") +
		pool("big", "free_disk_gb = 20\n") + pool("noswap", "swap_mb = 0\n"))
	if err != nil {
		t.Fatal(err)
	}
	got := make([]string, len(d.Pools))
	for i, p := range d.Pools {
		got[i] = p.Name + " " + p.guestSettings()
	}
	want := []string{
		"p free_disk_gb=14 swap_mb=3072",
		"off free_disk_gb=0 swap_mb=0",
		"big free_disk_gb=20 swap_mb=3072",
		"noswap free_disk_gb=14 swap_mb=0",
	}
	if !slices.Equal(got, want) {
		t.Errorf("pools = %q, want %q", got, want)
	}

	for _, bad := range []string{"free_disk_gb = -1\n", "swap_mb = -1\n"} {
		if _, err := load(pool("p", bad)); err == nil || !strings.Contains(err.Error(), "must not be negative") {
			t.Errorf("%q: expected a negative setting to be rejected, got %v", bad, err)
		}
	}
}

func TestParseRunnerRelease(t *testing.T) {
	sha := strings.Repeat("ab", 32)
	rel, err := parseRunnerRelease([]byte(`{"tag_name":"v2.338.0","body":"- actions-runner-linux-x64-2.338.0.tar.gz <!-- BEGIN SHA linux-x64 -->` + sha + `<!-- END SHA linux-x64 -->"}`))
	if err != nil || rel.Version != "2.338.0" || rel.SHA256 != sha {
		t.Fatalf("parseRunnerRelease = %+v, %v", rel, err)
	}
	if _, err := parseRunnerRelease([]byte(`{"tag_name":"v2.338.0","body":"no checksums"}`)); err == nil {
		t.Fatal("expected an error without a linux-x64 SHA")
	}
}

func TestSumFor(t *testing.T) {
	path := filepath.Join(t.TempDir(), "SHA256SUMS")
	os.WriteFile(path, []byte("aaa *ubuntu-24.04-server-cloudimg-amd64.img\nbbb *ubuntu-24.04-server-cloudimg-arm64.img\n"), 0o600)
	if got, err := sumFor(path, "ubuntu-24.04-server-cloudimg-amd64.img"); err != nil || got != "aaa" {
		t.Fatalf("sumFor = %q, %v", got, err)
	}
	if _, err := sumFor(path, "missing.img"); err == nil {
		t.Fatal("expected an error for an unlisted file")
	}
}
