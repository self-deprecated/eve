#!/bin/bash
# Real `xcodebuild -exportArchive` failures that need no Apple account, run the way eve runs it.
set -u
O=$RUNNER_TEMP/out; W=$RUNNER_TEMP/w; mkdir -p "$O" "$W/App"; cd "$W"
export DEVELOPER_DIR=$1/Contents/Developer; V=$2
xcodebuild -version | tee "$O/$V-version.txt"
curl -sSfLo x.zip https://github.com/yonaskolb/XcodeGen/releases/download/2.46.0/xcodegen.zip
echo '4d9e34b62172d645eed6457cac13fc222569974098ef4ee9c3368bedf0196806  x.zip' | shasum -a 256 -c || exit 1
unzip -qo x.zip
cat > App/Main.swift <<'S'
import SwiftUI
@main struct DemoApp: App { var body: some Scene { WindowGroup { Text("hi") } } }
S
cat > project.yml <<'S'
name: Demo
options: {bundleIdPrefix: dev.example, deploymentTarget: {iOS: "17.0"}}
targets:
  Demo:
    type: application
    platform: iOS
    sources: [App]
    scheme: {}
    settings: {GENERATE_INFOPLIST_FILE: YES, CURRENT_PROJECT_VERSION: "1", MARKETING_VERSION: "1.0", SWIFT_VERSION: "5.0"}
S
XG=$(find "$PWD" -path '*bin/xcodegen' | head -1); "$XG" --quiet || exit 1
xcodebuild archive -project Demo.xcodeproj -scheme Demo -configuration Release -destination generic/platform=iOS \
  -archivePath "$W/Demo.xcarchive" CODE_SIGNING_ALLOWED=NO > "$O/$V-archive.txt" 2>&1; tail -3 "$O/$V-archive.txt"

echo "getconf $(getconf DARWIN_USER_TEMP_DIR)"
cd "$GITHUB_WORKSPACE" && EXP_ARCHIVE="$W/Demo.xcarchive" go test -count=1 -v -run TestExp ./internal/xcode
