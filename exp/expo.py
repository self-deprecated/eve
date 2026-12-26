"""An Expo app: npm ci, expo prebuild, pod install, then `check` without tests. argv: eve, mode (after | install | archive | today)."""
from lib2 import *
BIN, MODE = sys.argv[1], sys.argv[2]
SRC, CONF, DATA = ROOT + "/checkout", ROOT + "/c/server.yml", ROOT + "/c/data"
setup()
sh("node --version; npm --version; which -a node pod ruby; pod --version; head -1 $(which pod)"); 
print(sh("node --version; npm --version; which -a node pod ruby; pod --version; head -1 $(which pod); brew list --versions cocoapods", quiet=True).stdout)
if "/homebrew/" not in (shutil.which("pod") or "") or not os.path.exists("/opt/homebrew/opt/cocoapods"): sh("brew install cocoapods")
os.environ["CI"] = "1"; os.environ["EXPO_NO_TELEMETRY"] = "1"
G = ROOT + "/gen"
sh(f"rm -rf {G}; npx --yes create-expo-app@latest {G} --template default@latest --yes --no-install")
sh("npm install", cwd=G)
sh("npx expo install expo-camera expo-sqlite expo-location expo-secure-store react-native-svg @react-native-async-storage/async-storage @react-native-community/netinfo", cwd=G)
aj = json.load(open(G + "/app.json")); e = aj["expo"]; e["name"] = "demo"; e["slug"] = "demo"
e.setdefault("ios", {}).update({"bundleIdentifier": "dev.example.demo", "buildNumber": "$(CURRENT_PROJECT_VERSION)"}); w(G + "/app.json", json.dumps(aj, indent=2))
print("packages:", json.dumps(json.load(open(G + "/package.json"))["dependencies"]))
# A native module of the app's own, as `create-expo-module --local` makes.
w(G + "/modules/hello/expo-module.config.json", '{"platforms": ["apple"], "apple": {"modules": ["HelloModule"]}}\n')
w(G + "/modules/hello/ios/Hello.podspec", "Pod::Spec.new do |s|\n  s.name = 'Hello'\n  s.version = '1.0.0'\n  s.summary = 'x'\n  s.description = 'x'\n  s.author = ''\n  s.homepage = 'https://docs.expo.dev/modules/'\n  s.platforms = { :ios => '16.4' }\n  s.source = { git: '' }\n  s.static_framework = true\n  s.dependency 'ExpoModulesCore'\n  s.source_files = '**/*.{h,m,mm,swift}'\nend\n")
HELLO = "modules/hello/ios/HelloModule.swift"
w(f"{G}/{HELLO}", 'import ExpoModulesCore\npublic class HelloModule: Module {\n  public func definition() -> ModuleDefinition {\n    Name("Hello")\n    Function("hello") { return "HELLO_0001" }\n  }\n}\n')
subprocess.run(["rsync", "-a", "--exclude", "node_modules", "--exclude", "/ios", "--exclude", "/android", "--exclude", ".git", "--exclude", ".expo", G + "/", SRC + "/"], check=True)
w(SRC + "/eve.yml", "app: demo\nproject: {dir: ios, xcworkspace: demo.xcworkspace, scheme: demo}\npre:\n  - npm ci\n  - npx expo prebuild --platform ios --clean --no-install\n  - cd ios && pod install\n")
paths = [os.path.dirname(shutil.which("node")), "/opt/homebrew/bin"]
w(ROOT + "/no", "NO    \n"); w(CONF, f"team: ABCDE12345\ndataDir: {DATA}\nlisten: 127.0.0.1:4790\npath: [{', '.join(paths)}]\napps:\n  demo:\n    bundleId: dev.example.demo\n" + ("    secrets: {CODE_SIGNING_ALLOWED: 'file:" + ROOT + "/no'}\n    sizeGuard: {bundle: {ceiling: 900MB}}\n" if MODE in ("archive", "today") else ""))
VERB = "testflight" if MODE in ("archive", "today") else "check"
D = f"{DATA}/derived/demo/{VERB}"; S = D + ".work/src"
sh("rm -rf ~/.npm/_cacache ~/.npm/_npx ~/Library/Caches/CocoaPods ~/.cocoapods ~/Library/Caches/ReactNative* ~/.expo ~/Library/Caches/org.swift.swiftpm")

CACHE = ROOT + "/cache"
E = {"HOME": HOME, "USER": os.environ["USER"], "LOGNAME": os.environ["USER"], "PATH": "/usr/bin:/bin:/usr/sbin:/sbin:" + ":".join(paths), "LANG": "en_US.UTF-8", "LC_ALL": "en_US.UTF-8",
     "NSUnbufferedIO": "YES", "DEVELOPER_DIR": sh("xcode-select -p", quiet=True).stdout.strip()}
s = open(f"{SRC}/{HELLO}").read()

if MODE in ("archive", "today"):
    def arch(name, inc):
        if left() < 200: say("out of time before", name); sys.exit()
        if os.path.exists(DATA + "/eve.db"): db = sqlite3.connect(DATA + "/eve.db"); db.execute("delete from build_numbers"); db.commit(); db.close()
        r = eve(BIN, CONF, "run", "testflight", SRC, "--build-number", "7", env={"EVE_EXP_INC_ARCHIVE": "1"} if inc else {})
        show(name, r, None); a = glob.glob(r.dir + "/*.xcarchive")
        if inc and not name.endswith("first") and "incrementally" not in r.plan: say("NOT INCREMENTAL:", r.plan)
        if not a or not os.path.exists(a[0] + "/Info.plist"): print("NO ARCHIVE", r.stdout[-2500:], "\n".join(re.findall(r"^.*error:.*$", r.log, re.M)[:15]), flush=True); return None
        d = archive_digest(a[0]); shutil.rmtree(a[0]); return d
    if MODE == "today": arch("today, first", False); arch("today, same tree", False); sys.exit()
    d1 = arch("expo archive, reusing, first", True); w(f"{SRC}/{HELLO}", s.replace("HELLO_0001", "HELLO_0002"))
    d2 = arch("expo archive, reusing, one native edit", True); w(f"{SRC}/{HELLO}", s)
    d3 = arch("expo archive, reusing, the edit undone", True)
    for n, a, b in (("the edit shows", d1, d2), ("edit undone, reused, against the first, clean archive of that tree", d1, d3)):
        c = compare(a, b) if a and b else ["missing"]; say(f"VERDICT {n}: {len(c)} differ: " + " || ".join(c[:25]))
    sys.exit()

if MODE == "install":
    P = ROOT + "/install"; shutil.copytree(SRC, P); T = dict(E, TMPDIR=ROOT + "/tmp"); os.makedirs(ROOT + "/tmp")
    trees = []
    for i in range(3):
        say(f"install {i+1}, from nothing but the caches (as every job)")
        sh("rm -rf node_modules ios", cwd=P)
        sh("npm ci", cwd=P, env=T); sh("npx expo prebuild --platform ios --clean --no-install", cwd=P, env=T); sh("pod install", cwd=P + "/ios", env=T)
        trees.append(manifest(P)[0])
    showdiff("install 2 against 1, same path", trees[0], trees[1], 12); showdiff("install 3 against 2, same path", trees[1], trees[2], 12)
    say("a person: nothing changed"); sh("npm install", cwd=P, env=T); sh("pod install", cwd=P + "/ios", env=T); sh("pod install", cwd=P + "/ios", env=T)
    print("     files that name the directory they were installed in:", sh(f"grep -rlF {P} ios node_modules 2>/dev/null | head -40", cwd=P, quiet=True).stdout, flush=True)
    sh("rm -rf node_modules", cwd=P); sh("npm ci --prefer-offline --no-audit --no-fund", cwd=P, env=T)
    for what in ("node_modules", "ios"):
        for i in range(2): sh(f"rm -rf {ROOT}/copy-{what}"); sh(f"cp -cR {P}/{what} {ROOT}/copy-{what}")
        sh(f"find {ROOT}/copy-{what} | wc -l; du -sh {ROOT}/copy-{what}"); print("    ", sh(f"find {ROOT}/copy-{what} | wc -l; du -sh {ROOT}/copy-{what}", quiet=True).stdout.split())
    Q = ROOT + "/pnpm"; shutil.copytree(SRC, Q); w(Q + "/pnpm-workspace.yaml", "nodeLinker: isolated\ndangerouslyAllowAllBuilds: true\n")
    sh("npx --yes pnpm@latest import && rm package-lock.json", cwd=Q, env=T)
    for i in range(3): sh("rm -rf node_modules", cwd=Q); sh("npx --yes pnpm@latest install --frozen-lockfile", cwd=Q, env=T)
    m, out = manifest(Q); print("     pnpm links out of the tree:", len(out), out[:5], "| files with other names:", sh("find node_modules -type f -links +1 | wc -l", cwd=Q, quiet=True).stdout.strip(), "of", len(m), flush=True)
    sizes(ROOT + "/tmp", "~/.npm/*", "~/Library/pnpm", "~/Library/Caches/CocoaPods/*", "~/Library/Caches/ReactNative"); sys.exit()

# after: where an unchanged job's time goes, and what a cached install would leave
PRE = "app: demo\nproject: {dir: ios, xcworkspace: demo.xcworkspace, scheme: demo}\npre:\n"
def job(name, need=0):
    if left() < need: say("out of time before", name); sys.exit()
    r = eve(BIN, CONF, "run", "check", SRC); show(name, r); return r
w(SRC + "/eve.yml", PRE + f"  - npm ci\n  - npx expo prebuild --platform ios --clean --no-install\n  - cd ios && pod install\n  - '[ -d {CACHE} ] || (mkdir {CACHE} && cp -cR node_modules ios {CACHE}/)'\n")
r = job("job 1, empty caches")
if r.returncode: sys.exit(1)
shutil.copy(S + "/ios/demo.xcodeproj/project.pbxproj", ROOT + "/pbx1"); job("job 2, same tree")
print(sh(f"diff {ROOT}/pbx1 {S}/ios/demo.xcodeproj/project.pbxproj | head -30", quiet=True).stdout, flush=True)
w(SRC + "/eve.yml", PRE + f"  - cp -cR {CACHE}/node_modules {CACHE}/ios .\n")
job("job 3, the install copied from a cache", 300); r = job("job 4, the same again", 300)
E["TMPDIR"] = r.dir + "/tmp"
def x(what, tag, *more):
    if left() < 200: say("out of time before", what); sys.exit()
    say(what); L = ROOT + "/x.log"
    sh(f"xcodebuild build -workspace demo.xcworkspace -scheme demo -configuration Debug -destination 'generic/platform=iOS Simulator' ARCHS=arm64 -derivedDataPath {D} CODE_SIGN_IDENTITY=- CODE_SIGN_STYLE=Manual DEVELOPMENT_TEAM= PROVISIONING_PROFILE_SPECIFIER= EVE_JOB={tag} -showBuildTimingSummary > {L} 2>&1 || (grep error: {L} | head; exit 1)", cwd=S + "/ios", env=E)
    t = open(L, errors="replace").read(); print(dict(collections.Counter(re.findall(r"^(SwiftCompile|SwiftDriver|CompileC|PhaseScriptExecution|SwiftEmitModule|Ld|Libtool) ", t, re.M)))); print(t[t.find("Build Timing Summary"):][:1500], flush=True)
x("a person, nothing changed, same EVE_JOB", r.job); x("a person, nothing changed, again", r.job); x("nothing changed but EVE_JOB", "other")
w(f"{S}/{HELLO}", s.replace("HELLO_0001", "HELLO_0003")); x("a person, one native edit", "other")
