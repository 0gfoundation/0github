#!/bin/sh
# Installs 0git and git-remote-0g, 0github's command-line tools:
#
#   curl -fsSL https://raw.githubusercontent.com/0gfoundation/0github/main/install.sh | sh
#
# It downloads the latest release for this computer (macOS or Linux, x86-64
# or arm64) from GitHub, checks it against the release's SHA256SUMS, and
# puts both programs in /usr/local/bin (with sudo if needed), or in
# ~/.local/bin when that is not possible. Settings, all optional:
#
#   ZEROGIT_VERSION=v0.1.0   a release other than the latest
#   INSTALL_DIR=~/bin        where to put the programs
#   ZEROGIT_GATEWAY=https:// the 0github site, named in the next steps
set -eu

repo="0gfoundation/0github"
say() { printf '%s\n' "$*"; }
die() { printf '0git install: %s\n' "$*" >&2; exit 1; }

command -v curl >/dev/null 2>&1 || die "curl is needed"
command -v tar >/dev/null 2>&1 || die "tar is needed"

case "$(uname -s)" in
Darwin) os=darwin ;;
Linux) os=linux ;;
*) die "$(uname -s) is not supported yet: macOS and Linux are" ;;
esac
case "$(uname -m)" in
x86_64 | amd64) arch=amd64 ;;
arm64 | aarch64) arch=arm64 ;;
*) die "$(uname -m) is not supported yet: x86-64 and arm64 are" ;;
esac

version="${ZEROGIT_VERSION:-}"
if [ -z "$version" ]; then
	latest=$(curl -fsSLI -o /dev/null -w '%{url_effective}' "https://github.com/$repo/releases/latest") ||
		die "could not reach GitHub to find the latest release"
	version="${latest##*/}"
fi
case "$version" in
v*) ;;
*) die "no release found (got \"$version\")" ;;
esac

name="0git-$version-$os-$arch"
base="https://github.com/$repo/releases/download/$version"
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT INT TERM

say "Downloading 0git $version for $os/$arch..."
curl -fsSL -o "$tmp/$name.tar.gz" "$base/$name.tar.gz" || die "could not download $base/$name.tar.gz"
curl -fsSL -o "$tmp/SHA256SUMS" "$base/SHA256SUMS" || die "could not download the release's SHA256SUMS"

want=$(grep " $name.tar.gz\$" "$tmp/SHA256SUMS" | cut -d' ' -f1)
[ -n "$want" ] || die "$name.tar.gz is not in SHA256SUMS"
if command -v sha256sum >/dev/null 2>&1; then
	got=$(sha256sum "$tmp/$name.tar.gz" | cut -d' ' -f1)
else
	got=$(shasum -a 256 "$tmp/$name.tar.gz" | cut -d' ' -f1)
fi
[ "$got" = "$want" ] || die "checksum mismatch for $name.tar.gz: refusing to install it"

tar -xzf "$tmp/$name.tar.gz" -C "$tmp"

# put installs both programs in $1, with $2 (sudo or nothing) in front.
put() {
	$2 mkdir -p "$1" 2>/dev/null || return 1
	for p in 0git git-remote-0g; do
		$2 install -m 755 "$tmp/$name/$p" "$1/$p" 2>/dev/null || {
			$2 cp "$tmp/$name/$p" "$1/$p" && $2 chmod 755 "$1/$p"
		} 2>/dev/null || return 1
	done
}

dir="${INSTALL_DIR:-}"
if [ -n "$dir" ]; then
	# Where it was asked to go, or nowhere.
	put "$dir" "" || die "could not write to $dir (set INSTALL_DIR to a folder you own)"
else
	dir="${ZEROGIT_SYSTEM_DIR:-/usr/local/bin}" # overridden by tests only
	sudo=""
	if [ ! -w "$dir" ]; then
		# sudo asks for a password on the terminal, even when this script
		# is piped in. A terminal does not mean this user may use sudo:
		# sudo -v finds out, and on any failure (no terminal, no sudo, not
		# allowed, a wrong password) the programs go in ~/.local/bin.
		sudo=none
		if command -v sudo >/dev/null 2>&1; then
			if sudo -n true 2>/dev/null; then
				sudo=sudo
			elif [ -e /dev/tty ] && (: </dev/tty) 2>/dev/null; then
				say "Installing in $dir takes sudo (Ctrl-C and set INSTALL_DIR to choose another folder)."
				# shellcheck disable=SC2024 # the terminal is for sudo's prompt
				if sudo -v </dev/tty; then
					sudo=sudo
				fi
			fi
		fi
	fi
	if [ "$sudo" = none ] || ! put "$dir" "$sudo"; then
		dir="$HOME/.local/bin"
		say "Installing in $dir instead."
		put "$dir" "" || die "could not write to $dir (set INSTALL_DIR to a folder you own)"
	fi
fi
say "Installed 0git and git-remote-0g $version in $dir."

case ":$PATH:" in
*":$dir:"*) ;;
*) say "" && say "$dir is not on your PATH: add it, e.g. echo 'export PATH=\"$dir:\$PATH\"' >> ~/.profile" ;;
esac
if ! command -v git >/dev/null 2>&1; then
	say ""
	say "0git runs git: install git too."
fi

site="${ZEROGIT_GATEWAY:-https://<your 0github site>}"
say ""
say "Next:"
say "  0git login -gateway $site     # once per computer: approve it in your browser"
say "  0git clone <namespace>/<repository>"
