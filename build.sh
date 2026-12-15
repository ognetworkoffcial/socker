#!/bin/bash
# build.sh — builds the complete Socker release for amd64 + arm64.
# Run from the socker source root:  ./build.sh [output-dir]
set -eu
cd "$(dirname "$0")"

export PATH="$HOME/tools/go/bin:$PATH"
OUT="${1:-dist}"
ARCH="$(uname -m)"
case "$ARCH" in
  x86_64) NATIVE=amd64 ;;
  aarch64|arm64) NATIVE=arm64 ;;
  *) echo "unknown arch $ARCH"; exit 1 ;;
esac
mkdir -p "$OUT"

echo "==> Building socker Go binaries (amd64, arm64)"
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o "$OUT/socker-amd64" ./cmd/socker
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags="-s -w" -o "$OUT/socker-arm64" ./cmd/socker

echo "==> Collecting bundled binaries"
mkdir -p "$OUT/bundle-amd64" "$OUT/bundle-arm64"
# proot static (downloaded from proot-me v5.3.0 release)
PROOT_DIR="$HOME/tools/proot"
[ -f "$PROOT_DIR/proot-x86_64" ] || { echo "missing proot-x86_64"; exit 1; }
[ -f "$PROOT_DIR/proot-aarch64" ] || { echo "missing proot-aarch64"; exit 1; }
cp "$PROOT_DIR/proot-x86_64" "$OUT/bundle-amd64/proot"
cp "$PROOT_DIR/proot-aarch64" "$OUT/bundle-arm64/proot"

for a in amd64 arm64; do
  b="$OUT/bundle-$a"
  cp "$OUT/socker-$a" "$b/socker"
done

# amd64 helpers (native build)
cd helpers
[ -f socker-rlimit ]       || gcc -O2 -Wall -static -o socker-rlimit socker-rlimit.c
[ -f socker-bind-shim.so ] || gcc -O2 -Wall -fPIC -shared -nostdlib -fno-stack-protector -fno-builtin -o socker-bind-shim.so socker-bind-shim.c
CL=/home/z/my-project/workspace/cpulimit/cpulimit-master
ML=/home/z/my-project/workspace/memlimit/memlimit-main
if [ ! -f "$CL/build/cpulimit" ]; then (cd "$CL" && LDFLAGS="-static" make -j2 >/dev/null); fi
if [ ! -f "$ML/memlimit" ]; then (cd "$ML" && LDFLAGS="-static" make >/dev/null); fi
cp "$CL/build/cpulimit" socker-cpulimit-amd64-tmp
cp "$ML/memlimit" socker-memlimit-amd64-tmp
cp socker-cpulimit-amd64-tmp "$OUT/bundle-amd64/cpulimit"
cp socker-memlimit-amd64-tmp "$OUT/bundle-amd64/memlimit"
cp socker-rlimit "$OUT/bundle-amd64/socker-rlimit"
cp socker-bind-shim.so "$OUT/bundle-amd64/socker-bind-shim.so"
rm -f socker-cpulimit-amd64-tmp socker-memlimit-amd64-tmp

# arm64 helpers (prebuilt via cross toolchain)
for f in cpulimit memlimit socker-rlimit; do
  [ -f "$f-arm64" ] || { echo "missing $f-arm64 (cross-compiled)"; exit 1; }
done
cp cpulimit-arm64 "$OUT/bundle-arm64/cpulimit"
cp memlimit-arm64 "$OUT/bundle-arm64/memlimit"
cp socker-rlimit-arm64 "$OUT/bundle-arm64/socker-rlimit"
cp socker-bind-shim-arm64.so "$OUT/bundle-arm64/socker-bind-shim.so"
cd ..

for a in amd64 arm64; do
  pkg="socker-${STORE_VERSION:-1.0.0}-linux-$a"
  staging="$OUT/$pkg"
  rm -rf "$staging"; mkdir -p "$staging/bin" "$staging/share/shim" "$staging/share/completions"
  cp "$OUT/bundle-$a/"* "$staging/bin/"
  cp "$OUT/bundle-$a/socker-bind-shim.so" "$staging/share/shim/socker-bind-shim.so"
  rm -f "$staging/bin/socker-bind-shim.so"
  cp install.sh README.md "$staging/"
  cp share/completions/socker.bash share/completions/socker.zsh "$staging/share/completions/" 2>/dev/null || true
  cp THIRD_PARTY_NOTICES.md "$staging/" 2>/dev/null || true
  chmod +x "$staging/bin/"* "$staging/install.sh"
  (cd "$OUT" && tar -czf "$pkg.tar.gz" "$pkg")
  (cd "$OUT" && zip -qr "$pkg.zip" "$pkg")
  echo "==> Built $OUT/$pkg.tar.gz + $pkg.zip"
done
echo "ALL DONE"
