from lib2 import *
setup(); d = job(); K = [0]
def arch(dd, num, path, verb="archive", x=()):
    a = ["-archivePath", f"{R}/arc/{path}.xcarchive"] if verb == "archive" else []
    return ["/usr/bin/xcodebuild", verb, "-project", "Demo.xcodeproj", "-scheme", "Demo", "-configuration", "Release", "-destination", "generic/platform=iOS", *a, "-derivedDataPath", dd, "-clonedSourcePackagesDirPath", R + "/pkgs", *([f"CURRENT_PROJECT_VERSION={num}"] if num else []), "CODE_SIGNING_ALLOWED=NO", "-showBuildTimingSummary", *x]
def go(name, *a, **k):
    if left() < 130: print("skipped", name); return
    r = run(arch(*a, **k), env(tmp()), d); K[0] += 1
    t = re.findall(r"^(\w+) \((\d+) tasks?\) \| ([\d.]+) seconds", r.out, re.M)
    row(name, r, note(r) + " " + " ".join(f"{n}:{c}/{s}s" for n, c, s in t[:7]))
A, B, C = R + "/dA", R + "/dB", R + "/dC"
go("archive cold", A, 1, "a")
for i in range(3):
    go("archive, nothing changed, same number and path", A, 1, "a")
    go("archive, new number", A, 100 + i, "a")
    go("archive, new archive path", A, 1, f"p{i}")
    if i == 0: go("Release build cold", B, 1, "", verb="build")
    go("Release build, nothing changed", B, 1, "", verb="build")
    go("Release build, new number", B, 200 + i, "", verb="build")
    open(d + "/FeatureA/FeatureA003.swift", "a").write(f"\nfunc extra{i}() -> Int {{ {i} }}\n")
    go("Release build, one file edited", B, 200 + i, "", verb="build")
    go("archive, one file edited", A, 100 + i, "a")
table()
