#!/bin/sh
# Archive and upload the etunnel companion iOS app to App Store Connect
# (TestFlight). Same manual-signing path as burrow/scripts/release-testflight.sh.
#
#   ./scripts/release-testflight.sh <build-number>
#
# Prerequisites (see apps/ios/README.md):
#   * "Apple Distribution: Junjun Zhang (EGZFS7M525)" in the login keychain
#   * provisioning profile "etunnel AppStore 2026-12" installed
#     (App Store type, dev.ggcode.etunnel, push enabled)
#   * ~/.appstoreconnect/private_keys/AuthKey_8KNYUZ47F2.p8
set -eu

BUILD="${1:?usage: release-testflight.sh <build-number>}"
KEY="$HOME/.appstoreconnect/private_keys/AuthKey_8KNYUZ47F2.p8"
KEY_ID="8KNYUZ47F2"
ISSUER="69a6de7d-3567-47e3-e053-5b8c7c11a4d1"
TEAM="EGZFS7M525"
PROFILE="etunnel AppStore 2026-12"
OUT=/tmp/etunnel-ios
ARCHIVE=$OUT/etunnel.xcarchive

cd "$(dirname "$0")/.."
# The marketing version lives in project.yml (one source of truth); the 1.0
# train closes for new builds once 1.0 is approved, so bump it there first.
APP_VERSION=$(sed -n 's/^ *MARKETING_VERSION: *"\(.*\)" *$/\1/p' project.yml)
[ -n "$APP_VERSION" ] || { echo "MARKETING_VERSION not found in project.yml" >&2; exit 1; }
rm -rf "$OUT"
mkdir -p "$OUT"

xcodegen generate >/dev/null

echo "== archiving build $BUILD"
xcodebuild archive \
    -project etunnel.xcodeproj -scheme etunnel \
    -destination 'generic/platform=iOS' \
    -archivePath "$ARCHIVE" \
    CODE_SIGN_STYLE=Manual DEVELOPMENT_TEAM="$TEAM" \
    CODE_SIGN_IDENTITY="Apple Distribution: Junjun Zhang ($TEAM)" \
    PROVISIONING_PROFILE_SPECIFIER="$PROFILE" \
    CURRENT_PROJECT_VERSION="$BUILD" \
    MARKETING_VERSION="${VERSION:-$APP_VERSION}" \
    -quiet

# Fail fast if the archive did not pick up the build number: App Store
# Connect silently discards a duplicate build (same version + number),
# which looks like a successful upload that never appears in TestFlight.
GOT=$(/usr/libexec/PlistBuddy -c 'Print :CFBundleVersion' \
    "$ARCHIVE/Products/Applications/etunnel.app/Info.plist")
if [ "$GOT" != "$BUILD" ]; then
    echo "archive CFBundleVersion=$GOT but build $BUILD was requested; fix project.yml" >&2
    exit 1
fi

# Same idea for the device family. xcodegen's target preset ("1,2") once
# overrode the project-level "1", which turned the app into a universal
# binary: App Store Connect then demands iPad screenshots.
FAMILY=$(/usr/bin/plutil -extract UIDeviceFamily json -o - \
    "$ARCHIVE/Products/Applications/etunnel.app/Info.plist")
if [ "$FAMILY" != "[1]" ]; then
    echo "archive UIDeviceFamily=$FAMILY but the app is iPhone only; check TARGETED_DEVICE_FAMILY in project.yml" >&2
    exit 1
fi

echo "== validating + uploading"
xcodebuild -exportArchive -archivePath "$ARCHIVE" \
    -exportPath "$OUT/export" \
    -exportOptionsPlist scripts/exportOptions.plist \
    -allowProvisioningUpdates \
    -authenticationKeyPath "$KEY" -authenticationKeyID "$KEY_ID" \
    -authenticationKeyIssuerID "$ISSUER"

echo "== uploaded build $BUILD; App Store Connect -> TestFlight shows it once processing is done"
echo "   (API: GET /v1/builds?filter[app]=<app id>&sort=-uploadedDate -> processingState VALID)"
