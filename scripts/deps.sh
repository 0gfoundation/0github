#!/usr/bin/env bash
# Fetches the 0G Storage v2 SDKs that go.mod's replace directives point at.
# The repository is private: you need read access to 0gfoundation/0g-storage-v2.
set -euo pipefail
version="${OG_STORAGE_V2_VERSION:-v0.2.0}"
dir="$(cd "$(dirname "$0")/.." && pwd)/third_party/0g-storage-v2"
if [ -d "$dir/.git" ]; then
	git -C "$dir" fetch -q --depth 1 origin tag "$version"
	git -C "$dir" -c advice.detachedHead=false checkout -q "$version"
else
	mkdir -p "$(dirname "$dir")"
	git clone -q --depth 1 --branch "$version" -c advice.detachedHead=false \
		https://github.com/0gfoundation/0g-storage-v2 "$dir"
fi
echo "0g-storage-v2 $version at $dir"
