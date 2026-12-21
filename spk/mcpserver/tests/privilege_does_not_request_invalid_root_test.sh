#!/bin/sh
set -eu

privilege=$1

if grep -Fq '"run-as": "root"' "$privilege"; then
    echo "$privilege requests DSM-invalid run-as-root content" >&2
    exit 1
fi

grep -Fq '"run-as": "package"' "$privilege"
