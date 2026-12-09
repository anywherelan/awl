#!/bin/bash

awldir=$(pwd)
builddir="$awldir/build"
mkdir -p "$builddir"
awlflutterdir="$awldir/../awl-flutter"
tempdir=$(dirname $(mktemp -u))

wintun_version="wintun-0.14.1"

# minimum macOS version for awl-tray: MACOSX_DEPLOYMENT_TARGET and LSMinimumSystemVersion.
# keep in sync with Go's minimum macOS version
MACOS_MIN_VERSION="13.0"

# until https://github.com/golang/go/issues/37475 is implemented
VERSION=$(git describe --tags --always --abbrev=8 --dirty)

validator_go_tag="validator_novalidatefn"
desktop_go_tags="urfave_cli_no_template,$validator_go_tag"

# download dependencies
download-wintun() {
  echo "check dependencies"

  goos="$(go env GOOS)"
  local force_download="$1"
  if [ "$force_download" != "true" ] && [ "$goos" != "windows" ]; then
    echo "dependencies loaded successfully"
    return
  fi

  if [[ ! -e "$tempdir/$wintun_version" ]]; then
    download_url="https://www.wintun.net/builds/$wintun_version.zip"
    if type "wget" >/dev/null; then
      wget "$download_url"
    elif type "curl" >/dev/null; then
      curl -sSL "$download_url" >"$wintun_version.zip"
    else
      echo "wget or curl could not be found. Please install it"
      exit 1
    fi

    unzip "$wintun_version.zip" -d "$tempdir/$wintun_version"
    rm -f "$wintun_version.zip"
  fi

  echo "dependencies loaded successfully"
}

install-wintun() {
  if [[ ! -e "$tempdir/$wintun_version" ]]; then
    return
  fi
  arch="$1"
  wintunarch="$arch"
  if [ "$arch" == "386" ]; then
    wintunarch="x86"
  fi
  cp "$tempdir/$wintun_version/wintun/bin/$wintunarch/wintun.dll" "$awldir/embeds/wintun.dll"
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
    sips -z "$size" "$size" "$src_png" --out "$iconset/icon_${size}x${size}.png" >/dev/null || exit 1
    sips -z $((size * 2)) $((size * 2)) "$src_png" --out "$iconset/icon_${size}x${size}@2x.png" >/dev/null || exit 1
  done
  iconutil -c icns "$iconset" -o "$out_icns" || exit 1
  rm -rf "$(dirname "$iconset")"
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
  plutil -lint "$app/Contents/Info.plist" || exit 1

  # the whole bundle is signed: the signature of the binary covers Info.plist and resources
  codesign --force -s - "$app" || exit 1
  codesign --verify --deep --strict "$app" || exit 1
}

# build for macOS: Anywherelan.app in a dmg
gobuild-macos() {
  name="$1"
  icns="$(mktemp -d)/AppIcon.icns"
  build-macos-icon "$awldir/cmd/awl-tray/macos/AppIcon-1024.png" "$icns"
  for arch in amd64 arm64; do
    archive_name="$name-macos-$arch-$VERSION.dmg"
    filename="$name"
    MACOSX_DEPLOYMENT_TARGET=$MACOS_MIN_VERSION CGO_ENABLED=1 GOOS=darwin GOARCH=$arch go build -tags "$desktop_go_tags" -trimpath -ldflags "-buildid= -s -w -X github.com/anywherelan/awl/config.Version=${VERSION}" -o "$filename" || exit 1

    minos="$(otool -l "$filename" | awk '/LC_BUILD_VERSION/ {found = 1} found && $1 == "minos" {print $2; exit}')"
    if [ "$minos" != "$MACOS_MIN_VERSION" ]; then
      echo "error: $filename ($arch) has minos '$minos', expected '$MACOS_MIN_VERSION'"
      exit 1
    fi

    staging="$(mktemp -d)"
    build-macos-app "$filename" "$icns" "$staging/Anywherelan.app"
    ln -s /Applications "$staging/Applications"
    hdiutil create -volname Anywherelan -srcfolder "$staging" -format UDZO -ov "$archive_name" || exit 1
    hdiutil verify "$archive_name" || exit 1

    rm -rf "$staging"
    rm "$filename"
    mv "$archive_name" "$builddir"
  done
  rm -rf "$(dirname "$icns")"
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
  cd "$awlflutterdir" || exit 1
  flutter build web --release --no-web-resources-cdn --pwa-strategy=none --csp || exit 1

  staging=$(mktemp -d) || exit 1
  trap 'rm -rf "$staging"' EXIT
  cp -r build/web "$staging/web" || exit 1
  # unused canvaskit variants
  rm -rf "$staging/web/canvaskit/"*symbols "$staging/web/canvaskit/"skwasm* "$staging/web/canvaskit/chromium"

  cd "$awldir" || exit 1
  # Use zipstatic for reproducible builds with stable entry order and timestamps.
  go run ./tools/zipstatic "$staging/web" "$staging/static.zip" || exit 1
  rm -rf static/ && mkdir static && mv "$staging/static.zip" static/
)

# build android library
build-android-lib() {
  cd "$awldir/cmd/gomobile-lib"
  # about `-checklinkname=0` https://github.com/wlynxg/anet#how-to-build-with-go-1230-or-later
  gomobile bind -tags "$validator_go_tag" -androidapi 24 -trimpath \
    -ldflags "-buildid= -linkmode=external -extldflags=-Wl,-z,max-page-size=16384 -s -w -checklinkname=0 -X github.com/anywherelan/awl/config.Version=${VERSION}" \
    -o anywherelan.aar -target=android . || { echo "gomobile bind failed"; exit 1; }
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
  download-wintun true
  build-web || exit 1
  build-android
  build-desktop-cross
  ;;
release-macos)
  cd "$awldir/cmd/awl-tray"
  gobuild-macos awl-tray
  ;;
release-windows7)
  download-wintun true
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
  download-wintun
  build-awl-tray
  ;;
deps)
  download-wintun
  install-wintun "$(go env GOARCH)"
  ;;
clean)
  clean
  ;;
*)
  echo "unknown command '$@'"
  ;;
esac
