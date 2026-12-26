"""An Expo app: npm ci, expo prebuild, pod install, then `check` without tests. argv: eve, mode (check | archive)."""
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
w(ROOT + "/no", "NO    \n"); w(CONF, f"team: ABCDE12345\ndataDir: {DATA}\nlisten: 127.0.0.1:4790\npath: [{', '.join(paths)}]\napps:\n  demo:\n    bundleId: dev.example.demo\n" + ("    secrets: {CODE_SIGNING_ALLOWED: 'file:" + ROOT + "/no'}\n    sizeGuard: {bundle: {ceiling: 900MB}}\n" if MODE == "archive" else ""))
VERB = "check" if MODE == "check" else "testflight"
D = f"{DATA}/derived/demo/{VERB}"; S = D + ".work/src"
sh("rm -rf ~/.npm/_cacache ~/.npm/_npx ~/Library/Caches/CocoaPods ~/.cocoapods ~/Library/Caches/ReactNative* ~/.expo ~/Library/Caches/org.swift.swiftpm")
def envreport(r):
    say("where things went"); sizes(r.dir + "/tmp", r.dir + "/tmp/*", "~/.npm/*", "~/Library/Caches/CocoaPods/*", "~/.cocoapods", "~/Library/Caches/*", "~/.expo", S + "/node_modules", S + "/ios/*", S + "/ios/Pods/*", D + "/*", "$(getconf DARWIN_USER_CACHE_DIR)/*")

if MODE == "archive":
    def arch(name, inc, clean=False):
        if clean: sh(f"rm -rf {D}", quiet=True)
        db = sqlite3.connect(DATA + "/eve.db") if os.path.exists(DATA + "/eve.db") else None
        if db: db.execute("delete from build_numbers"); db.commit(); db.close()
        r = eve(BIN, CONF, "run", "testflight", SRC, "--build-number", "7", env={"EVE_EXP_INC_ARCHIVE": "1"} if inc else {})
        show(name, r, None); a = glob.glob(r.dir + "/*.xcarchive")
        if not a or not os.path.exists(a[0] + "/Info.plist"): print("NO ARCHIVE", r.stdout[-2500:], "\n".join(re.findall(r"^.*error:.*$", r.log, re.M)[:15])); return None
        d = archive_digest(a[0]); shutil.rmtree(a[0]); return d
    d1 = arch("expo archive, reusing, first", True); d2 = arch("expo archive, reusing, same tree", True)
    if d1 and d2: say("first against same tree:", compare(d1, d2) or "identical")
    s = open(f"{SRC}/{HELLO}").read(); w(f"{SRC}/{HELLO}", s.replace("HELLO_0001", "HELLO_0002"))
    d3 = arch("expo archive, reusing, one native edit", True)
    if left() > 700:
        d4 = arch("expo archive, clean at the same path, same edited tree", True, clean=True)
        if d3 and d4: say("reused against clean:", compare(d3, d4) or "identical")
    if left() > 700: arch("expo archive, today's way (derived data of a new path)", False)
    sys.exit()

def job(name): r = eve(BIN, CONF, "run", "check", SRC); show(name, r); return r
r = job("job 1, empty caches"); envreport(r); a, out = manifest(S); print("     links out of the tree:", len(out), out[:8]); sys.stdout.flush()
if r.returncode: sys.exit(1)
r = job("job 2, same tree"); b, out = manifest(S); showdiff("tree after job 2 against job 1", a, b)
r = job("job 3, same tree"); c, _ = manifest(S); showdiff("tree after job 3 against job 2", b, c)
s = open(f"{SRC}/{HELLO}").read(); w(f"{SRC}/{HELLO}", s.replace("HELLO_0001", "HELLO_0002")); job("job 4, one native edit")
# A person's equivalents, in the last job's tree.
E = dict(os.environ, PATH="/usr/bin:/bin:/usr/sbin:/sbin:" + ":".join(paths), LANG="en_US.UTF-8", LC_ALL="en_US.UTF-8")
X = f"xcodebuild build -workspace demo.xcworkspace -scheme demo -configuration Debug -destination 'generic/platform=iOS Simulator' ARCHS=arm64 -derivedDataPath {D} CODE_SIGN_IDENTITY=- CODE_SIGN_STYLE=Manual DEVELOPMENT_TEAM= PROVISIONING_PROFILE_SPECIFIER= EVE_JOB=person > {ROOT}/person.log 2>&1 || (tail -20 {ROOT}/person.log; exit 1)"
say("a person, everything in place")
sh("npm install", cwd=S, env=E); sh("pod install", cwd=S + "/ios", env=E)
for i in range(3): sh(X, cwd=S + "/ios", env=E)
w(f"{S}/{HELLO}", s.replace("HELLO_0001", "HELLO_0003")); say("person: one native edit"); sh(X, cwd=S + "/ios", env=E)
# What putting back a finished install would cost.
for what in ("node_modules", "ios"): sh(f"rm -rf {ROOT}/copy-{what} && /usr/bin/time cp -cR {S}/{what} {ROOT}/copy-{what} && find {ROOT}/copy-{what} | wc -l")
# pnpm, as docs/new-app.md shows it.
P = ROOT + "/pnpm"; shutil.copytree(SRC, P); w(P + "/pnpm-workspace.yaml", "nodeLinker: isolated\ndangerouslyAllowAllBuilds: true\n")
sh("npx --yes pnpm@latest import && rm package-lock.json", cwd=P, env=E)
for i in range(3):
    sh("rm -rf node_modules", cwd=P); sh("npx --yes pnpm@latest install --frozen-lockfile", cwd=P, env=E)
m, out = manifest(P); print("     pnpm links out of the tree:", len(out), out[:5], "| files with other names (hard links):", sh("find node_modules -type f -links +1 | wc -l", cwd=P, quiet=True).stdout.strip(), "of", len(m), flush=True)
if left() > 60:
    r = job("job 5, after a person used the derived data")
