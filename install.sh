#!/bin/sh
# Socker installer — no root, no sudo required.
# Installs everything under ~/.socker and symlinks the CLI into ~/.local/bin.
set -eu

SCRIPT_DIR=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
SOCKER_HOME="${SOCKER_HOME:-$HOME/.socker}"
BIN_DIR="${SOCKER_BIN_DIR:-$HOME/.local/bin}"

ARCH=$(uname -m)
case "$ARCH" in
  x86_64) ARCH_OK=1 ;;
  aarch64|arm64) ARCH_OK=1 ;;
  *) echo "socker installer: unsupported architecture '$ARCH' (needs x86_64 or aarch64)"; exit 1 ;;
esac

echo "==> Installing Socker into $SOCKER_HOME"
mkdir -p "$SOCKER_HOME/bin" "$SOCKER_HOME/share/shim" "$SOCKER_HOME/share/completions" \
         "$SOCKER_HOME/images" "$SOCKER_HOME/containers" "$BIN_DIR"

cp "$SCRIPT_DIR/bin/socker"        "$SOCKER_HOME/bin/socker"
cp "$SCRIPT_DIR/bin/proot"         "$SOCKER_HOME/bin/proot"
cp "$SCRIPT_DIR/bin/cpulimit"      "$SOCKER_HOME/bin/cpulimit"
cp "$SCRIPT_DIR/bin/memlimit"      "$SOCKER_HOME/bin/memlimit"
cp "$SCRIPT_DIR/bin/socker-rlimit" "$SOCKER_HOME/bin/socker-rlimit"
cp "$SCRIPT_DIR/share/shim/socker-bind-shim.so" "$SOCKER_HOME/share/shim/socker-bind-shim.so"
chmod +x "$SOCKER_HOME/bin/"*
for f in "$SCRIPT_DIR"/share/completions/*; do
  [ -f "$f" ] && cp "$f" "$SOCKER_HOME/share/completions/" || true
done

# CLI on PATH
ln -sf "$SOCKER_HOME/bin/socker" "$BIN_DIR/socker"
chmod +x "$SOCKER_HOME/bin/socker"

# default config
if [ ! -f "$SOCKER_HOME/config.json" ]; then
  printf '{\n  "registry": "https://socker.shivambroog.bond"\n}\n' > "$SOCKER_HOME/config.json"
  chmod 600 "$SOCKER_HOME/config.json"
fi

echo "==> Installed: socker $(cat "$SCRIPT_DIR/bin/VERSION" 2>/dev/null || echo 1.0.0)"

case ":$PATH:" in
  *":$BIN_DIR:"*) ;;
  *) echo ""
     echo "   Add Socker to your PATH (do this once):"
     echo ""
     echo '   echo '\''export PATH="$HOME/.local/bin:$PATH"'\'' >> ~/.bashrc && source ~/.bashrc'
     echo ""
     ;;
esac

echo "==> Verify the installation:"
echo "       socker version"
echo "       socker doctor"
echo "       socker search alpine"
echo "       socker pull shivam/alpine:3.21"
echo "       socker run shivam/alpine:3.21 /bin/echo hello-from-socker"
echo ""
echo "Socker runs entirely without root: proot isolation, userspace networking,"
echo "memlimit/cpulimit/ulimit enforcement. Hub: https://socker.shivambroog.bond"
