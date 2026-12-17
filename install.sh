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
#   ZEROGIT_LOGIN=yes|no     whether that site pairs computers (0git login)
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

# put installs both programs in $1, with $2 (sudo or nothing) in front. Both
# are copied next to their targets first, then renamed into place, and the
# previous 0git is kept until the helper is in too: a failure leaves the
# folder's previous pair as it was, never a new 0git with an old helper.
# Another installer at work on the same folder waits for this one (a lock
# directory) and uses names of its own, so two upgrades at once leave one
# whole release, not one program of each (#33).
put() {
	$2 mkdir -p "$1" 2>/dev/null || return 1
	lock="$1/.0git-install.lock"
	tries=0
	until $2 mkdir "$lock" 2>/dev/null; do
		tries=$((tries + 1))
		if [ "$tries" -ge "${ZEROGIT_LOCK_WAIT:-30}" ]; then # overridden by tests only
			say "Another 0git install is running in $1 (if not, remove $lock)."
			return 1
		fi
		sleep 1
	done
	n="$1/.0git.new.$$" h="$1/.git-remote-0g.new.$$" o="$1/.0git.old.$$"
	putpair "$1" "$2"
	ok=$?
	$2 rm -f "$n" "$h" "$o" 2>/dev/null
	$2 rmdir "$lock" 2>/dev/null
	return $ok
}

# putpair does put's work in $1 under its lock, with its names $n, $h, $o.
putpair() {
	if ! { $2 cp "$tmp/$name/0git" "$n" && $2 chmod 755 "$n" &&
		$2 cp "$tmp/$name/git-remote-0g" "$h" && $2 chmod 755 "$h"; } 2>/dev/null; then
		return 1
	fi
	had=""
	if [ -e "$1/0git" ]; then
		$2 mv -f "$1/0git" "$o" 2>/dev/null || return 1
		had=1
	fi
	if $2 mv -f "$n" "$1/0git" 2>/dev/null && $2 mv -f "$h" "$1/git-remote-0g" 2>/dev/null; then
		return 0
	fi
	if [ -n "$had" ]; then
		$2 mv -f "$o" "$1/0git" 2>/dev/null
	else
		$2 rm -f "$1/0git" 2>/dev/null
	fi
	return 1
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
# Another copy earlier on PATH (an older pair in /usr/local/bin, say,
# when this one went in ~/.local/bin) is the one git runs.
for p in 0git git-remote-0g; do
	found=$(command -v "$p" 2>/dev/null || true)
	if [ -n "$found" ] && [ "$found" != "$dir/$p" ]; then
		say "" && say "Another $p comes first on your PATH: $found. Remove it, or put $dir before it."
	fi
done
if ! command -v git >/dev/null 2>&1; then
	say ""
	say "0git runs git: install git too."
fi

site="${ZEROGIT_GATEWAY:-https://<your 0github site>}"
say ""
say "Next:"
# A site's own installer says whether it pairs computers through the
# browser (0git login); a site without an account service does not, and
# takes a wallet configured with git instead (#105).
case "${ZEROGIT_LOGIN:-}" in
yes)
	say "  0git login -gateway $site     # once per computer: approve it in your browser"
	;;
no)
	say "  git config --global zerog.gateway $site"
	say "  git config --global zerog.walletKeyFile ~/.0g/wallet.key"
	say "  git config --global zerog.keyFile ~/.0g/storage.key"
	;;
*)
	say "  0git login -gateway $site     # if the site offers browser sign-in: once per computer"
	say "  # otherwise, follow the setup steps on the site's home page"
	;;
esac
say "  0git clone <namespace>/<repository>"
