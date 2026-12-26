#!/bin/sh
# Installs or updates Lumino to the latest release on Linux and macOS:
#
#   curl -fsSL https://twoojoo.github.io/lumino/install.sh | sh
#
# Linux: ~/.local/bin/lumino with its menu entry, no root needed. When Lumino
# is already installed as a .deb or .rpm, that package is updated instead
# (sudo asks for the password).
# macOS: Lumino.app in /Applications, or ~/Applications if that isn't writable.
#
# The download must match SHA256SUMS.txt; where OpenSSL 3 is available the
# signature of SHA256SUMS.txt (Lumino release key) is verified too.
set -eu

RELEASE="https://github.com/twoojoo/lumino/releases/latest/download"
PUBLIC_KEY="CK1TEM6TZg/WTFIoj/e46uM9J5TtSx7RFQ5P6fUXFGE="

say() { printf '%s\n' "$*"; }
die() { printf 'lumino: %s\n' "$*" >&2; exit 1; }
get() { curl -L --proto =https "$@"; }
have() { command -v "$1" >/dev/null 2>&1; }

as_root() {
  if [ "$(id -u)" = 0 ]; then "$@"
  elif have sudo; then sudo "$@"
  else die "root is needed to update the installed package, and sudo is missing"
  fi
}

# "curl … | sudo sh" would install in the home of root
not_sudo() {
  if [ "$(id -u)" = 0 ] && [ -n "${SUDO_USER:-}" ]; then die "run the command without sudo: Lumino is installed for your user"; fi
}

verify_signature() {
  case "$(openssl version 2>/dev/null || true)" in
    "OpenSSL "[3-9]*) ;;
    *) return 0 ;;
  esac
  get -fsS -o "$tmp/sums.sig" "$RELEASE/SHA256SUMS.txt.sig" || die "can't download the release signature"
  # an ed25519 public key in PEM is a fixed prefix and the raw key
  printf -- '-----BEGIN PUBLIC KEY-----\nMCowBQYDK2VwAyEA%s\n-----END PUBLIC KEY-----\n' "$PUBLIC_KEY" > "$tmp/key.pem"
  openssl base64 -d -A -in "$tmp/sums.sig" -out "$tmp/sums.raw" 2>/dev/null || die "the release signature is malformed"
  openssl pkeyutl -verify -pubin -inkey "$tmp/key.pem" -rawin -in "$tmp/sums" -sigfile "$tmp/sums.raw" >/dev/null 2>&1 ||
    die "the release is not signed by the Lumino release key: nothing was installed"
}

# fetch <pattern>: downloads the release file whose name matches the pattern
# (basic regular expression) and verifies it; sets $file.
fetch() {
  get -fsS -o "$tmp/sums" "$RELEASE/SHA256SUMS.txt" || die "can't reach the releases on GitHub"
  verify_signature
  name="$(sed -n "s/^[0-9a-f]\{64\} [ *]\(lumino[-_][0-9A-Za-z._-]*\)\$/\1/p" "$tmp/sums" | grep -e "$1\$" | head -n 1)" || true
  [ -n "$name" ] || die "the latest release has no package for this system"
  file="$tmp/$name"
  say "Downloading $name"
  get -f --progress-bar -o "$file" "$RELEASE/$name" || die "download failed"
  want="$(awk -v n="$name" '$2 == n || $2 == "*" n { print $1 }' "$tmp/sums")"
  if have sha256sum; then got="$(sha256sum < "$file")"; else got="$(shasum -a 256 < "$file")"; fi
  [ "${got%% *}" = "$want" ] || die "checksum mismatch for $name: nothing was installed"
}

install_deb() {
  fetch "_$arch\.deb"
  if have apt-get; then as_root apt-get install -y "$file"; else as_root dpkg -i "$file"; fi
}

install_rpm() {
  fetch "\.$rpmarch\.rpm"
  if have dnf; then as_root dnf install -y "$file"
  elif have zypper; then as_root zypper --non-interactive install --allow-unsigned-rpm "$file"
  else as_root rpm -U --replacepkgs "$file"
  fi
}

install_tarball() {
  not_sudo
  fetch "-linux-$arch\.tar\.gz"
  tar -xzf "$file" -C "$tmp"
  src="${file%.tar.gz}"
  bin="$HOME/.local/bin"
  data="${XDG_DATA_HOME:-$HOME/.local/share}"
  icons="$data/icons/hicolor/256x256/apps"
  mkdir -p "$bin" "$data/applications" "$data/doc/lumino" "$icons"
  # tried first and then renamed into place: a version that can't start here
  # doesn't replace a working one, and a running Lumino isn't disturbed
  new="$bin/.lumino.new"
  cp "$src/lumino" "$new"
  chmod 755 "$new"
  if ! version="$("$new" --version 2>&1)"; then
    say "$version" >&2
    die "this version doesn't start on this system, nothing was installed: it needs glibc 2.34 or later and the Wayland, X11, xkbcommon and EGL libraries of a desktop"
  fi
  mv -f "$new" "$bin/lumino"
  cp "$src/lumino-256.png" "$icons/lumino.png"
  cp "$src/THIRD_PARTY_NOTICES.txt" "$data/doc/lumino/"
  awk -v exe="$bin/lumino" '/^Exec=/ { print "Exec=\"" exe "\" %U"; next } { print }' \
    "$src/lumino.desktop" > "$data/applications/lumino.desktop"
  if have update-desktop-database; then update-desktop-database "$data/applications" >/dev/null 2>&1 || true; fi

  say "Installed $version in $bin/lumino"
  case ":$PATH:" in
    *":$bin:"*) say "Start it from the applications menu, or run: lumino" ;;
    *) say "Start it from the applications menu, or run: $bin/lumino" ;;
  esac
  other="$(command -v lumino || true)"
  if [ -n "$other" ] && [ "$other" != "$bin/lumino" ]; then
    say "Note: another copy comes first in your PATH: $other"
  fi
}

install_mac() {
  not_sudo
  major="$(sw_vers -productVersion | cut -d. -f1)"
  [ "$major" -ge 12 ] || die "macOS 12 or later is needed"
  fetch "-macos-universal\.zip"
  apps=/Applications
  # an installed copy is updated where it is
  if [ ! -w "$apps" ] || { [ -d "$HOME/Applications/Lumino.app" ] && [ ! -d "$apps/Lumino.app" ]; }; then
    apps="$HOME/Applications"
    mkdir -p "$apps"
  fi
  # unpacked next to the final place, then swapped with the old version
  stage="$(mktemp -d "$apps/.lumino-install.XXXXXX")"
  ditto -x -k "$file" "$stage"
  [ -x "$stage/Lumino.app/Contents/MacOS/lumino" ] || die "Lumino.app not found in the archive"
  version="$("$stage/Lumino.app/Contents/MacOS/lumino" --version)" || die "this version doesn't start on this Mac: nothing was installed"
  trap '' HUP INT TERM # not between the two moves
  if [ -e "$apps/Lumino.app" ]; then
    mv "$apps/Lumino.app" "$stage/previous.app" || die "can't replace $apps/Lumino.app: nothing was installed"
  fi
  if ! mv "$stage/Lumino.app" "$apps/Lumino.app"; then
    if [ -e "$stage/previous.app" ] && ! mv "$stage/previous.app" "$apps/Lumino.app"; then
      kept="$stage/previous.app"
      stage="" # not deleted at exit
      die "can't write $apps/Lumino.app; the previous version is in $kept"
    fi
    die "can't write $apps/Lumino.app"
  fi
  say "Installed $version in $apps/Lumino.app"
}

# in a function: a download cut halfway runs nothing
main() {
  have curl || die "curl is needed"
  stage="" new=""
  tmp="$(mktemp -d)"
  trap 'rm -rf "$tmp" ${stage:+"$stage"} ${new:+"$new"}' EXIT
  trap 'exit 1' HUP INT TERM
  chmod 755 "$tmp" # apt reads the package as another user

  case "$(uname -s)" in
    Darwin) install_mac ;;
    Linux)
      case "$(uname -m)" in
        x86_64 | amd64) arch=amd64 rpmarch=x86_64 ;;
        aarch64 | arm64) arch=arm64 rpmarch=aarch64 ;;
        *) die "there is no package for $(uname -m)" ;;
      esac
      if have dpkg-query && dpkg-query -W -f='${Status}' lumino 2>/dev/null | grep -q "ok installed"; then install_deb
      elif have rpm && rpm -q lumino >/dev/null 2>&1; then install_rpm
      else install_tarball
      fi ;;
    *) die "this script is for Linux and macOS; on Windows use install.ps1" ;;
  esac
  say "If Lumino is open, restart it to use this version."
}

main
