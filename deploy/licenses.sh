#!/bin/sh
# licenses.sh <out> <from>...
#
# Copies to <out> the licence and notice files that must go along with what an
# image holds. <from> is a Go binary, for Go and the modules linked into it, or
# a folder that holds a folder for each program or library. It fails on one that
# comes with no licence, or with one that limits offering it as a service.
set -eu
out=$1
shift

take() { # <name> <folder>
	if [ ! -d "$2" ]; then
		echo "$1 could not be read" >&2
		exit 1
	fi
	files=$(cd "$2" && find . -type f \( -iname 'licen[cs]e*' -o -iname 'copying*' -o -iname 'notice*' -o -iname 'unlicense*' \) ! -name '*.go' ! -name '*.rs')
	if [ -z "$files" ] && grep -qs '^license = ' "$2/Cargo.toml"; then
		files=Cargo.toml # its authors publish no text, only the name
	fi
	if [ -z "$files" ]; then
		echo "$1 comes with no licence" >&2
		exit 1
	fi
	mkdir -p "$out/$1"
	(cd "$2" && echo "$files" | tar -cf - -T -) | tar -xf - -C "$out/$1"
}

for from in "$@"; do
	if [ -d "$from" ]; then
		for each in "$from"/*/; do take "$(basename "$each")" "$each"; done
		continue
	fi
	linked=$(go version -m "$from")
	# Go's own licence is the one of these parts of it. Some packages of Go leave
	# out the file at its root.
	take go "$(go env GOROOT)/src/vendor"
	echo "$linked" | awk '$1 == "dep" { if (m) print m; m = $2 "@" $3 } $1 == "=>" { m = $2 "@" $3 } END { if (m) print m }' |
		while read -r module; do
			folder=$(go mod download -json "$module" | sed -n 's/.*"Dir": "\(.*\)".*/\1/p')
			take "$module" "$folder"
		done
done

# By title: the text of the GPL and of the MPL names other licences.
if grep -rE 'Business Source License|Commons Clause|Elastic License|ELASTIC LICENSE|Functional Source License|GNU AFFERO GENERAL PUBLIC LICENSE|PolyForm|Server Side Public License|^license = .*(AGPL|BUSL|Elastic|SSPL)' "$out" >&2; then
	echo "the licences above limit offering it as a service" >&2
	exit 1
fi
