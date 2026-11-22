#!/bin/sh
# ci-tool.sh TOOL DESTDIR: download a pinned CI tool for this Linux machine,
# check it against a SHA-256 pinned here, and unpack its binary into DESTDIR.
# Used by the workflows, which run on our own self-hosted runners only.
# To bump a tool, change its version and both checksums from the release's
# own checksums file.
set -eu

tool=${1:?usage: ci-tool.sh gitleaks|goreleaser DESTDIR}
dest=${2:?usage: ci-tool.sh gitleaks|goreleaser DESTDIR}

case "$(uname -s)/$(uname -m)" in
Linux/aarch64 | Linux/arm64) arch=arm64 ;;
Linux/x86_64 | Linux/amd64) arch=amd64 ;;
*)
	echo "ci-tool: unsupported runner $(uname -s)/$(uname -m)" >&2
	exit 2
	;;
esac

case "$tool/$arch" in
gitleaks/arm64)
	url=https://github.com/gitleaks/gitleaks/releases/download/v8.30.1/gitleaks_8.30.1_linux_arm64.tar.gz
	sum=e4a487ee7ccd7d3a7f7ec08657610aa3606637dab924210b3aee62570fb4b080
	bin=gitleaks
	;;
gitleaks/amd64)
	url=https://github.com/gitleaks/gitleaks/releases/download/v8.30.1/gitleaks_8.30.1_linux_x64.tar.gz
	sum=551f6fc83ea457d62a0d98237cbad105af8d557003051f41f3e7ca7b3f2470eb
	bin=gitleaks
	;;
goreleaser/arm64)
	url=https://github.com/goreleaser/goreleaser/releases/download/v2.20.3/goreleaser_Linux_arm64.tar.gz
	sum=cfce0afc7bcc14447df211cc10c0012cfc395646070bcf23e840b16cbce6d204
	bin=goreleaser
	;;
goreleaser/amd64)
	url=https://github.com/goreleaser/goreleaser/releases/download/v2.20.3/goreleaser_Linux_x86_64.tar.gz
	sum=a36d5d7d07a5e538e052cef2a9f93f1cd4af493cf5a3712b9177c1ebe360f0e7
	bin=goreleaser
	;;
*)
	echo "ci-tool: unknown tool $tool" >&2
	exit 2
	;;
esac

mkdir -p "$dest"
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
curl -fsSL --proto '=https' --proto-redir '=https' -o "$tmp/t.tar.gz" "$url"
echo "$sum  $tmp/t.tar.gz" | sha256sum -c - >/dev/null
tar -xzf "$tmp/t.tar.gz" -C "$tmp" "$bin"
mv "$tmp/$bin" "$dest/$bin"
chmod 0755 "$dest/$bin"
echo "ci-tool: $tool ($arch) verified into $dest"
