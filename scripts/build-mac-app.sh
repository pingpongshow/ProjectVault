#!/bin/sh
# Builds ProjectVault.app (menu-bar app plus the projectvault command, one
# universal program), signs it ad hoc, and packs it as a .zip and a .dmg.
# Run on a Mac with Xcode's command-line tools. Output in dist/.
set -eu
cd "$(dirname "$0")/.."
VERSION=${VERSION:-$(git describe --tags --always --dirty 2>/dev/null || echo dev)}
PLAIN=$(echo "$VERSION" | sed 's/^v//; s/-.*//')
case "$PLAIN" in [0-9]*) ;; *) PLAIN=0.0.0 ;; esac
OUT=dist
APP=$OUT/ProjectVault.app
TMP=$(mktemp -d)
trap 'rm -rf "$TMP"' EXIT

rm -rf "$APP" && mkdir -p "$APP/Contents/MacOS" "$APP/Contents/Resources"
for arch in arm64 amd64; do
  carch=$arch; [ $arch = amd64 ] && carch=x86_64
  CGO_ENABLED=1 GOOS=darwin GOARCH=$arch CC="clang -arch $carch" CGO_CFLAGS="-mmacosx-version-min=12.0" \
    CGO_LDFLAGS="-mmacosx-version-min=12.0" \
    go build -trimpath -ldflags "-s -w -X main.version=$VERSION" -o "$TMP/projectvault-$arch" ./cmd/projectvault
done
lipo -create -output "$APP/Contents/MacOS/projectvault" "$TMP/projectvault-arm64" "$TMP/projectvault-amd64"
sed "s/@VERSION@/$PLAIN/g" packaging/macos/Info.plist > "$APP/Contents/Info.plist"
cp LICENSE "$APP/Contents/Resources/LICENSE"

# The app icon, from the 256-pixel picture.
SET=$TMP/ProjectVault.iconset && mkdir -p "$SET"
for s in 16 32 64 128 256; do
  sips -z $s $s packaging/projectvault.png --out "$SET/icon_${s}x${s}.png" >/dev/null
done
cp "$SET/icon_32x32.png" "$SET/icon_16x16@2x.png"
cp "$SET/icon_64x64.png" "$SET/icon_32x32@2x.png" && rm "$SET/icon_64x64.png"
cp "$SET/icon_256x256.png" "$SET/icon_128x128@2x.png"
iconutil -c icns -o "$APP/Contents/Resources/ProjectVault.icns" "$SET"

codesign --force --sign - --timestamp=none "$APP"
codesign --verify --strict "$APP"

rm -f "$OUT/ProjectVault-mac.zip" "$OUT/ProjectVault-mac.dmg"
ditto -c -k --keepParent "$APP" "$OUT/ProjectVault-mac.zip"
mkdir -p "$TMP/dmg" && cp -R "$APP" "$TMP/dmg/" && ln -s /Applications "$TMP/dmg/Applications"
hdiutil create -quiet -volname ProjectVault -srcfolder "$TMP/dmg" -format UDZO "$OUT/ProjectVault-mac.dmg"
echo "Built $APP ($VERSION): $(lipo -archs "$APP/Contents/MacOS/projectvault")"
ls -lh "$OUT"
