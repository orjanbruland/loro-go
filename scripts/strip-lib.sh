#!/usr/bin/env bash
# Prepares a static library built by cargo for linking through cgo.
#
# From Go 1.26.11 and 1.27.4, `go build` inspects the libraries named in
# #cgo LDFLAGS and refuses to build when it finds any of these, all of which
# rustc puts in a staticlib:
#
#   - LLVM bitcode. The precompiled compiler_builtins objects of the Rust
#     standard library carry it next to their machine code, and rustc copies
#     them into the archive unchanged. golang/go#83126 tracks Go allowing it
#     again.
#   - Objects without sections (Windows). The standard library ships
#     split-DWARF stubs (*.dwo) that hold no code and no symbols, and some of
#     them are empty.
#   - Linker directives naming a symbol with ".." in it (Windows), which every
#     legacy-mangled Rust path has. The directives are -exclude-symbols, which
#     only matter when a DLL exports all of its symbols.
#
# The two Windows ones were seen with Rust 1.91 and are gone in a library built
# with Rust 1.96, whose standard library has no stubs and mangles differently.
#
# None of it is needed to link, so this script removes it and leaves the
# machine code alone. Running it on an already stripped library changes
# nothing.
#
# Usage: strip-lib.sh [ARCHIVE...]
# Without arguments it strips every libs/*/libloro.a.
set -euo pipefail
THIS_SCRIPT_DIR="$( cd -- "$(dirname "$0")" >/dev/null 2>&1 ; pwd -P )"

# Prefer the tools that ship with the Rust toolchain, which match the LLVM
# that built the library, and fall back to whatever is on PATH.
find_tool() {
	local name="$1" bin_dir
	if command -v rustc > /dev/null 2>&1; then
		bin_dir="$(rustc --print sysroot)/lib/rustlib/$(rustc -vV | sed -n 's/^host: //p')/bin"
		if [ -x "$bin_dir/$name" ]; then
			echo "$bin_dir/$name"
			return
		fi
	fi
	if command -v "$name" > /dev/null 2>&1; then
		command -v "$name"
		return
	fi
	echo "▸ $name not found, install it with: rustup component add llvm-tools" >&2
	exit 1
}

OBJCOPY="$(find_tool llvm-objcopy)"
AR="$(find_tool llvm-ar)"
READOBJ="$(find_tool llvm-readobj)"

strip_archive() {
	local archive="$1" directives stubs

	# Dropping .drectve is only known to be safe for -exclude-symbols. Stop if
	# an object asks the linker for anything else. llvm-readobj prints the
	# section as lines of "[offset] directive directive ...".
	directives="$("$READOBJ" --string-dump=.drectve "$archive" 2> /dev/null \
		| { grep '^\[' || true; } \
		| { grep -o -E '[[:space:]][-/]-?[A-Za-z][A-Za-z-]*' || true; } \
		| tr -d ' \t' | sort -u)"
	if [ -n "$directives" ] && [ "$directives" != "-exclude-symbols" ]; then
		echo "▸ $archive has linker directives this script does not know:" >&2
		echo "$directives" >&2
		exit 1
	fi

	"$OBJCOPY" \
		--remove-section=.llvmbc \
		--remove-section=.llvmcmd \
		--remove-section=__LLVM,__bitcode \
		--remove-section=__LLVM,__cmdline \
		--remove-section=.drectve \
		"$archive"

	stubs="$("$AR" t "$archive" | { grep '\.dwo$' || true; })"
	if [ -n "$stubs" ]; then
		# shellcheck disable=SC2086 # one member name per word
		"$AR" d "$archive" $stubs
	fi
}

if [ $# -eq 0 ]; then
	set -- "$THIS_SCRIPT_DIR"/../libs/*/libloro.a
fi

for ARCHIVE in "$@"; do
	echo "▸ Stripping $ARCHIVE"
	strip_archive "$ARCHIVE"
done
