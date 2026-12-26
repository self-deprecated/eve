# Changelog

## Unreleased

### Hung checks give their slot back
- A check that builds and tests for more than an hour is stopped and fails with `check.timeout`,
  as `exec` already did with `exec.timeout`. The Simulator it hung on isn't used again.

### A Simulator ready before the check needs it
- An idle server boots the Simulator the next check will want, or replaces one used for 50
  checks, instead of leaving that to the check. It does so only if a check used one within
  `simulators.prepareWithin` (default 6h; `0s` turns it off), one device at a time, never while a
  job is queued or running, under memory pressure or on battery. A check that arrives meanwhile
  takes the boot over.
- It boots at background priority, so that other jobs go first. Nothing stays booted longer than
  before, unless `prepareWithin` is set to more than 6h: then one device does.

### Simulators after a macOS update
- iOS runtimes before 27 need a dyld shared cache that macOS updates and new runtimes leave missing.
  Without it a Simulator took minutes to boot, or failed the check at the 4-minute limit with a hint
  about memory. A check now builds the missing cache first and says so; the server does it while
  idle. If the build fails, the check goes on as before. `eve doctor --host` shows the state, and
  the hint of a boot that never finished names a missing cache.

### The right Simulator runtime when two have one version
- Xcode 27 can list two runtimes of the same iOS version, one of them for a single special iPhone,
  in either order. A check took the first, so it could fail with `simulator.unavailable` for the
  device type eve.yml names, or test on the odd device. It now takes the runtime that offers the
  wanted type, then the one with the most device types.

### Cancelling a job that waits for the phone
- `eve cancel` on a `device` job in `waiting_for_device` ends it. The job used to stay as it was:
  `eve wait` hung until a second cancel, and the next server start installed the app after all.
  Ctrl-C ends a waiting `eve run device` too.
- Jobs cancelled that way before this update still count as waiting. Cancel them again before
  updating, or the server's next start installs them.

### Jobs end even if the disk was full
- When the database can't record that a job ended (a full disk), the server tries again until it
  can, at most 15 s after there is space. Such a job used to stay `building` forever, and
  `eve wait` with it, until the server restarted. A TestFlight upload that worked is followed, not
  reported as failed, and queued jobs stay queued.
- Cancelling a TestFlight job just after its upload stops eve from following the build. Its watcher could
  go on with the cancelled job.

### Quicker recovery after a crash
- A server that died with several jobs running stops their leftover processes side by side at the
  next start. Jobs resume after at most 20 s, not 20 s per leftover that ignores the interrupt.

### No 10 s wait after a script that leaves something running
- When a `pre` or `exec` command exits but a process it started still holds its output (`metro &`,
  `log stream &`), eve stops waiting once that output has been quiet for 2 s, or 0.5 s if the
  process left the command's process group. It used to wait 10 s; that is still the limit for one
  that keeps writing. **Such a process's output after a longer silence is no longer in the log.**
  It is left running as before.
- Everything the command itself wrote is kept however slowly the log is written. Up to 64 KB could
  be lost when writing took longer than those 10 s.
- Cancelling a job no longer waits up to 10 s for a background child that ignores SIGINT, as a
  shell's `work &` does: it is killed once only such processes are left. One that handles SIGINT
  keeps its time to clean up.

### Job lists stay fast as history grows
- `eve status` and `eve jobs` read only the jobs they show, through new indexes in `eve.db`,
  instead of reading and sorting every job ever run; a job's deliveries, a new check looking for
  older ones to replace, and restart recovery no longer read the whole history either. Results and
  their order are the same. The first start after the update adds the indexes: under a second of
  CPU for 50,000 jobs. An older `eve` can still open the database.
- A migration and its schema version now commit together, so an interrupted start or two eves
  opening an old database at once can no longer leave one that refuses to open.

### Faster `eve pending`
- `eve pending` asks the server about up to 8 jobs at once instead of one after another, and
  marks everything it showed as collected in one ledger write instead of one per job. With an
  unreachable server it gives up after one timeout instead of one per job. The output is the same.

### Large logs
- The server streams a job's log instead of loading it, and finds `?tail=N` by reading back from
  the end of the file: `--tail 100` of a 20 MB log allocated 67 MB, now 0.2 MB. A tail after a
  line over 4 MB returned the wrong lines; it returns the last ones.
- `eve logs` prints the log as it arrives, however long that takes; it gives up only after a
  minute without data. It used to stop at 60 s in total with no output, and to cut logs at
  32 MiB without saying so. A log cut short is now an error (exit 69) after the part that came.

### Compressed responses
- The server gzips job lists, results, logs, size reports and build lists of 1 KB or more: 4 to 8
  times fewer bytes. Existing clients already accept it. Requests to a loopback address, events,
  artifacts and source uploads are answered as before.

### Faster, surer reconnects while waiting
- `eve wait` and `eve submit --wait` reconnect when a connection that delivered heartbeats goes
  45 s without any bytes (three missed heartbeats). A connection that died silently used to hang
  the wait. One that has not yet delivered a heartbeat on time, as behind a proxy that buffers
  them, gets 10 minutes.
- The first three retries come within about 60 ms each; then delays grow from 1 s to 30 s as
  before, now jittered. They start over after any stream that lasted 15 s or brought an event.
  Drops during a quiet phase used to add up to a 30 s delay after the job had finished.
- The server answers an event stream at once instead of with its first event or heartbeat, and
  ends event streams when it stops: a restart with someone waiting no longer takes 10 s, during
  which new submits were refused. Other requests still get those 10 s to finish.

### Webhooks: a dead host no longer delays the others
- Notifications go to different hosts side by side, still one at a time and oldest first for one
  host. Before, each delivery to a host that accepted but never answered held up every other one
  for 10 s. Retries, backoff and the 24 h limit are unchanged.

### Queued jobs no longer wait for housekeeping
- The Simulator sweep and the hourly retention pass run beside the queue instead of in it, so a
  queued job starts at once rather than after them (up to a minute when `simctl` hung). A check
  that wants a Simulator during a sweep waits for the device the sweep is on, not for all.
- Retention looks up only the jobs whose directories still exist, not every job ever finished.
- A job queued while `eve run` has the build Mac starts within about 0.2 s of its end, not up to 5 s.

### Build-number lookup reads only new builds
- A TestFlight job read every build the app has in App Store Connect to find the highest build
  number. Now only the first lookup does; it leaves a mark in the data directory, and later ones
  read newest uploads first, usually one request. If Apple's total does not match the mark, or
  the mark is missing or damaged, eve reads every build again.
- Jobs for apps with more than 10,000 builds no longer fail with `asc.error` at the page cap.

### Ready TestFlight builds are noticed sooner
- While App Store Connect reports at least half of the key's hourly allowance left, parked jobs
  are also checked between the regular polls (every 30 s, then 2 min), using at most a twentieth
  of the hourly limit. With one job parked, eve usually notices a ready build in 10 to 15 s.

### A check that already passed is not run again
- A `check` of the same tree and test groups as one that passed its tests for another checkout in
  the last 24 h succeeds at once, with `reused: <job id>` and a note that its tests were not
  rerun. Xcode, the Simulator runtime and device type, server.yml, the app's secret values and
  eve's version must all be unchanged; if one can't be read, the check runs. Failed, build-only and
  all-skipped checks are never reused, and an identical check that fails drops the earlier pass.
- Submitting again from the same checkout still reruns, and so does `--no-reuse`
  (`check.reuse: false` in eve.yml). A server restart forgets earlier passes. Older clients and
  servers keep working.

### Uploads send only what changed
- After a checkout's first upload, `eve submit` sends the files that changed instead of the whole
  tree: a one-line edit in a 3,200-file, 75 MB repository is 6 KB instead of 47 MB. The server
  rebuilds the archive and checks it is byte for byte the one a full upload would have sent;
  whenever that isn't possible, the client sends everything, as before. Old clients and old
  servers keep working.

### Uploads survive a bad link
- `eve submit` no longer hangs when the link goes silent during an upload, and no longer fails when
  the connection drops or the server restarts: it tries again up to three times, first asking
  whether the server has the archive after all. It gives up on a connection only after 90 s without
  progress (2.5 minutes for the server's answer), so slow links still have all the time they need,
  and loses at most 6 minutes that way in all.

### Incremental check and device builds
- `check` and `device` compile only what changed since the last build in the same derived data. They
  used to compile everything, because each job's source had a new path and new file times. Each derived
  data directory now has one source directory beside it (`derived/<app>/<verb>.work/src`), and a file
  that is the same byte for byte keeps its time. TestFlight archives still compile everything.
- Everything compiles again after a build that was cancelled or killed. The derived data is emptied
  when Xcode, the app's server settings or a secret changed, after a restart, and once a day. A
  failed incremental build is repeated without the last builds' output unless its errors are all in
  changed files. Events and an `incremental` note in the result say what happened.
- `incremental: false` in server.yml, for all apps or for one, turns it off.
- Before each build eve compares the new source with the last one, byte for byte. That is 2-3 times
  faster for apps with tens of thousands of files (`node_modules`, `Pods`), and the last source is
  removed while Xcode builds instead of before.
- A job no longer builds in its slot's derived data, but in whichever of the app's free ones was last
  built from the same checkout, or else last built. No job waits for it.
- Checkouts of one app that take turns each keep their derived data: up to `derivedDirs` (server.yml,
  default 4) directories per app and verb. None is added with less than 40 GB free, and the extra ones
  go after a week unused, or with less than 20 GB free.
- Script phases see `EVE_JOB`, the job's id.
- xcodebuild keeps the same `TMPDIR` from job to job while only Swift code changes. A new one for
  every job made it resolve every Swift package and plan the whole build again.
  Commands in eve.yml still get a directory of the job's own.
- `jobs/<id>/src` no longer exists for `check` and `device`.

### Quick exec commands
- `exec.skipPrepare` in eve.yml lists commands that need no generated project (a click on the
  phone, a screenshot). They run as soon as the source is unpacked, without XcodeGen and `pre`,
  which every exec otherwise repeats. Unlisted commands are prepared as before. Update the server
  and clients before adding the key: older ones refuse an eve.yml with a key they don't know.

### Uploads unpacked once
- An upload is unpacked straight into the job's workspace. It used to be unpacked, then copied: a
  cheap clone on APFS, but every file written twice on other filesystems.
- A crash while the workspace was being made could leave part of the source, which the resumed job
  then built. It is now made in `src.tmp` and renamed to `src` once whole. A job an older server
  left unfinished is resumed from its complete `unpacked` copy.
- Unpacking reuses one copy buffer instead of allocating one per file.

### Checks without tests build for one architecture
- On an Apple silicon build Mac, a check without `check.test` builds for arm64 only. It used to
  compile everything twice, the second time for Intel Simulators. An app with a target that
  excludes arm64 is built for every architecture, as before; `check.allArchs: true` in eve.yml asks
  for that directly (it needs a server that knows the key).

### Failed exports reported at once
- An export that fails with an error eve doesn't know ("No profiles for … were found") no longer
  waits 10 minutes for App Store Connect, exports again and waits 10 more, holding a slot, when
  Xcode's own distribution log proves it stopped before the upload step. eve asks Apple once and
  reports the failure. Anything less certain (a dropped network, a killed tool, a restart, a log
  that names no step) is reconciled as before.

### Jobs side by side; the phone one at a time

- The server runs `slots` jobs at once (server.yml, default 2) instead of one. Each slot builds
  in derived data of its own (`derived/<app>/<verb>`, then `-2`, `-3` …), and a check takes a
  warm Simulator no running check has, so the warm pool grows to as many as run at once. Exec
  scripts already make their own Simulators.
- Only one job at a time uses the paired iPhone: `device`, and `exec` with `--phone` or naming a
  script listed in eve.yml's `exec.phone` (CarPlay, on-device tests). A phone job waits for the
  phone while others pass it. After one ends, the same checkout keeps the phone for
  `device.hold` (default 5m), so its next phone job (another CarPlay step, a few clicks) goes
  before other checkouts'; nothing to lock or release. After a `device` job, which starts no
  session, it keeps the phone for a minute at most.
- The server holds the host lock while any job runs and gives it up when idle, as before, so
  `eve run` and the server never build at once. Simulator cleanup runs while slots are busy and
  leaves running jobs' devices alone.

### Shorter check queues
- `check.groups` in eve.yml splits a scheme's tests into groups. `default` runs on every check;
  the others run when asked: `eve submit check --tests ui` (or `all`). A group is a test plan
  and/or `only`/`skip` test identifiers. Groups run in order on one Simulator and stop after the
  first that fails; `tests.groups` and `tests.notRun` say what ran.
- Each submit names its checkout (a random machine id in `~/.config/eve/machine-id` plus the
  repository root; `EVE_WORKSPACE` overrides it). A new check cancels the same checkout's older
  checks that are still queued, with `supersededBy` in their result; `--no-supersede` keeps
  them. Other checkouts' jobs are never touched.
- A check of the same tree and test groups as another checkout's queued or running check joins
  that job instead of running twice. The server already meant to do this (§5.4), but the CLI's
  always-present idempotency key bypassed it. `check.reuse: false` in eve.yml, and `--reuse` /
  `--no-reuse`, decide.
- API level 3: this client refuses older servers. Update the build Mac first.

### Warm Simulators
- Checks share one booted Simulator per device type and runtime instead of creating one each.
  Before each check eve uninstalls every app iOS did not ship and resets permissions and the
  keychain. A new device's first-boot setup took four to five of Quartz's eight cores for about a
  minute during every check's compile (load average 86). The device is replaced when it cannot
  be reset, after 50 checks, after 6 h unused, or when a check fails for a reason other than a
  compile error or failing tests. Failed checks no longer keep their device for borrowing.

### Simulator retention, tighter
- A passed job's Simulator is deleted at the next sweep, and others after `deleteAfter`, now
  2h by default (was 12h). On Quartz, 12h kept 50 devices and 107 GB; with the disk at 7 GB
  free, fresh Simulators timed out booting and checks failed `simulator.unavailable`.
  `deleteAfter: 0s` still keeps every device.

### Apps without a server.yml entry
- `otherApps` in server.yml: with `allow: true`, any app name builds with the settings under it,
  and its bundle id is `bundleId` with `{app}` replaced by the name. Adding an app is then an
  eve.yml change only. Listed apps keep their own entry. `GET /v1/apps` (and `eve apps`) adds an
  entry named `*`, which the client uses to judge an unlisted app's verbs.

### Simulator retention
- Delete settled test Simulators `simulators.deleteAfter` (default 12h) after their shutdown,
  in the once-a-minute sweep. Only devices still matching the recorded UDID and exact name,
  stopped, not booted since cleanup and not protected are deleted; adopted or renamed devices are
  kept with a note. `0s` keeps them. `eve simulator list` shows `deleted`; JSON adds `settledAt`
  and `deletedAt`. Existing settled records count their grace from their recorded shutdown.
- Records settled by an older `eve serve` after a newer `eve` migrated `eve.db` (on the build
  Mac, the fast-lane CLI beside a server nobody restarted) had no settle time and were never
  deleted. Each sweep now gives them their recorded shutdown as the start of the grace period.
- `eve doctor` warns when the server's build differs from the client's at the same API level, so
  a stale `eve serve` no longer passes silently.

### Travel bridge
- `eve bridge on [--for 2h]` reaches the iPhone over Tailscale while it's on another Wi-Fi
  network, for a lease (at most `device.bridge.maxDuration`, default 12h), inside `eve serve`.
  A device job waiting for the phone carries on once it's on. `off` and `status`;
  `GET/POST/DELETE /v1/bridge`.
- eve remembers the phone's Bonjour advert whenever it's on the build Mac's network and
  republishes it with the Mac's own address, relaying CoreDevice's connections to the phone's
  tailnet address on a port window that follows remotepairingd's log. The relay accepts
  connections only from the Mac itself.
- `on` checks a device call goes through (exit 69 if not). The phone is `device.bridge.phone`,
  `--phone`, or the only iPhone online on the tailnet. A lease survives an eve restart.
- CoreDevice 4 ("The tunnel connection failed") is `device.unavailable`/`connect_phone`, and the
  `connect_phone` hints mention `eve bridge on`. `doctor --host` reports the bridge and when the
  phone was last seen.

### Apple provisioning from the client
- `eve apple login` signs in to Apple (password and 2FA in the terminal) and caches Spaceship's
  session under `~/.config/eve/apple/` (0700/0600). `eve apple apps` and `eve apple keys` list
  App Store Connect apps and keys. `--password-doppler <project>/<config>/<SECRET>` (or
  `EVE_APPLE_PASSWORD_DOPPLER`) reads the password with the Doppler CLI instead of asking (through
  a one-minute read-only service token, so the secret can be restricted), and
  then also works without a terminal, ending needs_human (exit 78) if Apple wants a 2FA code.
- `eve apple app create <bundle-id> --name … --sku …` creates only what's missing: the app group,
  the bundle id with its capabilities, the App Store Connect record, then extension bundle ids.
  `--like` copies another app's capabilities (with settings) and app-group use; `--dry-run`
  reports the plan. Family Controls (Distribution) is copied like any capability. `--group`
  creates the internal TestFlight group with access to every build, and `--tester` adds a team
  user to it. `--name` and `--sku` are only needed when the record doesn't exist yet.
- `eve apple key create --name … --env sandbox|production|all --doppler <project>[/<config>]`
  creates an APNs key (team or topic scope) and stores `APNS_KEY_P8` (restricted), `APNS_KEY_ID`
  and `APPLE_TEAM_ID` with the Doppler CLI, keeping a 0600 rescue copy of the one-time `.p8`
  until it's stored.
- These run fastlane with an embedded Fastfile on the client; the server is unchanged. An expired
  session exits 78 with "run `eve apple login`". `eve doctor` notes when fastlane or doppler is
  missing. Design §20; trust note in §14.

### Expo apps
- eve.yml's `project.xcworkspace` builds a workspace (`-workspace`) for every verb: CocoaPods
  projects and Expo apps.
- eve looks for the project after `pre:`, so `pre:` can generate it (`expo prebuild`,
  `pod install`).
- server.yml's `path` appends tool directories (Node, CocoaPods) to every job's PATH, after
  Apple's. `doctor --host` checks they exist.
- `env.tool_missing` names a command a job couldn't find (`zsh: command not found: corepack`)
  and points at `path`.
- Expo/React Native is no longer a non-goal (design §18.10). docs/new-app.md has the recipe:
  the eve.yml, `ios.appleTeamId`, `ios.buildNumber: "$(CURRENT_PROJECT_VERSION)"`, and
  `EXPO_PUBLIC_*` values as server-side secrets.

### Simulator lifecycle
- Track exact UDID ownership before boot and hold a non-expiring job lease. Shut down on
  completion, boot/test failure, cancellation and graceful stop, preserving installed apps/data.
- Retry released/crash-recovered leases after a configurable idle period (default 15m). Borrow
  devices with `eve simulator renew <udid> --for 30m` and end early with `release`; renewals
  set a deadline from now, capped by server `maxLeaseDuration` (default 1h). Never adopt
  untracked devices by name or reclaim a device again after successful cleanup.
- Remove prefix-based orphan deletion. Recovery and cleanup respect the `eve run` host lock.
  Shared T3/Indentured/human device idle policy needs separate mono-nix coordination; see operations.

### Ready for release (2026-10-18)
- CI on Linux, macOS and Windows (vet, race-enabled tests, gofumpt, golangci-lint per GOOS, the
  Nix build and a GoReleaser snapshot). A `v*` tag releases archives for darwin, linux and
  windows, a Homebrew cask (`self-deprecated/tap/eve`) and a Scoop manifest. MIT licence.
- The client builds and runs on Windows: process groups, file locks and free space sit behind
  build tags (`internal/flock`), scripts keep their exec bit from git's index, and symlink
  targets are judged with slashes.
- Tests run off the Mac (they called `/bin/cp`, `/bin/sleep`, `/usr/bin/perl`). The rsync check
  refuses only a non-system rsync first on PATH.
- Classifier: CoreDeviceError 3002 / IXRemoteErrorDomain 6 (the connection dropped mid-install)
  is `device.unavailable`, so the device verb waits and retries. `upload.invalid_bundle` ends an
  "Invalid bundle" export at once instead of waiting out reconciliation and uploading again
  (Chaotic Order lost ~12 minutes to that), with the fix for iPad multitasking orientations.
- Redaction: the phone's CoreDevice identifier, UDID, serial number and ECID are redacted by
  value; the 40-hex UDID pattern needs an id label, so git hashes and certificate SHA-1s stay.
- Nix builds report `0.1.0+<rev>` in `eve version`.
- Messages, help and the skill say "the build Mac" instead of naming one host. Docs rewritten
  for anyone running eve: README, [setup](docs/setup.md), [configuration](docs/configuration.md),
  [adding an app](docs/new-app.md), [troubleshooting](docs/troubleshooting.md); PLAN.md is now
  [docs/design.md](docs/design.md).

## M1–M5 (2026-10-16 to 2026-10-17)

- `allowExec: true` at the top of server.yml lets every app run `exec`, without setting it per
  app.

### M5 start: retention, version skew, "no phone connected"
- Retention: a day after a job ends its directory keeps only `logs/`, `artifacts/` and the bundle
  manifest; after 30 days it goes, except a baseline's manifest. Uploads unused for 7 days go
  unless an unfinished job needs them. The worker applies it at most hourly. Quartz had 5.3 GB
  after ~30 jobs (1.5 GB of job directories, one 791 MB).
- Version skew: `/v1/version` reports an API level; `submit` refuses an older server with exit 69
  before uploading ("switch Quartz"), and `eve doctor` warns either way. Level 2 = apps list verbs.
  An older client meeting a newer server is fine.
- `device` says when Quartz can't reach the phone (CoreDevice 4000/4016, e.g. its Wi-Fi is off):
  `connect_phone` with "turn on its Wi-Fi on Quartz's network", instead of "asleep, locked, or not
  on the network; unlock it". A phone that is reachable but locked before the developer disk image
  is mounted (12040) is `device.locked` and asks for an unlock.

### M2 `device` and the rest of M3: `exec` and `eve artifacts`
- `eve submit device`: a development build for `generic/platform=iOS` (Debug, eve.yml's
  `device.configuration`, or `--release`), then install and launch with `devicectl` on
  `--device` (name or UDID), the app's or server's default, or the first paired iPhone. The build
  needs no reachable phone; install and launch then run straight away, as the old scripts did.
  Only an install or launch refused because the phone is locked (`device.locked`) or unreachable
  (`device.unavailable`, now also devicectl's "A connection to this device could not be
  established" and, from the first live run with a locked phone, CoreDeviceError 4016 "not able to
  fulfill the requested usage assertion requirements" on install, and 12040 "The developer disk
  image could not be mounted", which CoreDevice explains as "the device was still locked") puts the job in `waiting_for_device` once and retries every 5 s, continuing on
  unlock, or ends `needs_human: unlock_phone` after 10 minutes. A restart resumes at install from
  the build kept in the job directory. Success carries a `launched` note naming the phone.
- `eve submit exec -- <command…>` (apps with `allowExec`): runs the command from the job's copy
  of the repo in the GUI session, after XcodeGen and `pre`, with `$EVE_ARTIFACTS`,
  `$EVE_PROJECT_DIR` and `$EVE_JOB`; at most an hour (`exec.timeout`); `exec.failed` carries the
  log's last lines. Each top-level entry of `$EVE_ARTIFACTS` is an artifact; directories are
  served as tar streams, symlinks never.
- `eve artifacts <job> [--out DIR]` downloads them; a directory artifact replaces `DIR/<name>`
  only after it has fully unpacked, and paths escaping it are refused.
- Removed the reserved eve.yml key `exec: {artifacts}`: everything in `$EVE_ARTIFACTS` is one.
- Live on Quartz: ScreenGate's mockup screenshots via `eve submit exec` from Lattice (a fresh
  Simulator, `xcodebuild test -scheme ScreenGateMockups` into `$EVE_ARTIFACTS`) in 3m23s;
  `eve artifacts` brought back all 22, 21 byte-identical to the committed ones.
- A locked phone no longer makes the job wait for the launch: when only the launch is refused
  (`device.locked`), the job succeeds with a `not_launched` note. An unlock is needed only when
  Xcode's developer disk image isn't mounted yet (once after the phone restarts); it stays mounted
  for later locked installs.
- Each install or launch attempt is classified on its own output: an early "unreachable" in the
  phase log no longer keeps a later, real failure waiting.
- No lock-state check before install: an earlier draft checked `devicectl device info lockState`
  first, but the old scripts never needed it and `passcodeRequired` may just mean a passcode is
  set, so it could have made every job wait.

### Feedback from converting ScreenGate
- `submit` refuses a verb the server cannot run for the app with exit 64 **before uploading**
  (it used to queue the job and fail with `eve.unsupported`). `eve apps` lists each app's `Verbs`
  (verbs with a pipeline; `exec` also needs `allowExec`); the server refuses the rest with
  `unsupported_verb`. Usage is `submit <testflight|check|device|exec> [-- command for exec]`.
- `eve init` writes a starter eve.yml from the `project.yml` or `.xcodeproj` it finds. The skill
  documents every eve.yml key (`ignore`, `check`, `xcode`, …), says tests run only with
  `check.test: true`, and lists the verbs that are not available yet.
- Results: `phase` is omitted once a job succeeds; `source.files` and `source.bytes` show what
  was uploaded; a `distributed` note confirms the TestFlight group, What to Test and the tester's
  accepted invite.
- PLAN: `exec` artifacts may be directories, fetched with `eve artifacts <job> [--out DIR]` (M3).

### `check` verb (first part of M3)
- `eve submit check`: a Simulator Debug build, plus the scheme's tests on a fresh `eve-<job>`
  Simulator when eve.yml has `check: {test: true}` (`check.simulator` picks the device type).
  The result's `tests` has counts and the first failures; a failing test is `test.failed` with
  the test name and assertion. Simulator lifecycle behavior is described above.
- Simulator builds are signed ad hoc, not `CODE_SIGNING_ALLOWED=NO`: unsigned apps lose their
  entitlements and the Simulator keychain refuses them (Driver's `keychainRoundTrip`).
- Tests run with `-collect-test-diagnostics never`: a failing test made xcodebuild sysdiagnose
  for ten minutes. The runner stops waiting 10 s after a command exits for output held open by
  an escaped grandchild (xcodebuild's `simctl diagnose`).
- Fixed: `eve size` diffed a build against itself once it had become the baseline; reports now
  record the baseline job. `EVE_SERVER` works without a `client.yml`.
- Live on Quartz with Driver: build-only check 20 s; 35 tests 1m24s; a failing test reported
  by name and assertion.

### v4: client-side streaming replaces T3 delivery
- Removed the T3 MCP/OAuth client, `eve t3 login` and `--notify-t3`. Agents follow jobs with
  `eve submit --wait` / `eve wait`, which reconnects forever through drops and server restarts
  (Last-Event-ID), with `--events` (one stdout line per phase, final one-line result) and
  `eve pending` (local ledger of uncollected outcomes). Webhooks stay for optional integrations.
- Fixed: a server shutdown cancelled the running job. Only `eve cancel` cancels now; shutdown
  leaves the job for restart recovery, and `serve` waits for the worker to stop its build.
- Live-tested on Quartz: server killed mid-archive → job requeued with the same build number,
  client reconnected and received the size-guard pause (exit 76).
- Review by GPT-6.1 Sol: fixed replayed pauses ending a resumed wait, shutdown persisting
  failures through helpers, lost cancellations of watched jobs, per-server ledger scoping,
  collect-after-print, `--timeout` bounds, SSE event ordering (drain from the store), printing
  the idempotency key before submitting, ledger fsync and retention. Legacy `t3` outbox rows
  (none outside test databases) exhaust as unknown targets.
- Nix module is now home-manager (`homeManagerModules.default`, `services.eve`); Go module path
  `github.com/self-deprecated/eve`.

### Done
- M0 spikes: signing from an Aqua LaunchAgent works (with the no-shell-startup-files rule); T3
  wake-up via T3's local MCP + OAuth instead of webhook tasks.
- Packages: api, config, run (process groups), store (SQLite, transactional outbox, allocator,
  tokens, baselines), queue (worker, host lock, watchers, recovery, confirm/reject/cancel), xcode,
  pipeline (testflight), server (HTTP API + SSE), client, cli, source (listing, deterministic
  packing, safe extraction, APFS clone), sizeguard, asc (port of app-store-connect.mjs), classify,
  redact, t3 (OAuth + MCP client), notify (outbox delivery, webhooks), launchd; Nix flake and
  nix-darwin module; agent skill.
- Smoke-tested against the real Driver project on Quartz: login, source check refusing a
  `node_modules/` (exit 76, nothing uploaded), upload, real signed archive, size-guard pause,
  `eve size`, `eve reject` — no delivery attempted.

- Classifier failures that need a person (Xcode sign-in, locked phone, agreements) end the job
  `needs_human` instead of `failed`.
- Bundle-root rule narrowed to new top-level directories (plain resources copied into the root
  were too noisy).
- `go vet`, golangci-lint (0 issues) and `go test -race ./...` clean; Nix package builds.

### Follow-ups
- Quartz has ~23 GB free: watch DerivedData and archive retention.

### Done since
- First real TestFlight uploads through eve (BodyDiff, ScreenGate, Driver, Chaotic Order).
- `svc:eve` Tailscale Service and the mono-nix module on Quartz.
