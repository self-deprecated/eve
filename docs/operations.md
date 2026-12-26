# Operating Eve: Simulator lifecycle

For installation and normal server operations, see [setup](setup.md). This page describes
Simulator ownership, timed borrowing, cleanup and activation.

## Simulator lifecycle

Eve owns only devices it creates for `check` with `check.test: true`, in both server jobs and
`eve run check`. Generic Simulator builds do not boot a device. TestFlight archive/export and
its parked App Store Connect watchers do not own Simulators. The physical `device` pipeline
selects a physical iPhone via CoreDevice, never a Simulator. `exec` runs arbitrary repository
commands (including screenshot scripts), and `pre` commands can run for any verb: devices
those scripts create are outside this registry. Those scripts must explicitly shut down their
owned devices on success/failure/cancellation; a successful Eve job alone does not establish
device ownership. Shared devices need coordination with their actual owner, as described below.

### Warm devices

Checks share one booted **warm** device per device type and runtime (design §6.5 says why).
Eve records a new one's exact UDID, original name (`eve-warm-<job>`) and job in the `simulators`
table of `<dataDir>/eve.db` **before booting it**. Before each later check it checks the device
against a fresh inventory (same UDID and exact name, `Booted`, or `Shutdown` and then booted),
uninstalls every app iOS did not ship and resets privacy permissions and the keychain. It never
erases it. `eve simulator list` shows it as `warm(<n> checks)`, with the latest check as its job.
A device that fails any of that, is borrowed or protected, or has served 50 checks is
**retired** and replaced by a new one; so is the device of a check that failed for a reason
other than a compile error or failing tests, and one unused for 6 hours (at the once-a-minute
sweep), unless `prepareWithin` is longer: that keeps one for the next check.

While idle, the server **prepares** a device if the last check to use one did so within
`prepareWithin`: it boots or replaces it before a check needs it (design §6.5 has the policy).
`eve simulator list` shows it as `prepared(<n> checks)` until a check takes it, and names it `eve-warm-after-<last job>`. A retired device is released and shut down at once, then follows the rest of this
lifecycle like any other. A create/registration failure may leave a stopped, unregistered device
for manual review; Eve never boots it.

Retirement (including after a failed boot) attempts **shutdown**, preserving installed apps,
data and the device definition; a cancelled check or a server stop leaves the warm device
booted. Shutdown
uses a cancellation-independent deadline (default 30 seconds; the command runner can then take
up to 20 seconds to kill its process group). Teardown waits for brief borrow-lock contention
within that same deadline. Both LaunchAgent definitions allow 240 seconds for graceful exit, including the
maximum configured cleanup deadline and build/HTTP drain. A failed shutdown leaves the
released lease pending for the sweep and never changes a check's outcome. `eve simulator list`
retains the last error and JSON includes the release and last-attempt times.

The server checks pending cleanup at most once a minute, while a slot is free and it can acquire
the same host lock used by `eve run`. Queued jobs start meanwhile; when a check wants a device,
cleanup stops after the device it is on and continues a minute later. After the idle timeout, it retries only explicitly released leases.
Startup recovery waits for that lock without restarting the server or interrupting `eve run`;
the wait ends promptly on server shutdown. Recovery stops Eve's recorded orphaned process groups and
requeues/finishes interrupted jobs before cleanup can release their abandoned leases. Those
leases get a **new full idle period**, starting at recovery, rather than an age calculated from
before the crash. Terminal jobs' stale process-group bookkeeping does not pin their leases;
unrecovered/running jobs retain theirs, and no sweep stops the device of a job that has yet to
end, a requeued one included. `eve run` attempts pending
cleanup once before its job but has no background timer after exit; ongoing retries require
`eve serve`. A busy worker can delay cleanup beyond the timeout.

Each attempt rechecks the recorded UDID and exact name against a fresh inventory. Renamed,
missing, malformed or unknown-state inventory is left for review, with an error rather than
an inferred shutdown. Already stopped devices settle without a shutdown command. Once
shutdown succeeds, the record settles permanently: a later boot by a human or another
workflow does **not** cause Eve to shut it down again. Eve never adopts devices by name,
never runs `shutdown all`, and never erases a Simulator's contents; the only data it removes
from a device it keeps is a warm device's apps.

### Deleting settled devices

Each test device takes one to several gigabytes, and before warm devices a busy host created
dozens a day. Eve therefore **deletes** a settled device `deleteAfter` (default 2h) after its shutdown settled,
during the same once-a-minute sweep, and the device of a job that **succeeded** at the next sweep:
a passing run leaves nothing to inspect. (With 12h, 2026-11-28: 50 devices held 107 GB, the
disk fell to 7 GB free, and fresh Simulators stopped booting within `bootstatus`'s 4 minutes.) Deletion applies only while the device is provably still
Eve's: the recorded UDID and exact name are in a fresh inventory, it is `Shutdown`, its last
boot is not after the settle time, and it is not in `protectedDevices`. The last boot is the
inventory's `lastUsedAt` (CoreSimulator sets it at boot, not shutdown) or, on older Xcode
releases, `lastBootedAt`. A device that was booted after cleanup (now or since), renamed, or
reports an unreadable boot time is kept
for its new user or for review: `eve simulator list` shows why, and it is never retried as an
error. A device already missing from the inventory, for example deleted by hand, is recorded as
deleted without a command. A failed `simctl delete` is logged as `Simulator cleanup deferred` and
retried on the next sweep. Deleted records stay in `eve.db` with `deletedAt` and list as
`deleted`. A newer `eve` (such as the fast-lane CLI) migrates `eve.db` the
first time it opens it, so an older `eve serve` still running can settle devices without a settle
time; each sweep starts their grace period at their recorded shutdown. `eve doctor` warns when
the server's build differs from the client's: on the build Mac, that means `eve serve` has not
been restarted on the newly activated eve and lacks its fixes. `deleteAfter: 0s` keeps stopped devices indefinitely, passed jobs' too. Devices created by
`exec`/`pre` scripts and shared devices are never deleted by Eve.

### Configuration and borrowing

Server-side `server.yml` (not an uploaded eve.yml):

```yaml
simulators:
  idleTimeout: 15m          # default; 0s disables automatic retry/recovery, not job teardown
  shutdownTimeout: 30s     # default; 1s–2m (omitted or 0s uses the default)
  maxLeaseDuration: 1h     # maximum requested time per acquisition/renewal; 0s uses 1h
  deleteAfter: 2h          # default; delete settled, still-stopped devices (passed jobs' at once); 0s keeps them
  prepareWithin: 6h        # default; boot one ahead this long after the last check (longer also keeps it booted); 0s never
  protectedDevices: []     # operator-only indefinite exclusions, independent of agent leases
```

Through home-manager these are `services.eve.settings.simulators` with the same fields; for
example `idleTimeout = "15m"; maxLeaseDuration = "1h"; deleteAfter = "2h";`. The maximum must be at least one second.
Each new request is checked against this server setting. Reducing it applies to new grants and
renewals; an already granted deadline remains valid until its advertised expiry.

New Eve test devices are exclusive to the test job. Eve cannot observe every T3 Device panel,
agent-device session, Indentured session or human interaction atomically. **Before borrowing
an Eve-tracked device**, acquire a timed borrow lease on Quartz and wait for the Eve job to
finish before driving it. Borrowing does not cancel or pause that job:

```bash
eve simulator list                         # host-local; add --json for expiry/status fields
eve simulator renew <exact-udid> --for 30m --json
# Use it through T3 Device / agent-device / Indentured / Simulator.app.
eve simulator renew <exact-udid> --for 30m --json   # renew before the previous expiry
# When finished, end the borrow lease early (optional; expiry also ends it):
eve simulator release <exact-udid>
```

`renew` both acquires and renews a lease. `--for` is required, must be at least one second and
must not exceed `maxLeaseDuration` (default one hour). Excessive requests fail and report the
maximum; Eve never silently grants less time than requested. Success returns the exact UTC
`leaseUntil` and `maxLeaseDuration`; `list --json` includes `leaseUntil` and `leaseActive`.
Each renewal replaces the deadline with **now + requested duration**, rather than adding time
to the old expiry. Repeating a renewal cannot stack hours past the per-request maximum; a
shorter requested duration can shorten the deadline. Leases persist across restart with the
same absolute expiry. There is one borrow lease per device: one agent/wrapper must coordinate
its renewal and release rather than treating it as a reference-counted lock for independent
borrowers.

For example: renew for 30 minutes at 12:00; the deadline is 12:30. Renew for 30 minutes at
12:25 and the deadline becomes 12:55. If the agent disappears, the lease expires on its own.
Stop using the device before the current deadline unless another renewal has succeeded.
Renewal/release is serialized against shutdown; if cleanup is in progress the command fails
with `simulator lifecycle busy`. Rejected requests leave the old deadline unchanged. If the
command's output is lost, check `list --json` before relying on a grant. The commands
do not boot a device, and unknown UDIDs are never adopted. Renewal rejects settled cleanup
records, since Eve no longer manages those devices' power state.

Expiry or explicit `release` removes the borrow hold; the normal job/idle conditions still
apply. During idle sweeping, a released job's device is eligible at the later of
**job release + idleTimeout** and **leaseUntil**, whenever the worker is free. Expiry does not
add another full 15-minute grace period if the job was already idle. Explicit release clears
the deadline without resetting the job's idle timestamp, so an already-idle device can be
shut down on the next sweep. A borrow lease expiring during an active Eve job never interrupts
that job; its separate job lease ends only when execution stops. Disabling idle cleanup also
disables automatic cleanup after borrow expiry; explicit job teardown still runs.

`protectedDevices` remains an explicit operator opt-out: agent renewal/release cannot remove
that exclusion. If upgrading a database from the earlier indefinite-pin implementation, old
pins are retained as `legacyProtected`/`legacy-protected` so an upgrade cannot silently shut
down a device somebody still uses. The operator must explicitly convert each such pin with
`renew --for ...` or end it with `release`. New commands cannot create indefinite pins;
`protect` and `unprotect` have been replaced by `renew` and `release`.

### Shared host boundary and activation

The five previously reported Quartz devices (iPhone 17 Pro, iPhone 17, two ScreenGate
Screenshots devices, and BodyDiff Screenshots) are **not enrolled** by this change. Neither are
legacy `eve-` devices without a registry row. Their boot duration, process count and memory
usage do not prove that no person or service is using them. Review their actual owner before
any separate manual shutdown; no diagnostic shutdown is required to validate this change.

General idle shutdown for those workflows belongs in a separate **mono-nix host integration**,
coordinated with their owners. It needs exact device ownership, renewable borrow leases and
non-expiring active-job leases from T3 Device/agent-device, Indentured and screenshot wrappers,
explicit release at completion/failure/disconnect, crash reconciliation, and a human opt-out
before shutdown.
Idle expiry of a session must use that owner's real activity signal. Do not infer inactivity
from low CPU, process command lines, old `lastUsedAt` or absent Eve jobs. Indentured's managed
session documentation already describes its own session idle/lifetime/teardown contract;
Eve does not query or override that authority. Uncoordinated borrowing of a pending Eve device
without a valid borrow lease is unsupported; leave shared devices outside Eve's registry.

On Quartz, the installed CLI is in the Nix profile and `~/.config/eve/server.yml` is a
home-manager symlink. After reviewing/merging this change, the operator must update the Eve
input/package used by mono-nix, build it, and perform the normal home-manager activation and
Eve LaunchAgent restart **when builds are idle**. Back up `eve.db` using the normal SQLite
backup procedure before first start; startup adds the ownership table automatically. Do not
edit the generated config symlink. This source change does not activate the package, restart
the service, or operate any existing device. No reboot or signing/secret change is needed.

For source verification, use `nix develop --command go test -shuffle=on -count=1 ./...` and
`nix develop --command go test -race ./internal/simulator ./internal/store ./internal/pipeline ./internal/queue ./internal/cli`.
These tests use fake Apple tools and temporary databases, including cancellation, boot and
shutdown failures, crash recovery, busy locks, timed renewal/expiry, server duration caps,
legacy-pin migration and later external boots.
After activation, observe the registry and a normal authorized check job's cleanup result;
live CoreSimulator behavior is not attested by the fake-tool suite.
