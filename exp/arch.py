"""TestFlight archives, signing off. argv: eve (with the throwaway reuse switch), mode (today | reuse | cache | cases)."""
from lib2 import *
BIN, MODE = sys.argv[1], sys.argv[2]; sys.argv = sys.argv[:1]
import app
SRC, CONF, DATA = app.GOLD, ROOT + "/c/server.yml", ROOT + "/c/data"
D = DATA + "/derived/demo/testflight"
setup(); w(ROOT + "/no", "NO    \n"); w(ROOT + "/secret", "SECRET_0001\n")
w(CONF, f"team: ABCDE12345\ndataDir: {DATA}\nlisten: 127.0.0.1:4790\napps:\n  demo:\n    bundleId: dev.example.Demo\n    sizeGuard: {{bundle: {{growth: 900%, files: 900%}}}}\n    secrets: {{CODE_SIGNING_ALLOWED: 'file:{ROOT}/no', DEMO_SECRET: 'file:{ROOT}/secret'}}\n")
CACHED = MODE in ("cache", "cases")
def run(name, inc=True, clean=False):
    if clean:   # same paths, nothing built before; the package checkouts stay, as eve's own clean build keeps them
        for x in glob.glob(D + "/*"):
            if os.path.basename(x) != "SourcePackages": shutil.rmtree(x, ignore_errors=True) if os.path.isdir(x) else os.remove(x)
    if os.path.exists(DATA + "/eve.db"):
        db = sqlite3.connect(DATA + "/eve.db"); db.execute("delete from build_numbers"); db.commit(); db.close()
    r = eve(BIN, CONF, "run", "testflight", SRC, "--build-number", "7", env=dict({"EVE_EXP_INC_ARCHIVE": "1"} if inc else {}, **({"EVE_EXP_CACHE": "1"} if CACHED and not clean else {})))
    if name.endswith("first"): print(sh(f"find {D} -name build.db", quiet=True).stdout, flush=True)
    if inc and not clean and not name.endswith("first") and "incrementally" not in r.plan: say("NOT INCREMENTAL:", name, r.plan)
    show(name, r, None)
    a = glob.glob(r.dir + "/*.xcarchive")
    if not a or not os.path.exists(a[0] + "/Info.plist"): print("NO ARCHIVE", r.stdout[-2500:], "\n".join(re.findall(r"^.*error:.*$", r.log, re.M)[:15]), flush=True); return None, r
    r.raw = b"".join(open(p, "rb").read() for p in glob.glob(a[0] + "/Products/**/*", recursive=True) if os.path.isfile(p))
    d = archive_digest(a[0])
    if name.endswith("first"): print(sh(f"cd {a[0]} && find . -type f | head -60; dwarfdump --uuid dSYMs/*", quiet=True).stdout)
    shutil.rmtree(a[0]); return d, r
def verdict(what, a, b):
    c = compare(a, b) if a and b else ["missing"]
    say(f"VERDICT {what}: " + ("IDENTICAL, every byte outside asset catalogue timestamps" if not c else f"{len(c)} differ: " + " || ".join(c[:12])))

if MODE in ("today", "reuse", "cache"):
    app.generate(); pl = open(SRC + "/App/Info.plist").read(); assert "<string>1</string>" in pl
    w(SRC + "/App/Info.plist", pl.replace("<string>1</string>", "<string>$(CURRENT_PROJECT_VERSION)</string>")); w(SRC + "/eve.yml", "app: demo\nproject: {xcodegen: project.yml, scheme: Demo}\n")
    F, C = "FeatureB/FeatureB010.swift", "Core/Core010.swift"
    if MODE == "today":
        for i in range(3): run(f"today, archive {i+1}, same tree", inc=False)
        app.edit(F); run("today, one body edit", inc=False); sys.exit()
    d, _ = run("reusing, first")
    for i in range(3): d2, _ = run(f"reusing, same tree {i+1}")
    verdict("same tree against first", d, d2)
    app.edit(F); d3, _ = run("reusing, body edit in a feature")
    app.edit(C); d4, _ = run("reusing, body edit in the base module")
    app.edit("Core/Core000.swift", api=True); d5, _ = run("reusing, API edit in the base module")
    app.edit("App/App005.swift"); d6, _ = run("reusing, body edit in the app target")
    if left() > 300: d7, _ = run("clean at the same path, last tree", clean=True); verdict("reused against clean, last tree", d6, d7)
    if left() > 300: d8, _ = run("clean again", clean=True); verdict("clean against clean", d7, d8)
    sizes(D, D + "/*")
    if MODE == "cache" and left() > 500:   # the most reuse could give: a plain Release build, not an archive
        S = D + ".work/src"
        X = f"xcodebuild build -project Demo.xcodeproj -scheme Demo -configuration Release -destination generic/platform=iOS -derivedDataPath {ROOT}/rel CODE_SIGNING_ALLOWED=NO CURRENT_PROJECT_VERSION=7 > {ROOT}/rel.log 2>&1 || (grep error: {ROOT}/rel.log | head; exit 1)"
        say("plain Release build: first, same tree, same tree, one body edit")
        for i in range(3): sh(X, cwd=S)
        q = open(f"{S}/{F}").read(); w(f"{S}/{F}", re.sub(r"MARK_(\w+?)_\w*\"", r'MARK_\1_zz"', q)); sh(X, cwd=S)
    sys.exit()

def gen():
    M = lambda k: f"{k}_0001"
    car = lambda red: '{"info":{"author":"xcode","version":1},"colors":[{"idiom":"universal","color":{"color-space":"srgb","components":{"red":"%s","green":"0.200","blue":"0.300","alpha":"1.000"}}}]}' % red
    f = {
     "eve.yml": "app: demo\nproject: {xcodegen: project.yml, scheme: Demo}\n",
     "project.yml": '''name: Demo
options: {bundleIdPrefix: dev.example, deploymentTarget: {iOS: "17.0"}}
settings: {SWIFT_VERSION: "5.0", ENABLE_USER_SCRIPT_SANDBOXING: "NO"}
packages: {LocalKit: {path: LocalKit}}
targets:
  Core: {type: framework, platform: iOS, sources: [Core], settings: {GENERATE_INFOPLIST_FILE: YES}}
  Spare: {type: framework, platform: iOS, sources: [Spare], settings: {GENERATE_INFOPLIST_FILE: YES}}
  Demo:
    type: application
    platform: iOS
    scheme: {}
    sources: [App, Assets.xcassets, {path: Folder, type: folder}, {path: Loose, type: group}]
    settings: {INFOPLIST_FILE: Info.plist, SWIFT_OBJC_BRIDGING_HEADER: App/Bridge.h, ASSETCATALOG_COMPILER_APPICON_NAME: ""}
    dependencies: [{target: Core}, {target: Spare}, {package: LocalKit}]
    postBuildScripts:
      - name: Undeclared input
        script: cp "$SRCROOT/undeclared.txt" "$SCRIPT_OUTPUT_FILE_0"
        outputFiles: ["$(TARGET_BUILD_DIR)/$(UNLOCALIZED_RESOURCES_FOLDER_PATH)/script.txt"]
''',
     "undeclared.txt": M("UND"), "Folder/a.txt": M("FOA"), "Folder/sub/b.txt": M("FOB"), "Loose/one.json": '{"a":"LOO_0001"}', "Loose/two.json": '{"a":"LOT_0001"}',
     "LocalKit/Package.swift": '// swift-tools-version:5.9\nimport PackageDescription\nlet package = Package(name: "LocalKit", platforms: [.iOS(.v17)], products: [.library(name: "LocalKit", targets: ["LocalKit"])], targets: [.target(name: "LocalKit")])\n',
     "LocalKit/Sources/LocalKit/Kit.swift": 'public enum Kit { public static let mark = "KIT_0001_a_string_longer_than_fifteen_bytes"; public static func f(_ x: Int) -> Int { x &* 3 } }\n',
     "Core/Core0.swift": 'public enum Core0 { public static let mark = "COR_0001_a_string_longer_than_fifteen_bytes"; @inlinable public static func small(_ x: Int) -> Int { x &* 1001 }; public static func api(_ x: Int) -> String { "API_0001_a_string_longer_than_fifteen_bytes\\(x)" } }\n',
     "Core/Core1.swift": 'public enum Core1 { public static var viaApi: String { Core0.api(1) } }\n',
     "Spare/Spare.swift": 'public enum Spare0 { public static let mark = "SPA_0001_a_string_longer_than_fifteen_bytes" }\n',
     "App/Main.swift": 'import SwiftUI\nimport Core\nimport LocalKit\n@main struct DemoApp: App { var body: some Scene { WindowGroup { Text("APP_0001_a_string_longer_than_fifteen_bytes" + Core0.mark + Kit.mark + Core1.viaApi + "\\(Core0.small(Kit.f(2)))" + String(cString: objc_value())) } } }\n',
     "App/Extra.swift": 'import Foundation\n@objc(ExtraThing) class ExtraThing: NSObject { @objc func go() -> String { "EXT_0001_a_string_longer_than_fifteen_bytes" } }\n',
     "App/Bridge.h": '#include "Obj.h"\n', "App/Obj.h": '#define OBJ_MARK "OBJ_0001"\nconst char *objc_value(void);\n', "App/Obj.m": '#import "Obj.h"\nconst char *objc_value(void) { return OBJ_MARK; }\n',
     "Assets.xcassets/Contents.json": '{"info":{"author":"xcode","version":1}}', "Assets.xcassets/Tint.colorset/Contents.json": car("0.100"),
     "Info.plist": '<?xml version="1.0" encoding="UTF-8"?>\n<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">\n<plist version="1.0"><dict><key>DemoKey</key><string>$(DEMO_SECRET)</string><key>CFBundleIdentifier</key><string>$(PRODUCT_BUNDLE_IDENTIFIER)</string><key>CFBundleExecutable</key><string>$(EXECUTABLE_NAME)</string><key>CFBundleName</key><string>Demo</string><key>CFBundlePackageType</key><string>APPL</string><key>CFBundleVersion</key><string>$(CURRENT_PROJECT_VERSION)</string><key>CFBundleShortVersionString</key><string>1.0</string></dict></plist>\n',
    }
    for n, s in f.items(): w(f"{SRC}/{n}", s)
def sub(p, a, b, forge=False):
    p = f"{SRC}/{p}"; st = os.stat(p); s = open(p).read(); assert a in s, (p, a); open(p, "w").write(s.replace(a, b))
    if forge: os.utime(p, ns=(st.st_atime_ns, st.st_mtime_ns))
def rm(p): (shutil.rmtree if os.path.isdir(f"{SRC}/{p}") else os.remove)(f"{SRC}/{p}")
gen()
STEPS = [("same tree", lambda: None, "", ""),
 ("string in the app", lambda: sub("App/Main.swift", "APP_0001", "APP_0002"), "APP_0002", "APP_0001"),
 ("string in a framework, same size and time", lambda: sub("Core/Core0.swift", "COR_0001", "COR_0002", True), "COR_0002", "COR_0001"),
 ("constant in an inlinable framework function", lambda: sub("Core/Core0.swift", "1001", "2002"), "", ""),
 ("body in a package", lambda: sub("LocalKit/Sources/LocalKit/Kit.swift", "KIT_0001", "KIT_0002"), "KIT_0002", "KIT_0001"),
 ("API of a framework", lambda: (sub("Core/Core0.swift", "api(_ x: Int)", "api(_ x: Int, y: Int = 5)"), sub("Core/Core0.swift", "API_0001", "API_0002")), "API_0002", "API_0001"),
 ("C header macro", lambda: sub("App/Obj.h", "OBJ_0001", "OBJ_0002", True), "OBJ_0002", "OBJ_0001"),
 ("source file deleted", lambda: rm("App/Extra.swift"), "", "ExtraThing"),
 ("resource folder: a file changed, one deleted, one added", lambda: (sub("Folder/a.txt", "FOA_0001", "FOA_0002"), rm("Folder/sub"), w(SRC + "/Folder/c.txt", "FOC_0001")), "FOC_0001", "FOB_0001"),
 ("loose resource deleted", lambda: rm("Loose/two.json"), "", "LOT_0001"),
 ("asset colour", lambda: sub("Assets.xcassets/Tint.colorset/Contents.json", "0.100", "0.900"), "", ""),
 ("a script's undeclared input", lambda: sub("undeclared.txt", "UND_0001", "UND_0002"), "UND_0002", "UND_0001"),
 ("embedded framework removed", lambda: (sub("project.yml", "{target: Spare}, ", ""), None), "", "SPA_0001"),
 ("a compile error, then the first tree's app file again", lambda: (sub("App/Main.swift", "Core0.small(", "Core0.smal("), run("reusing: broken"), sub("App/Main.swift", "Core0.smal(", "Core0.small("), sub("App/Main.swift", "APP_0002", "APP_0001")), "APP_0001", "APP_0002"),
 ("build secret", lambda: w(ROOT + "/secret", "SECRET_0002\n"), "SECRET_0002", "SECRET_0001")]
snaps, res = [], []
run("reusing, first")
marks = [D + "/Build/Intermediates.noindex/ArchiveIntermediates/marker", D + "/Build/Intermediates.noindex/ArchiveIntermediates/Demo/marker", D + "/Build/Intermediates.noindex/ArchiveIntermediates/Demo/IntermediateBuildFilesPath/marker", D + "/Build/marker"]
for m in marks: w(m, "x")
I = D + "/Build/Intermediates.noindex/ArchiveIntermediates/Demo"; before = os.stat(I)
run("reusing, only to see what archive deletes"); after = os.stat(I)
for m in marks: say("marker", m[len(D):], "SURVIVED" if os.path.exists(m) else "DELETED")
say("ArchiveIntermediates/Demo inode", before.st_ino, "->", after.st_ino)
for i, (name, do, there, gone) in enumerate(STEPS):
    do(); d, r = run("reusing: " + name)
    if d:
        if there and there.encode() not in r.raw: say("STALE?", there, "is missing")
        if gone and gone.encode() in r.raw: say("STALE?", gone, "is still there")
    shutil.copytree(SRC, f"{ROOT}/snap{i}", symlinks=True); snaps.append((name, d, open(ROOT + "/secret").read(), r))
say("now each tree from nothing, at the same paths"); last = None
for i, (name, d, sec, r) in reversed(list(enumerate(snaps))):
    if left() < 90: say("out of time before", name); break
    shutil.rmtree(SRC); shutil.copytree(f"{ROOT}/snap{i}", SRC, symlinks=True); w(ROOT + "/secret", sec)
    c, cr = run("clean: " + name, clean=True); verdict(f"{name} (reused {r.xc:.0f} s, clean {cr.xc:.0f} s)", d, c)
    if i == len(snaps) - 1: c2, _ = run("clean once more: " + name, clean=True); verdict("clean against clean", c, c2)
