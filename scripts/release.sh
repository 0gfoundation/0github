#!/usr/bin/env bash
# Builds release archives into dist/: the client tools (git-0g and
# git-remote-0g) for macOS and Linux, and the gateway for Linux, with
# SHA256SUMS. Usage: scripts/release.sh <version, e.g. v0.1.0>
set -euo pipefail
version=${1:?usage: scripts/release.sh <version>}
rm -rf dist && mkdir -p dist
ldflags="-s -w -X main.version=$version"

pack() { # name dir
  (cd dist && tar czf "$1.tar.gz" "$1" && rm -rf "$1")
}

for t in darwin/arm64 darwin/amd64 linux/amd64 linux/arm64; do
  os=${t%/*} arch=${t#*/}
  n="git-0g-$version-$os-$arch"
  mkdir -p "dist/$n"
  CGO_ENABLED=0 GOOS=$os GOARCH=$arch go build -trimpath -ldflags="$ldflags" -o "dist/$n/" ./cmd/git-0g ./cmd/git-remote-0g
  cp LICENSE "dist/$n/"
  {
    echo "0github command-line tools $version ($os/$arch)"
    echo
    echo "  git-0g          log in (once per computer), manage organizations and repositories"
    echo "  git-remote-0g   lets git clone, fetch and push 0g:// URLs"
    echo
    echo "Install: put both on your PATH, e.g."
    echo "  sudo install -m 755 git-0g git-remote-0g /usr/local/bin/"
    if [ "$os" = darwin ]; then
      echo "  sudo xattr -d com.apple.quarantine /usr/local/bin/git-0g /usr/local/bin/git-remote-0g   # unsigned: let macOS run them"
    fi
    echo
    echo "Then:"
    echo "  git-0g login -gateway https://<your 0github site>   # approve the code in your browser"
    echo "  git clone 0g://<namespace>/<repository>"
  } > "dist/$n/INSTALL.txt"
  pack "$n"
done

for arch in amd64 arm64; do
  n="0github-gateway-$version-linux-$arch"
  mkdir -p "dist/$n"
  CGO_ENABLED=0 GOOS=linux GOARCH=$arch go build -trimpath -ldflags="$ldflags" -o "dist/$n/" ./cmd/0github-gateway
  cp LICENSE "dist/$n/"
  cp -r deploy "dist/$n/deploy"
  pack "$n"
done

(cd dist && sha256sum *.tar.gz > SHA256SUMS)
ls -l dist
