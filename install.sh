#!/bin/sh
# agentctl installer: downloads a prebuilt release, verifies its checksum and
# installs the binary. No Go toolchain needed.
#
#   curl -fsSL https://raw.githubusercontent.com/ntkumar/agentctl/main/install.sh | sh
#   curl -fsSL .../install.sh | sh -s -- --service     # also run it at login (systemd user unit)
#
# Options (or environment variables):
#   --version vX.Y.Z   AGENTCTL_VERSION        release tag to install (default: latest)
#   --dir DIR          AGENTCTL_INSTALL_DIR    install directory (default: ~/.local/bin)
#   --service                                  run it at login: systemd user unit (Linux) or launchd agent (macOS)
#   AGENTCTL_REPO            GitHub owner/name  (default: ntkumar/agentctl)
#   AGENTCTL_DOWNLOAD_BASE   release base URL   (default: https://github.com/$AGENTCTL_REPO/releases)
set -eu

REPO="${AGENTCTL_REPO:-ntkumar/agentctl}"
VERSION="${AGENTCTL_VERSION:-latest}"
BIN_DIR="${AGENTCTL_INSTALL_DIR:-$HOME/.local/bin}"
BASE="${AGENTCTL_DOWNLOAD_BASE:-https://github.com/$REPO/releases}"
SERVICE=0

say() { printf '%s\n' "$*"; }
die() { printf 'install: %s\n' "$*" >&2; exit 1; }
have() { command -v "$1" >/dev/null 2>&1; }

fetch() { # fetch URL DEST
  if have curl; then curl -fsSL -o "$2" "$1"
  elif have wget; then wget -qO "$2" "$1"
  else die "need curl or wget"; fi
}

sha256_of() {
  if have sha256sum; then sha256sum "$1" | cut -d' ' -f1
  elif have shasum; then shasum -a 256 "$1" | cut -d' ' -f1
  else die "need sha256sum or shasum to verify the download"; fi
}

latest_tag() {
  have curl || die "resolving the latest release needs curl; set AGENTCTL_VERSION=vX.Y.Z instead"
  url=$(curl -fsSLI -o /dev/null -w '%{url_effective}' "$BASE/latest") || die "could not reach $BASE/latest"
  tag=${url##*/}
  case $tag in v[0-9]*) say "$tag" ;; *) die "no published release found at $BASE" ;; esac
}

install_systemd_service() { # $1 = extracted archive dir
  have systemctl || die "--service needs systemd"
  unit_dir="${XDG_CONFIG_HOME:-$HOME/.config}/systemd/user"
  mkdir -p "$unit_dir"
  sed "s#%h/.local/bin/agentctl#$BIN_DIR/agentctl#" "$1/deploy/agentctl.service" > "$unit_dir/agentctl.service"
  systemctl --user daemon-reload
  systemctl --user enable --now agentctl
  say "Service started. Dashboard link: $BIN_DIR/agentctl url"
}

install_launchd_service() { # $1 = extracted archive dir
  have launchctl || die "--service needs launchctl"
  label=dev.ntkumar.agentctl
  agents_dir="$HOME/Library/LaunchAgents"
  plist="$agents_dir/$label.plist"
  domain="gui/$(id -u)"
  mkdir -p "$agents_dir" "$HOME/Library/Logs"
  sed -e "s#__BIN__#$BIN_DIR/agentctl#" -e "s#__HOME__#$HOME#" "$1/deploy/$label.plist" > "$plist"
  launchctl bootout "$domain/$label" >/dev/null 2>&1 || true # replace a running copy on upgrade
  launchctl bootstrap "$domain" "$plist" || die "launchctl could not load $plist (log in to a desktop session and retry)"
  launchctl kickstart "$domain/$label" >/dev/null 2>&1 || true
  say "Service loaded ($label). Dashboard link: $BIN_DIR/agentctl url"
  say "Logs: $HOME/Library/Logs/agentctl.log   Stop: launchctl bootout $domain/$label"
}

usage() {
  cat <<'USAGE'
Usage: install.sh [--version vX.Y.Z] [--dir DIR] [--service]
  --version  release tag to install (default: latest; env AGENTCTL_VERSION)
  --dir      install directory (default: ~/.local/bin; env AGENTCTL_INSTALL_DIR)
  --service  run agentctl at login (systemd user unit on Linux, launchd agent on macOS)
USAGE
}

main() {
  while [ $# -gt 0 ]; do
    case $1 in
      --version) [ $# -ge 2 ] || die "--version needs a value"; VERSION=$2; shift 2 ;;
      --dir)     [ $# -ge 2 ] || die "--dir needs a value"; BIN_DIR=$2; shift 2 ;;
      --service) SERVICE=1; shift ;;
      -h|--help) usage; exit 0 ;;
      *) die "unknown option: $1" ;;
    esac
  done

  if [ "$SERVICE" = 1 ]; then # the unit/plist is filled in with sed, so reject paths that would break it up front
    case "$BIN_DIR$HOME" in *'#'*|*'&'*|*\\*) die "--service: install paths containing # & or backslash are not supported" ;; esac
  fi

  case $(uname -s) in
    Linux)  os=linux ;;
    Darwin) os=darwin ;;
    *) die "unsupported OS $(uname -s): agentctl supports Linux and macOS (Windows: use WSL2)" ;;
  esac
  case $(uname -m) in
    x86_64|amd64)  arch=amd64 ;;
    aarch64|arm64) arch=arm64 ;;
    *) die "unsupported CPU architecture $(uname -m)" ;;
  esac

  tag=$VERSION
  [ "$tag" = latest ] && tag=$(latest_tag)
  case $tag in v*) ;; *) tag=v$tag ;; esac
  ver=${tag#v}
  archive="agentctl_${ver}_${os}_${arch}.tar.gz"

  tmp=$(mktemp -d) || die "cannot create a temp dir"
  trap 'rm -rf "$tmp"' EXIT INT TERM

  say "Installing agentctl $tag ($os/$arch)"
  fetch "$BASE/download/$tag/$archive" "$tmp/$archive" ||
    die "download failed: $BASE/download/$tag/$archive (is there a $os/$arch build of $tag?)"
  fetch "$BASE/download/$tag/checksums.txt" "$tmp/checksums.txt" || die "could not download checksums.txt"

  want=$(awk -v f="$archive" '$2 == f { print $1 }' "$tmp/checksums.txt")
  [ -n "$want" ] || die "$archive is not listed in checksums.txt"
  got=$(sha256_of "$tmp/$archive")
  [ "$got" = "$want" ] || die "checksum mismatch for $archive (expected $want, got $got); refusing to install"

  tar -xzf "$tmp/$archive" -C "$tmp" || die "could not extract $archive"
  [ -f "$tmp/agentctl" ] || die "archive does not contain the agentctl binary"
  mkdir -p "$BIN_DIR"
  install -m 755 "$tmp/agentctl" "$BIN_DIR/agentctl"
  say "Installed $BIN_DIR/agentctl ($("$BIN_DIR/agentctl" version 2>/dev/null || echo unknown))"

  if [ "$SERVICE" = 1 ]; then
    if [ "$os" = linux ]; then
      install_systemd_service "$tmp"
    else
      install_launchd_service "$tmp"
    fi
  fi

  case ":$PATH:" in
    *":$BIN_DIR:"*) ;;
    *) say "Note: $BIN_DIR is not on your PATH. Add it, or run $BIN_DIR/agentctl directly." ;;
  esac
  say ""
  say "Run:  agentctl        # prints the dashboard URL (http://127.0.0.1:7777/#token=...)"
}

main "$@"
