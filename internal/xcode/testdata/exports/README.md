# What failed exports print

Each directory is one failed `xcodebuild -exportArchive`: `console.log` is its output,
`IDEDistribution.verbose.log` comes from the `.xcdistributionlogs` bundle it names.

| Directory | Upload ruled out | Source |
|---|---|---|
| no-team | yes, archive analysis | real: Xcode 27.0 on a GitHub runner, 2026-12-26, no teamID in the options |
| empty-team | yes, archive analysis | real: same run, empty teamID |
| nothing-to-sign | yes, archive analysis | real: same run, archive without an app |
| no-account | no: Apple is involved | real: same run, eve's own options, no Apple Account in Xcode |
| bad-method | no: names no failed step | real: same run, unknown method |
| missing-profile | yes, signing | real: Xcode 26.6 on a GitHub runner, 2026-12-26, a named profile that is not installed (`destination` export, as signing is not reached without an account otherwise) |
| no-accounts | no: an account problem as well | real: same run, automatic signing |
| no-profiles | yes, signing | cut from a real log: Quoth, 2026-10-14 (`internal/classify/testdata`), without its cloud signing errors; its console.log is written to match |

Paths are shortened. The app is a one-file demo with the made-up team ABCDE12345.
