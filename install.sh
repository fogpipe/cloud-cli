#!/bin/sh
# fpcloud installer.
#
#   curl -fsSL https://raw.githubusercontent.com/fogpipe/cloud-cli/main/install.sh | sh
#
# Env overrides:
#   FPCLOUD_VERSION      version to install (default: latest release), e.g. v0.57.0
#   FPCLOUD_INSTALL_DIR  install directory (default: /usr/local/bin, else ~/.local/bin)
set -eu

REPO="fogpipe/cloud-cli"

err() { printf 'error: %s\n' "$1" >&2; exit 1; }

# --- detect platform ---
os=$(uname -s)
case "$os" in
  Darwin) os=darwin ;;
  Linux)  os=linux ;;
  MINGW*|MSYS*|CYGWIN*) err "on Windows, install from PowerShell: irm https://raw.githubusercontent.com/${REPO}/main/install.ps1 | iex" ;;
  *) err "unsupported OS: $os (fpcloud ships macOS, Linux and Windows binaries)" ;;
esac
arch=$(uname -m)
case "$arch" in
  x86_64|amd64) arch=amd64 ;;
  arm64|aarch64) arch=arm64 ;;
  *) err "unsupported architecture: $arch" ;;
esac
asset="fpcloud-${os}-${arch}"

# --- resolve version ---
version="${FPCLOUD_VERSION:-}"
if [ -z "$version" ]; then
  version=$(curl -fsS -o /dev/null -w '%{redirect_url}' "https://github.com/${REPO}/releases/latest")
  version=${version##*/}
  [ -n "$version" ] || err "could not resolve the latest release"
fi
base="https://github.com/${REPO}/releases/download/${version}"

# --- download + verify ---
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
printf 'Downloading fpcloud %s (%s/%s)...\n' "$version" "$os" "$arch"
curl -fsSL -o "${tmp}/${asset}" "${base}/${asset}" || err "download failed for ${asset} at ${version}"
curl -fsSL -o "${tmp}/${asset}.sha256" "${base}/${asset}.sha256" || err "could not fetch the checksum for ${asset} at ${version}; refusing to install unverified"
( cd "$tmp" && if command -v sha256sum >/dev/null 2>&1; then sha256sum -c "${asset}.sha256"; \
  else shasum -a 256 -c "${asset}.sha256"; fi ) >/dev/null || err "checksum verification failed"
printf 'Checksum verified.\n'
chmod +x "${tmp}/${asset}"

# --- install ---
dir="${FPCLOUD_INSTALL_DIR:-/usr/local/bin}"
if [ ! -d "$dir" ] || [ ! -w "$dir" ]; then
  if [ -w "$(dirname "$dir")" ] 2>/dev/null; then :; else dir="$HOME/.local/bin"; fi
fi
mkdir -p "$dir" 2>/dev/null || true
if [ -w "$dir" ]; then
  mv "${tmp}/${asset}" "${dir}/fpcloud"
else
  printf 'Installing to %s requires sudo...\n' "$dir"
  sudo mv "${tmp}/${asset}" "${dir}/fpcloud"
fi

printf '\n\342\234\223 Installed fpcloud %s to %s/fpcloud\n' "$version" "$dir"
case ":$PATH:" in
  *":$dir:"*) : ;;
  *) printf '  Add it to your PATH:  export PATH="%s:$PATH"\n' "$dir" ;;
esac
printf '  Next:  fpcloud login   # then: fpcloud switch / app deploy\n'
