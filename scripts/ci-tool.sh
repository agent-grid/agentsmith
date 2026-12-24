#!/bin/sh
# ci-tool.sh TOOL DESTDIR: download a pinned CI tool for this runner,
# check it against a SHA-256 pinned here, and unpack its binary into DESTDIR.
# chrome-headless-shell is a directory: it becomes DESTDIR/chrome-headless-shell/.
# go is a directory too, DESTDIR/go/, for scripts/ci-warm-cache.sh and
# deploy-build.yml; the other jobs use setup-go. Keep its version equal to the
# toolchain line in go.mod.
# Used by self-hosted CI, Pages, releases and the manual benchmark workflow.
# node-npm is the same Node download as node, with the npm it ships: it
# unpacks DESTDIR/bin/{node,npm} and npm's own files under DESTDIR/lib.
# To bump a tool, change its version and both checksums from the release's
# own checksums file. Google publishes no SHA-256 for chrome-headless-shell: those
# two are of the files as first downloaded from its official address.
set -eu

tool=${1:?usage: ci-tool.sh chrome-headless-shell|gitleaks|go|goreleaser|node|node-npm|yq DESTDIR}
dest=${2:?usage: ci-tool.sh chrome-headless-shell|gitleaks|go|goreleaser|node|node-npm|yq DESTDIR}

case "$(uname -s)/$(uname -m)" in
Linux/aarch64 | Linux/arm64) arch=arm64 ;;
Linux/x86_64 | Linux/amd64) arch=amd64 ;;
Darwin/arm64) arch=darwin-arm64 ;;
*)
	echo "ci-tool: unsupported runner $(uname -s)/$(uname -m)" >&2
	exit 2
	;;
esac

case "$tool/$arch" in
chrome-headless-shell/arm64)
	url=https://storage.googleapis.com/chrome-for-testing-public/159.0.8154.112/linux-arm64/chrome-headless-shell-linux-arm64.zip
	sum=c9133d3f2ab193c266b6b5611e65d30813c8168896e15d00440df4030757bd00
	bin=chrome-headless-shell-linux-arm64
	;;
chrome-headless-shell/amd64)
	url=https://storage.googleapis.com/chrome-for-testing-public/159.0.8154.112/linux64/chrome-headless-shell-linux64.zip
	sum=698e182d4e1144476a76e1453057a7cd8b4a5532270ff8813942df620b02a802
	bin=chrome-headless-shell-linux64
	;;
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
gitleaks/darwin-arm64)
	url=https://github.com/gitleaks/gitleaks/releases/download/v8.30.1/gitleaks_8.30.1_darwin_arm64.tar.gz
	sum=b40ab0ae55c505963e365f271a8d3846efbc170aa17f2607f13df610a9aeb6a5
	bin=gitleaks
	;;
go/arm64)
	url=https://go.dev/dl/go1.27.5.linux-arm64.tar.gz
	sum=6646f0fca41f88090aef3ebbfc2b93a80b33c329f16f8a140302809eea0ebbdb
	bin=go
	;;
go/amd64)
	url=https://go.dev/dl/go1.27.5.linux-amd64.tar.gz
	sum=174b28eaedab04ef98bf14ee72d24122d14f66fcde618c76028b61d9f88fff91
	bin=go
	;;
go/darwin-arm64)
	url=https://go.dev/dl/go1.27.5.darwin-arm64.tar.gz
	sum=fc3e42ad253316ca380b8c79650e5949a2070035240bcba14020400eef19d2b0
	bin=go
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
goreleaser/darwin-arm64)
	url=https://github.com/goreleaser/goreleaser/releases/download/v2.20.3/goreleaser_Darwin_arm64.tar.gz
	sum=c1423474ab35ab6d7669d87d403dc9ddebf6013a11d3de7309ba840765a19af1
	bin=goreleaser
	;;
node/arm64 | node-npm/arm64)
	url=https://nodejs.org/dist/v24.24.0/node-v24.24.0-linux-arm64.tar.gz
	sum=b6f6681e3560e4d61ffbcd6686e25640624276f4b6b28015647bbeee0fb9a5a8
	bin=node-v24.24.0-linux-arm64/bin/node
	;;
node/amd64 | node-npm/amd64)
	url=https://nodejs.org/dist/v24.24.0/node-v24.24.0-linux-x64.tar.gz
	sum=dde10a3a9dc4b3a942ecd0aef322dd9ed3ad869eebe7988cfba8101efd6ea937
	bin=node-v24.24.0-linux-x64/bin/node
	;;
node/darwin-arm64 | node-npm/darwin-arm64)
	url=https://nodejs.org/dist/v24.24.0/node-v24.24.0-darwin-arm64.tar.gz
	sum=a729e07b7a04780eaf657544ab0a6d6c25a64a06f835cbc4caf50d9fe4126e14
	bin=node-v24.24.0-darwin-arm64/bin/node
	;;
yq/arm64)
	url=https://github.com/mikefarah/yq/releases/download/v4.54.3/yq_linux_arm64
	sum=89f69310b61b68d1245065a1241d1fc843f7a36cd6103ffd77ad987613bd1b67
	bin=
	;;
yq/amd64)
	url=https://github.com/mikefarah/yq/releases/download/v4.54.3/yq_linux_amd64
	sum=129534601871538efe0ba4c5e62a34fb1d5f469bcb975c4fddeb467d82974973
	bin=
	;;
yq/darwin-arm64)
	url=https://github.com/mikefarah/yq/releases/download/v4.54.3/yq_darwin_arm64
	sum=a2aebb93b5bdcb61bb76f630e42a0ef6a3ee10842a6516cd7b9e4080786ec593
	bin=
	;;
*)
	echo "ci-tool: no pinned $tool for $arch" >&2
	exit 2
	;;
esac

mkdir -p "$dest"
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
curl -fsSL --proto '=https' --proto-redir '=https' -o "$tmp/dl" "$url"
if command -v sha256sum >/dev/null 2>&1; then
	echo "$sum  $tmp/dl" | sha256sum -c - >/dev/null
else
	echo "$sum  $tmp/dl" | shasum -a 256 -c - >/dev/null
fi
if [ "$tool" = chrome-headless-shell ]; then
	# A zip; python3 is on every runner, unzip may not be. It drops the modes.
	python3 -I -m zipfile -e "$tmp/dl" "$tmp/unpacked"
	chmod 0755 "$tmp/unpacked/$bin/$tool"
	rm -rf "${dest:?}/$tool"
	mv "$tmp/unpacked/$bin" "$dest/$tool"
	echo "ci-tool: $tool ($arch) verified into $dest"
	exit 0
fi
if [ "$tool" = go ]; then
	rm -rf "${dest:?}/go"
	tar -xzf "$tmp/dl" -C "$dest" go
	echo "ci-tool: $tool ($arch) verified into $dest"
	exit 0
fi
if [ "$tool" = node-npm ]; then
	# bin/npm is a relative link into lib/node_modules/npm.
	top=${bin%/bin/node}
	tar -xzf "$tmp/dl" -C "$tmp" "$bin" "$top/bin/npm" "$top/lib/node_modules/npm"
	rm -rf "${dest:?}/bin" "${dest:?}/lib"
	mv "$tmp/$top/bin" "$tmp/$top/lib" "$dest/"
	echo "ci-tool: $tool ($arch) verified into $dest"
	exit 0
fi
if [ -n "$bin" ]; then
	tar -xzf "$tmp/dl" -C "$tmp" "$bin"
	mv "$tmp/$bin" "$dest/$tool"
else
	mv "$tmp/dl" "$dest/$tool"
fi
chmod 0755 "$dest/$tool"
echo "ci-tool: $tool ($arch) verified into $dest"
