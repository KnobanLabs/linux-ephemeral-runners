# linux-ephemeral-runners

Self-hosted GitHub Actions runners on a Linux host that behave like
GitHub-hosted ones: every job gets a brand-new QEMU/KVM virtual machine, and
the VM is deleted the moment the job ends. Nothing a job does survives to the
next one, so neither workflows nor runners clean up after themselves.

Runs x86_64 Ubuntu VMs (24.04, like `ubuntu-latest`, and 26.04), as many at
once as the budget you give it allows, on a host that can keep running other
services: jobs can reach the internet and nothing on the host or your network.
Each **deployment** (an org, repo or enterprise the runners serve) is one
config file that you keep outside this repo, plus a GitHub App key that lives
only on the host. One host can serve several deployments, sharing its
capacity between them.

The macOS counterpart is
[macos-ephemeral-runners](https://github.com/KnobanLabs/macos-ephemeral-runners).

> [!WARNING]
> **Experimental.** This runs KnobanLabs' CI, but it has been tested on few
> machines, its CI runs unit tests only, and GitHub's runner scale set API it
> builds on is in public preview. Read the [security model](#security-model)
> before pointing it at anything important. MIT licensed; no warranty.

## How it works

```mermaid
flowchart TB
    subgraph gh["GitHub"]
        direction LR
        orgA["Org A<br/>a runner scale set per pool"]
        orgB["Org B (optional)"]
    end

    subgraph host["Your Linux host"]
        listen["ephemeral-runners<br/>one listener per pool,<br/>long-polling for jobs"]
        budget[("Shared capacity<br/>memory · vCPUs · disk")]

        subgraph job["For each job: a fresh VM"]
            direction LR
            overlay["Copy-on-write disk<br/>over the golden image"]
            boot["QEMU/KVM boot<br/>registration via fw_cfg"]
            work["Run exactly<br/>one job"]
            off["Power off,<br/>delete the disk"]
            overlay --> boot --> work --> off
        end
    end

    gh -- "jobs waiting" --> listen
    listen -- "request a VM" --> budget
    budget -- "capacity granted" --> job
    job -. "capacity released" .-> budget
```

- **Scale sets:** each pool in a deployment is a
  [runner scale set](https://pkg.go.dev/github.com/actions/scaleset). The
  controller is told exactly how many jobs are waiting, and scales from zero,
  so nothing runs while idle. Set `min_idle` to keep warm VMs instead.
- **Golden images:** each pool boots from a golden image, built from Ubuntu's
  official cloud image (checked against Ubuntu's signed checksums) with the
  latest Actions runner, Docker and common build tools. A weekly timer
  rebuilds them, so images carry current security updates and a runner
  version GitHub still accepts. Optionally, they also come with the
  Node.js versions, npm packages, Playwright browsers and container images
  your jobs pin, so jobs needn't download them each time; see
  [Preloading](#preloading).
- **Single-use VMs:** a job's disk is a copy-on-write overlay on the golden
  image, created in an instant and deleted afterwards. Its just-in-time runner
  registration, valid for one job, reaches the VM through QEMU's firmware
  config device, never over the network. Inside, a systemd unit runs the
  runner and powers the VM off when it exits.
- **Teardown:** a VM is destroyed when GitHub reports its job finished, when
  the VM powers off, or after `job_timeout`, whichever comes first. VMs left
  over from a crash or power loss are deleted on the next start.
- **Capacity:** pools draw from one memory budget and one vCPU budget (and a
  disk budget, if you set one). Any waiting VM that fits starts, so small
  jobs pass a big one; one that has waited too long holds the host until it
  fits, so a big VM isn't starved by small ones. Each pool asks GitHub only
  for the jobs it can start. See [Capacity](#capacity).
- **Isolation:** VMs use QEMU's user-mode networking, so they share no network
  with the host or each other, and a firewall limits what they can reach to
  the internet. See the [security model](#security-model).

## Using the runners in a workflow

```yaml
jobs:
  build:
    runs-on: kvm-ubuntu-x64   # a pool's label, or its name when it has no labels
```

A pool with `labels` registers those labels alone: its name is then not
one of them, so a workflow that targets a pool by its name while the pool
also has labels must add the name to `labels`. Do that, or move such
workflows to a label, before updating a host from a version that also
registered the name: jobs queued under a name that stops being a label wait
for a runner nobody serves. `ephemeral-runners check`, which `install.sh`
runs, prints the labels GitHub holds for each pool's scale set; for one
whose labels differ from the config's it says "labels differ: the set will
be re-created at the next start". For a set that exists it also prints the
busy runners, running jobs and assigned jobs GitHub counts on it
(`busyRunners=… runningJobs=… assignedJobs=…`), or `statistics=none` if the
lookup gave none, in which case a re-create can't tell whether the set is in
use.

GitHub keeps a scale set's labels as they were created: it accepts an update
of them and changes nothing. So when a pool's labels change, the
controller's next start deletes its scale set and creates it again with the
new labels, under the same name and with a new id, and logs both ids. It
then reads the labels GitHub holds back, and stops with an error if they
aren't the config's (a server that doesn't allow custom labels keeps only
the name). It then exits with status 3, which the systemd unit doesn't
restart on, so it doesn't delete and re-create the set again every 30
seconds; fix the labels or the server, then start it. A host updating from
a version that registered the name among a pool's labels finds them
differing at its first start, so it re-creates every pool that has labels
then too. A job still assigned to the old scale set has no documented fate
once the set is deleted: it may be requeued for another set with its label,
or cancelled. So change a pool's labels only while the host is drained:
stop the controller once it has no VM (see _Stopping gracefully_ under
[Operating](#operating)), and check afterwards that no job queued before
the stop was cancelled. A pool whose name leaves the config is not deleted
by the controller, which no longer knows of it: delete its scale set with
`remove-scale-sets`.

A start that would re-create a set is refused while GitHub counts busy
runners or running jobs on it (exit 1, retried); within an hour of the
pool's last re-create, or attempt at one, even if its delete failed (exit 3,
held until the hour is up or you remove
`state_dir/recreated/<deployment>-<pool>.record`, the pool's name
lower-cased; the error gives the path); or after GitHub didn't
keep its labels (exit 3, held until the pool's labels change or you remove
its `.blocked` record there). After exit 3 systemd doesn't restart the
controller: start it yourself. `ephemeral-runners check` shows each pool's
hold. Pool names must be letters, digits, `.`, `-` and `_`, unique ignoring
case across a host's deployments for one registration URL. A failure on one
pool stops the host's other pools too, until it's fixed.

For what labels route and don't separate, and how to run jobs of several
sizes, see [Pools of several sizes](#pools-of-several-sizes).

Jobs run as `runner` with passwordless sudo and Docker, in
`/home/runner/work/<repo>/<repo>`, as on GitHub-hosted runners. `setup-*`
actions work as usual; the images carry far fewer preinstalled tools than
GitHub's, so workflows that rely on one being there without a setup step may
need one added.

**Private repos only.** Don't let public repositories use these runners; see
the [security model](#security-model).

## What lives where

| Thing | Location | In git? |
|---|---|---|
| Controller source, systemd units, firewall, scripts | this repo | yes |
| Deployment configs (org, App IDs, pools) | wherever you keep them; see [Where to keep deployment configs](#where-to-keep-deployment-configs) | not in this repo |
| Installed deployments | `/etc/ephemeral-runners/deployments/<name>.toml` | copies `install.sh` makes |
| Host settings (optional) | `/etc/ephemeral-runners/host.toml`, from `host.example.toml` | no; per host |
| What images preload (optional) | `/etc/ephemeral-runners/preload.toml`, from `preload-config`; see [Preloading](#preloading) | no; per host |
| GitHub App private keys | `/etc/ephemeral-runners/keys/<name>.pem`, readable by root and `ephrunner` only | **never**; `*.pem` is ignored |
| Controller binary | `/usr/local/bin/ephemeral-runners` | built by `install.sh` |
| systemd units and firewall | `/etc/systemd/system/ephemeral-runners*` and `system-ephemeralrunners.slice`, `/etc/systemd/system/nftables.service.d/50-ephemeral-runners.conf`, `/usr/local/share/ephemeral-runners/` (rules and watchdog) | installed by `install.sh` |
| VM launcher's socket | `/run/ephemeral-runners/vm.sock`, usable by root and `ephrunner` only | made by `ephemeral-runners-vm.socket` |
| Golden images, VM disks | `/var/lib/ephemeral-runners/images/`, `vms/`, owned by `ephrunner` | built on the host |
| Users | `ephrunner` (the controller) and `ephrunner-vm` (VMs' QEMU); see [Who runs what](#who-runs-what) | made by `install.sh` |
| Logs | `journalctl -u ephemeral-runners`, and `-u 'ephemeral-runners-vm@*'` for VMs' QEMU | no |

On GitHub, a deployment is the org's GitHub App plus one runner scale set per
pool. The controller creates the scale sets on first run and reuses them by name
afterwards, so workflows don't change when the host or the maintainer does. A
set whose labels no longer match the config is re-created, with a new id.

## Setting up a host

### Requirements

- **x86_64 with hardware virtualization** (Intel VT-x or AMD-V) enabled in
  firmware: `/dev/kvm` must exist.
- **Ubuntu 24.04 or later.** Other systemd distributions with QEMU 8.2+ and
  nftables should work, but `install.sh` uses apt.
- **Go**, to build the controller: the version in `go.mod` or later, from
  [go.dev/dl](https://go.dev/dl/) (Ubuntu's packaged Go is too old).
- **Disk:** about 15 GB per golden image, plus what running jobs write.
  Overlays are copy-on-write. [Preloading](#preloading) adds its unpacked
  size to each image, and up to three times that while one is rebuilt (the
  old image, the build's disk and the new image): for example about 0.47 GB
  for Node.js 24 and a lockfile's 832 npm packages, so up to 1.4 GB during a
  rebuild. The image [measured under Preloading](#what-preloading-costs),
  with Playwright's browsers and 15 container images as well, is 15.5 GiB,
  so up to about 47 GiB during a rebuild.
- **RAM and CPU:** whatever you budget for VMs (see [Capacity](#capacity)),
  plus what the host's own services need.

### Steps

1. **Get the repo**, somewhere root can read:

   ```bash
   sudo git clone https://github.com/KnobanLabs/linux-ephemeral-runners /opt/linux-ephemeral-runners
   cd /opt/linux-ephemeral-runners
   ```

2. **Set the host's budget** if it runs anything else (recommended), by
   copying `host.example.toml` to `/etc/ephemeral-runners/host.toml` and
   setting `memory_budget_mb` and `vcpu_budget`.

3. **Get a deployment config.** Use your existing one, or copy
   `config.example.toml` to `<name>.toml` outside this repo (`<name>`:
   lowercase letters and digits) and fill in the `YOUR-*` values after
   [creating the GitHub App](#creating-the-github-app).

4. **Give this host its own key for each deployment.** GitHub can't download
   an existing key again, so each host generates its own: on the app's settings
   page, **Private keys → Generate a private key**. Copy it to the host as
   `/etc/ephemeral-runners/keys/<name>.pem`, for example from the machine you
   downloaded it on:

   ```bash
   scp ~/Downloads/<app-slug>.*.private-key.pem root@<host>:/etc/ephemeral-runners/keys/<name>.pem
   ```

5. **Choose what the images preload** (optional). If jobs set up Node.js,
   run `npm ci`, install Playwright's browsers or pull container images
   pinned by digest, generate a
   `preload.toml` as [Preloading](#preloading) shows and put it in place now,
   so the images the next step builds come with them:

   ```bash
   sudo install -D -m 0640 preload.toml /etc/ephemeral-runners/preload.toml
   ```

   Without one, `install.sh` says so and the images preload nothing. Adding
   one later takes a rebuild of the images, which `check` reminds you of.

6. **Install and start:**

   ```bash
   sudo ./scripts/install.sh path/to/<name>.toml
   ```

   This installs QEMU and the other packages it needs, creates the
   `ephrunner` and `ephrunner-vm` users, loads the firewall, builds any
   golden image that's missing (a quarter of an hour or more each), and
   checks everything together (config, keys, images, the VMs' user, GitHub
   access, budget). Only if that passes does it install the config and
   (re)start the service. Pass several configs to install several
   deployments at once.

7. **Verify.** Copy `examples/smoke_test.yaml` into `.github/workflows/` of a
   **private** repo that can use the runners, and run it with what your
   pools answer to in `runs-on`: each pool's name, or one of its labels if it
   has any (`check` prints them):

   ```bash
   gh workflow run smoke_test.yaml -R <org>/<private-repo> -f pools='["<pool-1>", "<pool-2>"]'
   ```

   It runs 3 jobs per pool, fails if any job sees another's files, and checks
   that jobs can reach the internet but not the host. A label that several
   hosts share sends the jobs to any of them, so the test then covers that
   size, not one host.

### Creating the GitHub App

Once per org, and shared with the org's other runner hosts (the macOS ones
too): each host just gets its own key. The app belongs to the org, not to a
person, so it outlives any one maintainer.

1. Org → Settings → Developer settings → GitHub Apps → **New GitHub App**
   (`https://github.com/organizations/<org>/settings/apps/new`).
   - **Webhook:** uncheck **Active**. The controller polls GitHub, so it needs
     no webhook.
   - **Permissions → Organization → Self-hosted runners:** Read and write.
     Nothing else.
   - **Where can this app be installed:** Only on this account.
2. **Create**, then note the **Client ID**.
3. **Install App** on the org. The installation ID is the number at the end of
   the URL afterwards (`.../settings/installations/<id>`), or:

   ```bash
   gh api orgs/<org>/installations --jq '.installations[] | select(.app_slug=="<app-slug>") | .id'
   ```

4. Put the Client ID and installation ID in your deployment config.

For a single repo or a personal account, set `registration_url` to the repo's
URL and give the app the **Repository → Administration: Read and write**
permission instead.

## Where to keep deployment configs

Deployment configs name your org, its GitHub App and your pools. None of that
is secret, but it's yours, so keep it out of public forks of this repo. Either:

- **Only on the host**, in `/etc/ephemeral-runners/deployments/`. Back that
  folder up (without `keys/`).
- **In a private repo**, for history and review, e.g.
  `deployments/<name>/config.toml`. Its CI can check the configs without a
  host, credentials or images:

  ```yaml
  - uses: actions/setup-go@b7ad1dad31e06c5925ef5d2fc7ad053ef454303e # v7.0.0
    with:
      go-version: stable
  - run: go run github.com/KnobanLabs/linux-ephemeral-runners@develop validate-config deployments/*/config.toml
  ```

## Serving several orgs from one host

```bash
sudo ./scripts/install.sh path/to/acme.toml   # adds acme; deployments already installed stay
```

- **Shared:** the memory and vCPU budgets and the golden images.
- **Separate:** GitHub App, key, pools and `job_timeout`. Each org only ever
  sees its own runners. A VM and its directory are named after the deployment,
  pool and a random suffix (`eph-acme-kvm-ubuntu-x64-1a2b3c4d`); its runner
  registers on GitHub without the prefix and deployment
  (`kvm-ubuntu-x64-1a2b3c4d`), which keeps runner names within GitHub's
  limit, presumed to be 64 characters like those of its hosted runners. So a
  pool's name may be at most 55 characters: `check` and `validate-config`
  refuse a longer one.
- **Removing one** stops serving it and deletes its scale sets from GitHub:

  ```bash
  sudo ./scripts/remove-deployment.sh acme
  ```

## Security model

Each job runs in its own VM, which is deleted when the job ends, so jobs can't
leave anything behind for later jobs. That's the same isolation GitHub-hosted
runners give. It is **not** a sandbox for untrusted code, and these are the
limits to know:

- **Public repositories:** anyone can open a pull request from a fork, and its
  workflows can target any runner label. Never let public repos use these
  runners. An org's Default runner group blocks public repos unless you allow
  them; keep it that way.
- **The network:** a VM's traffic leaves the host as its QEMU process's own,
  which runs as `ephrunner-vm` (see [Who runs what](#who-runs-what)).
  `packaging/firewall.nft` lets that user,
  and the controller's `ephrunner` user, reach the internet, and refuses everything on loopback, private, link-local, CGNAT
  and multicast ranges, every address the host itself holds, and IPv6
  addresses on the host's own links: services on the host (including ones
  bound to localhost or to a public address), your LAN, Docker networks and
  cloud metadata. DNS goes only to the host's resolver. VMs share no network
  with each other. The controller refuses to run if the firewall isn't
  loaded. The rules live in a table of their own, alongside ufw's and
  Docker's, which touch only their own; but anything that flushes the whole
  ruleset removes it too. nftables.service puts it back immediately
  (Ubuntu's flushes on every start, reload and stop), and a watchdog timer
  checks every minute, restoring the table or, failing that, stopping the
  runners. Two limits over IPv6: the firewall can't tell your other routed
  subnets (another VLAN's public prefix, say) from the internet, so your
  router's firewall has to keep jobs out of them; and on a host whose IPv6
  default route has a public next hop, or none (PPP, WireGuard), jobs get
  no IPv6 at all, as on a host without it. `sudo scripts/test-firewall.sh`
  checks the rules in throwaway network namespaces on a Linux machine with
  nftables, iproute2, OpenBSD netcat, and `ephrunner` and `ephrunner-vm`
  users.
- **Inside the VM:** jobs run as `runner` with passwordless sudo, like
  GitHub-hosted runners. The VM's single-use runner registration is readable
  from inside the VM; it is valid only for that one job.
- **On the host:** the controller and the VMs run under different users,
  below. GitHub App keys in `/etc/ephemeral-runners/keys/` are readable by
  root and `ephrunner` only; anyone who can read them can register runners
  for that org.
- **VM names:** at startup the controller deletes every VM directory named
  `<vm_prefix>-*` (`eph-*` by default) in `/var/lib/ephemeral-runners/vms/`.

Report vulnerabilities privately; see [SECURITY.md](SECURITY.md).

### Who runs what

| Process | User | Can read | Can write |
|---|---|---|---|
| Controller (`ephemeral-runners.service`) and image builds (`ephemeral-runners-images.service`) | `ephrunner` | `/etc/ephemeral-runners/`: the keys, deployments, `host.toml`, `preload.toml` | `/var/lib/ephemeral-runners/` |
| Each VM's QEMU (`ephemeral-runners-vm@.service`) | `ephrunner-vm`, with `kvm` added by its unit | only the files the controller hands it: its overlay disk, the golden image under it, its registration | its overlay disk, and `/dev/kvm` |

Each VM's QEMU is the process a job could escape into, so it holds as
little as it can:

- **A user of its own, never the controller's or root.** `ephrunner-vm`
  has no login shell, no home directory, no sudo rights and no files on
  the host. It's also how the firewall recognises VM traffic, and the one
  group that may open unprivileged ICMP sockets, so jobs can ping.
- **Files by descriptor, not by path.** The controller opens a VM's disks
  and passes QEMU the descriptors, read-only except the overlay. So the VM
  user needs no access to `/var/lib/ephemeral-runners` at all: it can read
  the golden image it boots from but not change it, write only its own
  overlay, and can't open any VM's directory, which only `ephrunner` can.
  The keys, deployments and host settings in `/etc/ephemeral-runners/` are
  closed to it twice: by their modes, and by its unit, which hides that
  directory.
- **No privilege for the controller to start VMs.** Its unit keeps
  `NoNewPrivileges=`, no capabilities and no devices. It connects to
  `/run/ephemeral-runners/vm.sock`, which only root and `ephrunner` may,
  and systemd starts an `ephemeral-runners-vm@` instance for each
  connection, as `ephrunner-vm`. The instance runs `ephemeral-runners vm`,
  which takes one request, starts QEMU, and sends back only its console
  and how it exited. The VM ends when that connection does: when the
  controller stops the VM, or stops itself. The VM user reaches the
  controller through nothing else.
- **Each VM apart from the others.** Every VM's unit has its own IPC,
  `/tmp` and `/dev/shm`, and on systemd 257 or later its own process
  namespace (`PrivatePIDs=`), so its QEMU sees, signals and traces no
  other process (see below for older systemd).
- **QEMU's own sandbox** stays on (seccomp: no spawning, no new
  privileges, no obsolete syscalls), and the VM's unit has at least the
  controller's systemd hardening, with `/dev/kvm` as its only device.

`ephemeral-runners check`, which `install.sh` runs, and the controller at
startup, ask the launcher who VMs would run as, and refuse to go on if
that's root or the controller's user, if it can't open `/dev/kvm`, or if
it can read anything in the config directory or any key.

VMs share one user rather than each having its own. systemd can make a
user per unit (`DynamicUser=`), but names it after the unit, and the
units the socket starts for each connection have names longer than a
user name may be; a fixed pool of users, or a controller that names the
units itself, would need setup sized to the host or a privilege the
controller shouldn't have. With the VMs' files closed to them and each
in its own process namespace, a shared user gives one VM nothing of
another's. **`PrivatePIDs=` needs systemd 257 or later** (Ubuntu 26.04;
24.04 has 255, which ignores it with a warning). There, a job that
escaped into one VM's QEMU could also reach the other VMs' QEMU
processes, and through them their disks, but still nothing of the
controller's.

## Capacity

Every pool on a host draws from the same budgets, set in `host.toml`:

| Setting | Default | What it does |
|---|---|---|
| `memory_budget_mb` | RAM minus `host_reserved_mb` (8 GB) | memory all VMs together may have, each VM's overhead included |
| `vcpu_budget` | 2 × physical cores | vCPUs all VMs together may have |
| `vm_overhead_mb` | 512 | memory charged to each VM on top of its pool's `memory_mb`, for its QEMU process |
| `disk_budget_gb` | 0, not counted | GB (10^9 bytes) all VMs' disks together may grow to, each charged its image's disk size |
| `hold_after` | `"10m"` | how long a VM may wait for room before nothing else starts until it fits; `"0s"` never holds |

On a host that also runs other services, set the memory and vCPU budgets,
so jobs can't crowd them out, and **set `disk_budget_gb` on any host whose
disk also serves anything else**.

**How VMs start.** Any waiting VM that fits starts, oldest first, so a
small job starts beside a big one that is still waiting for room. Once a VM
has waited `hold_after` without fitting, nothing else starts until it does:
the jobs already running end and leave it their room, so it waits at most
about `hold_after` plus the longest of them, which `job_timeout` bounds
(leave `job_timeout` set when `hold_after` is). One VM holds the host at a
time, the oldest. The log says `Holding for <deployment>/<pool> since <time>`
and, once it starts or is given up, `Hold released after <duration>`, with
`started` saying which.

**What each pool asks GitHub for.** Each pool tells GitHub how many of its
jobs it can take: the VMs it has, plus as many more as would start now, or,
when none would, its next job, which waits on the host for room (and is the
one a hold is for). GitHub keeps the rest in its queue, where another host
serving the same label can take them. It hears the new figure with the
pool's next poll, so a burst can still hand a host a few jobs more than fit;
they wait their turn. While a job waits on the host, GitHub may take it back
and assign it again a moment later (it does so a few minutes in when no
runner has come); its VM keeps its place, and the time it has waited,
through that. Runners a pool has more of than jobs go once its demand has
been lower for a minute, at the pool's next poll after that (up to about two
minutes in all). A pool's `max_runners` is an optional cap on top: left
out, or 0, only the budgets limit it.

**What's refused.** `ephemeral-runners check`, and the controller at start,
print the budgets, the hold, and how many VMs of each pool fit at once on an
empty host. They refuse a pool whose one VM can't fit an empty host on any
budget the host counts (its `memory_mb` plus `vm_overhead_mb`, its `cpu`,
and its disk when `disk_budget_gb` is set), and `min_idle` VMs that don't
all fit at once or leave no room for one VM of each other pool (idle VMs
stay through a hold, so that VM could otherwise never start). If a rebuild makes an image's disk bigger than
`disk_budget_gb`, its pool takes no jobs and logs an error until the image
or the budget changes; the other pools carry on.

Memory is the budget to be careful with: VMs get what they're given, and a
host that runs out starts killing processes. The budget counts each VM's
`memory_mb` and its `vm_overhead_mb`, so set it below the RAM by what the
host's own services and an image build need. vCPUs can safely exceed the
host's threads, because CI is bursty (downloads, image pulls, waiting on
tests); when jobs do saturate the CPU they share it, and the VMs' slice's
`CPUWeight=50` makes them yield to the host's own services, which get twice
their share. If memory does run out, `OOMScoreAdjust=500` makes the kernel
kill a job's VM before anything else; to stop VMs before the host is short at
all, cap the VMs' slice a little above the budget plus an image build's
8 GB, since builds' VMs run in it too:

```bash
sudo systemctl set-property system-ephemeralrunners.slice MemoryMax=124G
```

Disk is what jobs write. Each VM's disk is a copy-on-write overlay that
grows only with what its guest writes, up to the image's `image_disk_gb`.
With a pool's `free_disk_gb`, a VM writes at most about that much, plus
`swap_mb` once it swaps, plus whatever the job frees of the image's own
files and fills again (a step that prunes preloaded images or browsers, for
example): at most `free_disk_gb`, `swap_mb` and the image's used space
together, and never more than `image_disk_gb`, which a job that removes its
reserve with sudo can reach. Each VM's directory also holds its console
log, which the controller caps at 16 MiB however much the VM prints. So
`state_dir`'s filesystem needs that much for every VM at once, plus up to
three images while a rebuild runs. With `disk_budget_gb` set, each VM is
charged the most its disk can grow to, its image's disk (`image_disk_gb`, or
the image's own size if it was built bigger), and no more VMs start than the
budget holds; the console log's 16 MiB isn't counted. Left at 0, nothing stops VMs filling the filesystem, so
`check` and the controller at start warn when the most VMs the budgets
allow, each at its image's disk, plus room to rebuild the images, is more
than `state_dir` has free.

Image builds (weekly, about 4 vCPUs and 8 GB for a quarter of an hour or
more) run outside the budgets: their downloads and conversions at low
priority, and their VM with the job VMs.

### Sizing pools like GitHub-hosted runners

Give a pool the size of the GitHub-hosted runner its workflows would
otherwise use, so a job that passes on one passes on the other: one sized
for more cores or memory than GitHub's can pass here and then fail there,
for example with pods that request more CPU than the runner has. GitHub's
standard Linux x64 runners
([reference](https://docs.github.com/en/actions/reference/runners/github-hosted-runners)):

| Repository | vCPUs | Memory | `cpu` | `memory_mb` |
|---|---|---|---|---|
| Private (what these runners serve) | 2 | 8 GB | 2 | 8192 |
| Public | 4 | 16 GB | 4 | 16384 |

The example pools use the private-repository size. For jobs that need more,
add a bigger pool under a name of its own, as GitHub does with its larger
runners.

Disk and swap are matched too. A job starts with 14 GB free on `/` and a
3 GB `/swapfile`, as on GitHub's `ubuntu-24.04`, which documents 14 GB of
storage for its standard runners. Two pool settings change them:

| Setting | Default | What it does |
|---|---|---|
| `free_disk_gb` | 14 | GB (10^9 bytes) free on `/` when the job starts; 0 leaves jobs all the image's free space |
| `swap_mb` | 3072 | the size of the VM's `/swapfile` in MiB; 0 means no swap |

The disk itself stays bigger. A job's disk is the golden image's virtual
size: `image_disk_gb` in `host.toml`, 80 GiB by default and at least 20,
which every build uses, the weekly rebuild and `install.sh`'s first build
included. (`build-image -disk-gb` builds an image of another size, which
jobs get until the next rebuild.) The image's own files use part of it:
about 4 GB, and about 15 GB with Node.js, a lockfile's npm packages,
Playwright's browsers and a dozen container images [preloaded](#preloading).
Before the runner starts, the VM makes its swapfile, then holds the space
above `free_disk_gb` in a root-owned, immutable file,
`/var/lib/eph-reserve/reserve`. ext4 allocates it without writing it, so it
costs the host no disk, and whatever the image preloads, jobs start with the
same free space. The VM's console log says what jobs find free and what it
reserved, on its `EPH-RESERVE` line. A disk that's already short of
`free_disk_gb` isn't refused: the line says `short=` and by how many bytes,
and the job runs with what there is.

A pool sized like one of GitHub's larger runners needs a larger image disk
too. GitHub's `ubuntu-24.04-large` with 4 vCPUs and 16 GB starts a job with
about 90 GB free, so a pool matching it has `free_disk_gb = 90`. An image's
filesystem is about 4.5% smaller than its disk, and the swapfile and the
image's own files come out of it too. So with an image using 15 GiB,
`image_disk_gb = 120` leaves about 96 GiB (103 GB) free after a 3 GiB
swapfile: the 90 GB, and about 13 GB more for the image to grow into.
Raising `image_disk_gb` takes effect when the images are rebuilt.

Each build records beside its image what it left free, in
`images/<name>.free`. `check` prints each pool's two settings, and warns
about a pool whose image can't leave `free_disk_gb` free once the swapfile
is made, or which was built before images had the reserve, and needs a
rebuild for it. It also warns about an image whose disk is smaller than
`image_disk_gb`, which a rebuild changes. A job with sudo could still remove
the reserve, as it could free space on GitHub's runner: it's there to make
jobs alike, not to confine them.

## Pools of several sizes

Jobs differ: a lint step needs 2 vCPUs and a few GB, a browser suite or a
cluster in Docker much more. Give each size a pool of its own, and each job
the smallest that suits it. The pools share the host's budgets, so small
jobs fill the room a big one leaves, and the hold (see
[Capacity](#capacity)) makes sure a big one still gets its turn.

One label per size, shared by every host that serves it, lets a workflow
name a size without naming a host. A pool's `name` is its scale set's, which
two controllers can't share. End each pool's name in a short random suffix
per host, as in `acme-ubuntu-x64-small-7c1e`, not in the host's name. Names
must be unique in a runner group, and a random suffix keeps the host's name
out of runner names and job logs. Give pools on different hosts the same
labels, and target the labels.

```toml
# deployments/acme.toml on one host; another host's names end in, say, -3f9a.
[[pool]]
name = "acme-ubuntu-x64-small-7c1e"
labels = ["acme-ubuntu-x64-small"]
image = "ubuntu-24.04"
cpu = 2
memory_mb = 4096

[[pool]]
name = "acme-ubuntu-x64-medium-7c1e"
labels = ["acme-ubuntu-x64-medium"]
image = "ubuntu-24.04"
cpu = 4
memory_mb = 8192
free_disk_gb = 32

[[pool]]
name = "acme-ubuntu-x64-large-7c1e"
labels = ["acme-ubuntu-x64-large"]
image = "ubuntu-24.04"
cpu = 4
memory_mb = 16384
free_disk_gb = 90   # needs image_disk_gb = 120; see "Sizing pools like GitHub-hosted runners"
```

```yaml
jobs:
  lint:
    runs-on: acme-ubuntu-x64-small
  e2e:
    runs-on: acme-ubuntu-x64-large
```

Each pool asks GitHub only for the jobs it can start, plus its next one, so
a job for a size that's full on one host can still go to another.

**A label isn't a security boundary.** It picks a size, not who may use it.
Every repository the runner group admits can name any of its labels in
`runs-on`, and any runner registered in the group can claim any label
(anyone with the GitHub App's key can register one), so jobs that need
separation use a separate runner group, and with it a deployment of their
own. And as everywhere here: [never let public repositories use these
runners](#security-model).

When a pool has labels, the controller registers those labels alone, so the
pool's name is not one of them. A pool with no labels has its name as its
only label. Workflows target labels, never a pool's name. This is routing,
not separation.

## Preloading

Jobs that set up Node.js, install a lockfile's npm packages or Playwright's
browsers, or pull the same pinned container images, download them again in
every job, since every VM starts from the golden image. List them in
`/etc/ephemeral-runners/preload.toml`, and every golden image this host
builds comes with them:

- **Node.js:** each version is unpacked in the runner tool cache
  (`/opt/hostedtoolcache`), where `actions/setup-node` looks before
  downloading, as it would cache the version itself. A major version
  (`"24"`) takes its newest stable release at each build, from the manifest
  `setup-node` picks from; the download is checked against nodejs.org's
  checksums.
- **npm packages:** a lockfile's tarballs go in the runner user's npm cache
  (`~/.npm`), where `npm ci` finds each by its integrity before downloading.
  The build fills the cache with `npm cache add`, which runs no package
  scripts, using the npm of the newest Node.js preloaded, and keeps either
  every package or none.
- **Playwright:** each version's browsers go in the runner user's
  `~/.cache/ms-playwright`, where Playwright looks by default, so jobs need
  no settings. Their system packages are installed, as
  `playwright install-deps` would install them.
- **Container images:** pulled into the image's Docker, each pinned by digest.

Generate the file from your repositories' own pins rather than copying them
by hand. Run this on any machine with a checkout and Go:

```bash
go run github.com/KnobanLabs/linux-ephemeral-runners@develop preload-config \
  package-lock.json .nvmrc compose.yaml > preload.toml
sudo install -o root -g ephrunner -m 0640 preload.toml /etc/ephemeral-runners/preload.toml
sudo -u ephrunner ephemeral-runners check        # checks it with the rest of the config
sudo systemctl start ephemeral-runners-images    # or wait for the weekly rebuild
```

`preload-config` reads:

- the Node.js version from a `.nvmrc` or `.node-version`, when it's a major
  or exact version (`24`, `v24.11.1`); for anything else, such as `lts/*`,
  it stops and asks you to set `node` by hand;
- from a `package-lock.json`, the Playwright version, and the packages
  `npm ci` would download on the VMs: those from `registry.npmjs.org` with a
  SHA-512 integrity, leaving out links, bundled packages and those for
  another platform than Linux x64 with glibc. They need a Node.js version
  too; without one it leaves them out and says so;
- every `name@sha256:<digest>` image reference from any file you give it.

Edit the result as you like; `preload.example.toml` lists every setting. Run
it again when those pins change.

**A list that falls behind costs time, never correctness.** A job whose pins
differ downloads what it needs, as it would without preloading:

- `setup-node` uses a preloaded Node.js only for a version spec it
  satisfies. A job that asks for an exact version the image lacks downloads
  it.
- A job that asks for a range, such as `24`, gets the newest version in it
  that the image holds, as on GitHub's hosted runners, which preload Node.js
  too. To always get the newest release, set `check-latest: true`:
  `setup-node` then looks the version up first and downloads it if the
  image's is older.
- `npm ci` reads a package from the cache only under the integrity its
  lockfile gives. A package that isn't there, or whose bytes differ,
  downloads, so a changed lockfile only means its new packages download.
- Playwright reuses a browser only when its revision matches and its download
  completed.
- Docker finds an image locally only under the digest the job asks for.

A job that restores `~/.npm` from the Actions cache (`setup-node`'s
`cache: npm`) still works, over the preloaded one, but it downloads that
cache again; a job on these runners can leave it out.

Each item is best effort. One that fails, or takes over 15 minutes (20 for
all items together), is left out of the image. Node.js and the npm packages
go first, since they take the least time and help the most jobs. The build
log has each item's time on its `EPH-PRELOAD-TOOK` line. A mistake in the
file itself never stops the controller, which doesn't read it; `check` and
image builds report it. The image service's log
(`journalctl -u ephemeral-runners-images`) and the build log
(`images/<name>.build.log`) say which items were left out.

Each build records what its image preloads beside it, in
`images/<name>.preload`. `check`, which `install.sh` runs too, warns about
each image that doesn't preload what `preload.toml` lists now: one built
before the file was installed or last changed, or one whose build left an
item out. An image without a record, such as one built before builds kept
them, counts as preloading nothing until it's rebuilt.

**Whatever you preload is in every job's VM**, for every deployment on the
host. Preload only public things. The build has no registry credentials, and
nothing it pulls should need any.

### What preloading costs

Measured in one image build on a 16-core host (a build's VM always gets 4
vCPUs), preloading Node.js 24, a lockfile's 832 npm packages, Playwright's
three browsers and 15 container images. The build took 15 minutes 46
seconds, and the image uses 15.5 GiB of disk (`qemu-img info`'s disk size).
Most of the build is the provisioning every image gets, with or without
preloading: the first item started about 13 minutes in. The items took 2
minutes 33 seconds of their 20-minute total:

| Item | Time | Size in the image |
|---|---|---|
| Node.js 24 (24.22.3) | 2 s | about 220 MB unpacked, from a 32 MB download, measured outside a build |
| 832 npm packages | 21 s | 245 MB of npm cache |
| Playwright 1.63.0: Chromium, Firefox, WebKit | 50 s | not measured on its own |
| 15 container images | 80 s, 2–22 s each | not measured on its own |

So Node.js and the npm packages add about 0.47 GB to an image and under half
a minute to its build. Times depend most on the connection, including to
Ubuntu's archive; a build's own are on its `EPH-PRELOAD-TOOK` lines. The
same image, built on a second host the same day, took 45 minutes of a
build's 70-minute limit: its main `apt-get install` downloaded from
`archive.ubuntu.com` at 75 kB/s for 33 minutes, where the first build took
5 seconds. The first build had crawling downloads too, at other steps, so
neither time is a best case. The second build's items took 4 minutes 37
seconds of their 20 minutes: Node.js and the npm packages 22 seconds, and
the slowest, Playwright's browsers, 177 seconds, most of it slower apt
downloads for their system packages.

## Operating

```bash
journalctl -fu ephemeral-runners                          # controller log
sudo ls /var/lib/ephemeral-runners/vms                    # one directory per live VM
systemctl list-units 'ephemeral-runners-vm@*'             # one unit per running VM's QEMU
sudo -u ephrunner ephemeral-runners check                 # config, keys, images, VM user, budget
sudo systemctl restart ephemeral-runners                  # restart
sudo systemctl start ephemeral-runners-images             # rebuild images now
sudo ./scripts/install.sh <path/to/deployment.toml>       # add a deployment or apply changes
sudo ./scripts/remove-deployment.sh <name>                # retire one deployment
sudo ./scripts/uninstall.sh [--purge]                     # stop serving everything
```

**Updating:** `git pull` in the repo, then `sudo ./scripts/install.sh`.

**Changing a deployment:** edit its config and rerun `install.sh` with it.
That restarts the controller, which reads its config only when it starts, so
see _Stopping gracefully_ below first. VMs started after the restart get the
new pool sizes.

**Changing what images preload:** replace `preload.toml`, then rebuild the
images. New jobs use them once they're built; see [Preloading](#preloading).
Until then, `check` names each image still to rebuild.

**Stopping gracefully:** stopping or restarting the controller destroys
running jobs' VMs at once. With `drain_timeout = "0s"` (the default) the
controller does it itself, and under the systemd unit a longer
`drain_timeout` doesn't help yet either
([#12](https://github.com/KnobanLabs/linux-ephemeral-runners/issues/12)).
To apply a change without killing a job, stop the controller while no VM
exists, then install:

```bash
sudo -v    # so a failed password can't end the wait below early
until [ -z "$(sudo ls -A /var/lib/ephemeral-runners/vms)" ]; do sleep 10; done
sudo systemctl stop ephemeral-runners    # at once: jobs now wait in GitHub's queue
sudo ./scripts/install.sh <path/to/deployment.toml>   # its restart starts it again
```

If `install.sh` stops at its check, it hasn't installed the deployment files
yet, and `sudo systemctl start ephemeral-runners` brings the controller back
with the config it had. This needs `min_idle = 0` in every
pool, where a VM exists only while a job waits for it or runs on it. A host
whose `vms/` never empties can't yet take a change without killing a job.

## License

[MIT](LICENSE). QEMU, Ubuntu, the GitHub Actions runner and the packages in
the images have licences of their own.
