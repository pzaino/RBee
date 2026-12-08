#!/bin/bash

# This script builds the RBee command into ./bin. It intentionally does not
# clean the output directory: bin/ may also contain artefacts produced by other
# builds, and removing them here would be both surprising and unsafe.
set -u

script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)" || exit 1
cd "${script_dir}" || exit 1

build_objs="${1:-}"

case "${build_objs}" in
    ""|"all"|"rb")
        ;;
    *)
        echo "Error: unknown build selection '${build_objs}' (expected: all, rb, or empty)" >&2
        exit 2
        ;;
esac

if ! command -v go >/dev/null 2>&1; then
    echo "Error: Go is not installed!" >&2
    exit 1
fi

if ! mkdir -p ./bin; then
    echo "Error: cannot create ./bin" >&2
    exit 1
fi

CGO_ENABLED=1 go build -trimpath -o ./bin/rbee ./cmd/rbee
rval=$?
if [ "${rval}" -ne 0 ]; then
    echo "rbee command line tool build failed!" >&2
    exit "${rval}"
fi

echo "rbee command line tool built successfully: ./bin/rbee"
exit 0
