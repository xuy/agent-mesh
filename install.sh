#!/bin/sh
# Install the mesh binary for this platform.
#
#   curl -fsSL https://raw.githubusercontent.com/xuy/agent-mesh/main/install.sh | sh
#
# Downloads the latest release for this OS and architecture, verifies its
# checksum (when published) and that it runs, and puts it on PATH. Set
# MESH_INSTALL_DIR to choose where.
#
# Add --join to also join a mesh and register it with the agents installed on
# this machine. Everything after --join is passed to `mesh join`:
#
#   ... | sh -s -- --join --name mac --mesh home
#   ... | sh -s -- --join --lan --code M5TQ6692
set -eu

REPO="xuy/agent-mesh"
DIR="${MESH_INSTALL_DIR:-$HOME/.local/bin}"

join=no
if [ $# -gt 0 ] && [ "$1" = "--join" ]; then
	join=yes
	shift
fi

os=$(uname -s | tr '[:upper:]' '[:lower:]')
arch=$(uname -m)
case "$arch" in
	x86_64 | amd64) arch=amd64 ;;
	aarch64 | arm64) arch=arm64 ;;
	*) echo "mesh: no build for $arch -- build from source with: go install github.com/$REPO/cmd/mesh@latest" >&2; exit 1 ;;
esac
case "$os" in
	darwin | linux) ;;
	*) echo "mesh: use the Windows release from https://github.com/$REPO/releases" >&2; exit 1 ;;
esac

# Resolve latest release via redirect rather than the rate-limited GitHub API.
latest_url=$(curl -fsSL -o /dev/null -w '%{url_effective}' "https://github.com/$REPO/releases/latest")
tag=${latest_url##*/}
if [ -z "$tag" ] || [ "$tag" = "releases" ] || [ "$tag" = "latest" ]; then
	echo "mesh: could not find the latest release" >&2
	exit 1
fi

asset="mesh-$os-$arch"
url="https://github.com/$REPO/releases/download/$tag/$asset"
sums_url="https://github.com/$REPO/releases/download/$tag/SHA256SUMS"

# Stage inside $DIR so mv -f is guaranteed to be an atomic same-filesystem
# rename (critical on macOS to preserve code signatures and on Linux to avoid
# ETXTBSY when a daemon is running).
mkdir -p "$DIR"
tmp=$(mktemp "$DIR/.mesh.XXXXXX")
trap 'rm -f "$tmp"' EXIT

echo "downloading mesh $tag for $os/$arch"
curl -fsSL "$url" -o "$tmp" || { echo "mesh: $url is not available" >&2; exit 1; }

if sums=$(curl -fsSL "$sums_url" 2>/dev/null); then
	want=$(printf '%s\n' "$sums" | awk -v f="$asset" '$2 == f || $2 == ("*" f) { print $1; exit }')
	if [ -n "$want" ]; then
		got=""
		if command -v sha256sum >/dev/null 2>&1; then
			got=$(sha256sum "$tmp" | awk '{print $1}')
		elif command -v shasum >/dev/null 2>&1; then
			got=$(shasum -a 256 "$tmp" | awk '{print $1}')
		fi
		if [ -n "$got" ] && [ "$got" != "$want" ]; then
			echo "mesh: checksum mismatch for $asset (got $got, want $want)" >&2
			exit 1
		fi
	fi
fi

chmod +x "$tmp"

# Prove it runs before putting it on PATH, so a bad download fails here rather
# than the first time someone needs it.
"$tmp" version >/dev/null 2>&1 || { echo "mesh: the downloaded binary does not run" >&2; exit 1; }

mv -f "$tmp" "$DIR/mesh"
trap - EXIT

echo "installed $DIR/mesh"
case ":$PATH:" in
	*":$DIR:"*) ;;
	*) on_path=no ;;
esac

if [ "$join" = no ]; then
	[ "${on_path:-yes}" = yes ] || { echo; echo "$DIR is not on your PATH. Add it:"; echo "    export PATH=\"$DIR:\$PATH\""; }
	echo
	echo "Next:  mesh join --name \$(hostname -s)"
	exit 0
fi

# --join: come back with a node that is already running and already registered
# with the agents on this machine, so the caller has nothing left to run.
echo
"$DIR/mesh" join "$@"
echo
"$DIR/mesh" connect || true
echo
[ "${on_path:-yes}" = yes ] || { echo "$DIR is not on your PATH. Add it:"; echo "    export PATH=\"$DIR:\$PATH\""; echo; }
echo "Next:  mesh service install    # keep this node up across reboots"
