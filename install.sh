#!/usr/bin/env bash
# Install Alex, the coding agent of Openapi, from its GitHub releases.
#
#   curl -fsSL https://github.com/openapi/openapi-alex/releases/latest/download/install.sh | bash
#
# This script is itself a file of the release, next to the builds it installs.
#
# Environment:
#   ALEX_VERSION       release to install, e.g. v0.1.0 (default: the latest)
#   ALEX_INSTALL_DIR   where to put the binary (default: ~/.local/bin)
#
# Linux and macOS, x86_64 and ARM64. On Windows, see the README.

set -euo pipefail

# Everything is in functions called on the last line, so that a download cut
# in the middle runs nothing.
step() { printf '==> %s\n' "$*"; }
die() {
  printf 'error: %s\n' "$*" >&2
  exit 1
}

main() {
  local releases="https://github.com/openapi/openapi-alex/releases"
  local dir="${ALEX_INSTALL_DIR:-$HOME/.local/bin}"
  local version="${ALEX_VERSION:-}"
  local os arch base file tmp expected actual

  command -v curl >/dev/null 2>&1 || die "curl is required"

  case "$(uname -s)" in
    Linux) os=linux ;;
    Darwin) os=darwin ;;
    *) die "unsupported system: $(uname -s). On Windows, use the zip on $releases/latest" ;;
  esac
  case "$(uname -m)" in
    x86_64 | amd64) arch=amd64 ;;
    arm64 | aarch64) arch=arm64 ;;
    *) die "unsupported architecture: $(uname -m)" ;;
  esac
  # Rosetta reports x86_64 on Apple Silicon: prefer the native build.
  if [ "$os" = darwin ] && [ "$(sysctl -n hw.optional.arm64 2>/dev/null || echo 0)" = 1 ]; then
    arch=arm64
  fi

  base="$releases/latest/download"
  if [ -n "$version" ]; then
    base="$releases/download/v${version#v}"
  fi
  base="${ALEX_DOWNLOAD_URL:-$base}" # for the tests
  file="alex-$os-$arch.tar.gz"
  tmp="$(mktemp -d)" # left to the system's own cleanup

  step "Downloading Alex ${version:-(latest)} for $os/$arch"
  curl -fsSL -o "$tmp/$file" "$base/$file" || die "cannot download $base/$file"
  curl -fsSL -o "$tmp/SHA256SUMS" "$base/SHA256SUMS" || die "cannot download the checksums"

  expected="$(awk -v f="$file" '$2 == f { print $1 }' "$tmp/SHA256SUMS")"
  if command -v sha256sum >/dev/null 2>&1; then
    actual="$(sha256sum "$tmp/$file" | cut -d' ' -f1)"
  else
    actual="$(shasum -a 256 "$tmp/$file" | cut -d' ' -f1)"
  fi
  if [ -z "$expected" ] || [ "$expected" != "$actual" ]; then
    die "wrong checksum for $file: nothing was installed"
  fi
  step "Checksum verified"

  tar -xzf "$tmp/$file" -C "$tmp" alex
  mkdir -p "$dir"
  # Through a rename, so that a running Alex can be updated.
  install -m 0755 "$tmp/alex" "$dir/.alex.new"
  mv -f "$dir/.alex.new" "$dir/alex"
  step "Installed $("$dir/alex" --version) in $dir"

  case ":$PATH:" in
    *":$dir:"*) ;;
    *)
      printf '\n%s is not on your PATH. Add it with:\n' "$dir"
      printf "    echo 'export PATH=\"%s:\$PATH\"' >> ~/.%src\n" "$dir" "$(basename "${SHELL:-bash}")"
      ;;
  esac
  printf '\nStart it in a project and type /login:\n    alex\n'
}

main "$@"
