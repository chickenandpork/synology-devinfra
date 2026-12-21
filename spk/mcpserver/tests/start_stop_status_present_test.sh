#!/bin/sh
set -eu

spk=$1

if ! tar -tf "$spk" | grep -Fqx 'scripts/start-stop-status'; then
    echo "$spk is missing scripts/start-stop-status" >&2
    exit 1
fi

if tar -tf "$spk" | grep -Fqx 'scripts/root-start-stop-status'; then
    echo "$spk contains the incorrectly named root-start-stop-status" >&2
    exit 1
fi
