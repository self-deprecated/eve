"""A native app with 8 remote Swift packages (and one local): `check` without tests, three identical jobs and more."""
from lib2 import *
BIN = sys.argv[1]; sys.argv = sys.argv[:1]
import app
SRC, CONF, DATA = app.GOLD, ROOT + "/c/server.yml", ROOT + "/c/data"
setup(); app.generate()
y = open(SRC + "/project.yml").read()
more = {"Alamofire": ("Alamofire/Alamofire", "5.10.0", "Alamofire"), "Kingfisher": ("onevcat/Kingfisher", "8.0.0", "Kingfisher"),
        "SnapKit": ("SnapKit/SnapKit", "5.7.0", "SnapKit"), "GRDB": ("groue/GRDB.swift", "7.0.0", "GRDB"),
        "Lottie": ("airbnb/lottie-spm", "4.5.0", "Lottie"), "swift-async-algorithms": ("apple/swift-async-algorithms", "1.0.0", "AsyncAlgorithms")}
y = y.replace('exactVersion: 1.1.4', 'from: 1.1.4').replace('exactVersion: 1.2.0', 'from: 1.2.0')
y = y.replace("targets:\n  Demo:", "".join(f'  {k}: {{url: "https://github.com/{u}.git", from: {v}}}\n' for k, (u, v, _) in more.items()) + "targets:\n  Demo:")
y = y.replace("{package: swift-algorithms, product: Algorithms}", "{package: swift-algorithms, product: Algorithms}" + "".join(f", {{package: {k}, product: {p}}}" for k, (_, _, p) in more.items()))
w(SRC + "/project.yml", y); w(SRC + "/eve.yml", "app: demo\nproject: {xcodegen: project.yml, scheme: Demo}\n")
w(SRC + "/App/Uses.swift", "".join(f"import {p}\n" for _, _, p in more.values()) + "enum Uses { static let n = 1 }\n")
w(CONF, f"team: ABCDE12345\ndataDir: {DATA}\nlisten: 127.0.0.1:4790\napps:\n  demo: {{bundleId: dev.example.Demo}}\n")
CACHES = "~/Library/Caches/org.swift.swiftpm ~/Library/org.swift.swiftpm"
sh(f"rm -rf {CACHES}")
D = DATA + "/derived/demo/check"; S = D + ".work/src"
def job(name): r = eve(BIN, CONF, "run", "check", SRC); show(name, r); return r
def res(): return glob.glob(S + "/**/Package.resolved", recursive=True)
r = job("job 1, empty caches")
sizes(D + "/SourcePackages/*", "~/Library/Caches/org.swift.swiftpm/*", D + "/*", r.dir + "/tmp"); print("     Package.resolved in the tree:", res())
a, out = manifest(S)
job("job 2, same tree"); b, out = manifest(S); showdiff("tree of job 2 against job 1", a, b); print("     links out:", out[:5])
job("job 3, same tree")
shutil.copy(res()[0], ROOT + "/Package.resolved")
p = SRC + "/FeatureB/FeatureB010.swift"; s = open(p).read(); w(p, s.replace("MARK_FeatureB010_", "MARK_FeatureB010_X")); job("job 4, one body edit")
# What a person has: the same project kept in place, with its Package.resolved.
X = f"xcodebuild build -project Demo.xcodeproj -scheme Demo -configuration Debug -destination 'generic/platform=iOS Simulator' ARCHS=arm64 -derivedDataPath {D} CODE_SIGN_IDENTITY=- CODE_SIGN_STYLE=Manual DEVELOPMENT_TEAM= PROVISIONING_PROFILE_SPECIFIER= EVE_JOB=person"
for i in range(3): sh(X + " | tail -3; exit ${pipestatus[1]:-0}", cwd=S)
w(S + "/FeatureB/FeatureB010.swift", s.replace("MARK_FeatureB010_", "MARK_FeatureB010_Y")); say("person: one body edit"); sh(X + " | tail -3", cwd=S)
# Resolution on its own.
P = ROOT + "/probe"; shutil.copytree(S, P, symlinks=True)
R = f"{P}/Demo.xcodeproj/project.xcworkspace/xcshareddata/swiftpm/Package.resolved"
def resolve(name, cache, checkouts, pinned, extra=""):
    if not cache: sh(f"rm -rf {CACHES}", quiet=True)
    if not checkouts: sh(f"rm -rf {ROOT}/pd", quiet=True)
    sh(f"rm -f {R}", quiet=True)
    if pinned: os.makedirs(os.path.dirname(R), exist_ok=True); shutil.copy(ROOT + "/Package.resolved", R)
    say(name); return sh(f"xcodebuild -resolvePackageDependencies -project Demo.xcodeproj -scheme Demo -derivedDataPath {ROOT}/pd {extra} > {ROOT}/resolve.log 2>&1 || (tail -20 {ROOT}/resolve.log; exit 1)", cwd=P)
resolve("resolve: nothing cached", 0, 0, 0)
for i in range(2): resolve("resolve: user cache warm, new derived data, no Package.resolved (a new slot or verb)", 1, 0, 0)
for i in range(2): resolve("resolve: user cache warm, new derived data, Package.resolved", 1, 0, 1)
for i in range(3): resolve("resolve: checkouts there, no Package.resolved (every eve job of an XcodeGen app)", 1, 1, 0)
for i in range(3): resolve("resolve: checkouts there, Package.resolved (a person)", 1, 1, 1)
for i in range(2): resolve("resolve: checkouts there, Package.resolved, no update", 1, 1, 1, "-skipPackageUpdates -onlyUsePackageVersionsFromResolvedFile")
sh(f"rm -rf {ROOT}/pd2 && time cp -cR {ROOT}/pd/SourcePackages {ROOT}/pd2")
# The same thing through eve: the lock file put back by a pre command.
w(SRC + "/keep.resolved", open(ROOT + "/Package.resolved").read())
w(SRC + "/eve.yml", "app: demo\nproject: {xcodegen: project.yml, scheme: Demo}\npre:\n  - mkdir -p Demo.xcodeproj/project.xcworkspace/xcshareddata/swiftpm && cp keep.resolved Demo.xcodeproj/project.xcworkspace/xcshareddata/swiftpm/Package.resolved\n")
job("job 5, Package.resolved put back by pre"); job("job 6, the same again"); job("job 7, the same again")
sh(f"mv {D} {ROOT}/aside; rm -rf {D}.work"); job("job 8, a new slot: no derived data, warm user cache")
sizes(D + "/*")
