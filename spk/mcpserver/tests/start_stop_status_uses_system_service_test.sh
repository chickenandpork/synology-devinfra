#!/bin/sh
set -eu

script=$1

grep -Fq 'pkg-mcpserver.service' "$script"
grep -Fq '/usr/syno/bin/synosystemctl' "$script"
