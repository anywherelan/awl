#!/bin/bash

set -eo pipefail

awldir=$(pwd)
builddir="$awldir/build"
mkdir -p "$builddir"
awlflutterdir="$awldir/../awl-flutter"
tempdir=${TMPDIR:-/tmp}

# When updating Wintun, verify the ZIP's SHA-256 against https://www.wintun.net/.
# Run sha256sum wintun/bin/{x86,amd64,arm64}/wintun.dll after extraction and
# update wintunSHA256 in embeds/wintun_windows.go in the same commit (x86 = 386).
wintun_version="wintun-0.14.1"
wintun_dir="$tempdir/$wintun_version"

# minimum macOS version for awl-tray: MACOSX_DEPLOYMENT_TARGET and LSMinimumSystemVersion.
# keep in sync with Go's minimum macOS version
MACOS_MIN_VERSION="13.0"

# until https://github.com/golang/go/issues/37475 is implemented
VERSION=$(git describe --tags --always --abbrev=8 --dirty)

validator_go_tag="validator_novalidatefn"
desktop_go_tags="urfave_cli_no_template,$validator_go_tag"

# Cache the driver package by version. The embedded DLL changes with GOARCH.
download-wintun() (
  if [[ -d "$wintun_dir/wintun/bin" ]]; then
    exit 0
  fi

  local staging download_url
  staging=$(mktemp -d "$tempdir/$wintun_version.XXXXXX")
  trap '
    cd "$awldir"
    rm -rf "$staging"
  ' EXIT
  cd "$staging"
  download_url="https://www.wintun.net/builds/$wintun_version.zip"
  echo "Downloading $wintun_version"
  if command -v wget >/dev/null; then
    wget -O wintun.zip "$download_url"
  elif command -v curl >/dev/null; then
    curl -fsSL -o wintun.zip "$download_url"
  else
    echo "Install wget or curl to download Wintun" >&2
    exit 1
  fi

  if command -v unzip >/dev/null; then
    unzip -q wintun.zip
  elif command -v powershell.exe >/dev/null; then
    powershell.exe -NoProfile -NonInteractive -Command 'Expand-Archive -LiteralPath wintun.zip -DestinationPath . -ErrorAction Stop'
  else
    echo "Install unzip or PowerShell to extract Wintun" >&2
    exit 1
  fi

  mkdir -p "$wintun_dir"
  mv wintun "$wintun_dir/"
)

install-wintun() {
  download-wintun

  local wintunarch="$1"
  if [[ $wintunarch == 386 ]]; then
    wintunarch=x86
  fi
  local dll="$wintun_dir/wintun/bin/$wintunarch/wintun.dll"
  if [[ ! -s "$dll" ]]; then
    echo "Missing Wintun DLL: $dll" >&2
    return 1
  fi
  cp "$dll" "$awldir/embeds/wintun.dll"
}

# build for linux OS
gobuild-linux() {
  name="$1"
  for arch in 386 amd64 arm arm64 mips mipsle; do
    archive_name="$name-linux-$arch-$VERSION.tar.gz"
    filename="$name"
    CGO_ENABLED=0 GOOS=linux GOARCH=$arch go build -tags "$desktop_go_tags" -trimpath -ldflags "-buildid= -s -w -X github.com/anywherelan/awl/config.Version=${VERSION}" -o "$filename"
    tar -czf "$archive_name" "$filename"
    rm "$filename"
    mv "$archive_name" "$builddir"
  done
}

# build for FreeBSD OS
gobuild-freebsd() {
  name="$1"
  for arch in amd64 arm64; do
    archive_name="$name-freebsd-$arch-$VERSION.tar.gz"
    filename="$name"
    CGO_ENABLED=0 GOOS=freebsd GOARCH=$arch go build -tags "$desktop_go_tags" -trimpath -ldflags "-buildid= -s -w -X github.com/anywherelan/awl/config.Version=${VERSION}" -o "$filename"
    tar -czf "$archive_name" "$filename"
    rm "$filename"
    mv "$archive_name" "$builddir"
  done
}

# generate AppIcon.icns from 1024x1024 png, macOS only
build-macos-icon() {
  src_png="$1"
  out_icns="$2"
  iconset="$(mktemp -d)/AppIcon.iconset"
  mkdir -p "$iconset"
  for size in 16 32 128 256 512; do
    sips -z "$size" "$size" "$src_png" --out "$iconset/icon_${size}x${size}.png" >/dev/null
    sips -z $((size * 2)) $((size * 2)) "$src_png" --out "$iconset/icon_${size}x${size}@2x.png" >/dev/null
  done
  iconutil -c icns "$iconset" -o "$out_icns"
  rm -rf "${iconset%/*}"
}

# assemble and ad-hoc sign Anywherelan.app, macOS only
build-macos-app() {
  binary="$1"
  icns="$2"
  app="$3"
  macosdir="$awldir/cmd/awl-tray/macos"
  # v0.20.0-3-gabcdef12-dirty -> 0.20.0
  bundle_version="${VERSION#v}"
  bundle_version="${bundle_version%%-*}"

  rm -rf "$app"
  mkdir -p "$app/Contents/MacOS" "$app/Contents/Resources"
  cp "$binary" "$app/Contents/MacOS/awl-tray"
  cp "$icns" "$app/Contents/Resources/AppIcon.icns"
  sed -e "s/@VERSION@/$bundle_version/g" -e "s/@MACOS_MIN_VERSION@/$MACOS_MIN_VERSION/g" \
    "$macosdir/Info.plist" >"$app/Contents/Info.plist"
  plutil -lint "$app/Contents/Info.plist"

  # the whole bundle is signed: the signature of the binary covers Info.plist and resources
  codesign --force -s - "$app"
  codesign --verify --deep --strict "$app"
}

# build for macOS: Anywherelan.app in a dmg
gobuild-macos() {
  name="$1"
  icns="$(mktemp -d)/AppIcon.icns"
  build-macos-icon "$awldir/cmd/awl-tray/macos/AppIcon-1024.png" "$icns"
  for arch in amd64 arm64; do
    archive_name="$name-macos-$arch-$VERSION.dmg"
    filename="$name"
    MACOSX_DEPLOYMENT_TARGET=$MACOS_MIN_VERSION CGO_ENABLED=1 GOOS=darwin GOARCH=$arch go build -tags "$desktop_go_tags" -trimpath -ldflags "-buildid= -s -w -X github.com/anywherelan/awl/config.Version=${VERSION}" -o "$filename"

    minos="$(otool -l "$filename" | awk '
      /LC_BUILD_VERSION/ { found = 1 }
      found && !reported && $1 == "minos" { print $2; reported = 1 }
    ')"
    if [ "$minos" != "$MACOS_MIN_VERSION" ]; then
      echo "error: $filename ($arch) has minos '$minos', expected '$MACOS_MIN_VERSION'"
      exit 1
    fi

    staging="$(mktemp -d)"
    build-macos-app "$filename" "$icns" "$staging/Anywherelan.app"
    ln -s /Applications "$staging/Applications"
    hdiutil create -volname Anywherelan -srcfolder "$staging" -format UDZO -ov "$archive_name"
    hdiutil verify "$archive_name"

    rm -rf "$staging"
    rm "$filename"
    mv "$archive_name" "$builddir"
  done
  rm -rf "${icns%/*}"
}

# build for windows OS
gobuild-windows() {
  name="$1"
  for arch in 386 amd64 arm64; do
    install-wintun "$arch"
    archive_name="$name-windows-$arch-$VERSION.zip"
    filename="$name.exe"
    CGO_ENABLED=0 GOOS=windows GOARCH=$arch go build -tags "$desktop_go_tags" -trimpath -ldflags "-buildid= -s -w -H windowsgui -X github.com/anywherelan/awl/config.Version=${VERSION}" -o "$filename"
    zip "$archive_name" "$filename"
    rm "$filename"
    mv "$archive_name" "$builddir"
  done
}

# build for windows 7 OS
gobuild-windows7() {
  name="$1"
  for arch in 386 amd64; do
    install-wintun "$arch"
    archive_name="$name-windows7-$arch-$VERSION.zip"
    filename="$name.exe"
    CGO_ENABLED=0 GOOS=windows GOARCH=$arch go build -tags "$desktop_go_tags" -trimpath -ldflags "-buildid= -s -w -H windowsgui -X github.com/anywherelan/awl/config.Version=${VERSION} -X github.com/anywherelan/awl/config.IsWindows7=true" -o "$filename"
    zip "$archive_name" "$filename"
    rm "$filename"
    mv "$archive_name" "$builddir"
  done
}

# Commands (functions with "cross" build for different arch-es/OS-es)

# create new build dir, delete static dir
clean() {
  rm -rf build/
  mkdir build
  rm -rf static/
}

# build flutter web
build-web() (
  cd "$awlflutterdir"
  flutter build web --release --no-web-resources-cdn --pwa-strategy=none --csp

  staging=$(mktemp -d)
  trap 'rm -rf "$staging"' EXIT
  cp -r build/web "$staging/web"
  # unused canvaskit variants
  rm -rf "$staging/web/canvaskit/"*symbols "$staging/web/canvaskit/"skwasm* "$staging/web/canvaskit/chromium"

  cd "$awldir"
  # Use zipstatic for reproducible builds with stable entry order and timestamps.
  go run ./tools/zipstatic "$staging/web" "$staging/static.zip"
  rm -rf static/
  mkdir static
  mv "$staging/static.zip" static/
)

# build android library
build-android-lib() {
  cd "$awldir/cmd/gomobile-lib"
  # about `-checklinkname=0` https://github.com/wlynxg/anet#how-to-build-with-go-1230-or-later
  gomobile bind -tags "$validator_go_tag" -androidapi 24 -trimpath \
    -ldflags "-buildid= -linkmode=external -extldflags=-Wl,-z,max-page-size=16384 -s -w -checklinkname=0 -X github.com/anywherelan/awl/config.Version=${VERSION}" \
    -o anywherelan.aar -target=android .
  mkdir -p "$awlflutterdir/android/app/src/main/libs"
  mv anywherelan.aar "$awlflutterdir/android/app/src/main/libs/"
}

# build for android, require android lib
build-android-apk() {
  cd "$awlflutterdir"
  flutter build apk --release
  cp "$awlflutterdir/build/app/outputs/flutter-apk/app-release.apk" "$builddir/awl-android-$VERSION.apk"
}

# build for android
build-android() {
  build-android-lib
  build-android-apk
}

# build server version
build-awl-cross() {
  cd "$awldir/cmd/awl"
  gobuild-linux awl
  gobuild-windows awl
  gobuild-freebsd awl
}

# build desktop version for windows and others OS
build-awl-tray-cross() {
  cd "$awldir/cmd/awl-tray"
  gobuild-linux awl-tray
  gobuild-windows awl-tray
}

# build desktop version based on current environment
build-awl-tray() {
  goos="$(go env GOOS)"
  arch="$(go env GOARCH)"
  filename="awl-tray"
  archive_name="awl-tray-$goos-$arch-$VERSION"
  if [ "$goos" == "windows" ]; then
    install-wintun "$arch"
    filename="$filename.exe"
    archive_name="$archive_name.zip"
  elif [ "$goos" == "linux" ]; then
    archive_name="$archive_name.tar.gz"
  fi
  cd "$awldir/cmd/awl-tray"
  CGO_ENABLED=0 go build -tags "$desktop_go_tags" -trimpath -ldflags "-buildid= -s -w -X github.com/anywherelan/awl/config.Version=${VERSION}" -o "$filename"
  if [ "$goos" == "windows" ]; then
    zip "$archive_name" "$filename"
  elif [ "$goos" == "linux" ]; then
    tar -czf "$archive_name" "$filename"
  fi
  rm "$filename"
  mv "$archive_name" "$builddir"
}

# build server and desktop versions
build-desktop-cross() {
  build-awl-cross
  build-awl-tray-cross
}

case "${1:-default}" in
release)
  clean
  # Fetch the driver before the longer Flutter and Android builds.
  download-wintun
  build-web
  build-android
  build-desktop-cross
  ;;
release-macos)
  cd "$awldir/cmd/awl-tray"
  gobuild-macos awl-tray
  ;;
release-windows7)
  cd "$awldir/cmd/awl"
  gobuild-windows7 awl
  cd "$awldir/cmd/awl-tray"
  gobuild-windows7 awl-tray
  ;;
web)
  build-web
  ;;
android-lib)
  build-android-lib
  ;;
android)
  build-android
  ;;
awl-tray)
  build-awl-tray
  ;;
deps)
  goos=$(go env GOOS)
  if [[ $goos == windows ]]; then
    arch=$(go env GOARCH)
    install-wintun "$arch"
    echo "Wintun installed"
  fi
  ;;
clean)
  clean
  ;;
*)
  printf "unknown command '%s'\n" "${1:-}" >&2
  exit 2
  ;;
esac
