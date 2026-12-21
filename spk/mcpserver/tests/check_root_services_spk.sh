#!/bin/sh
set -eu

spk=$1
resource=$(mktemp)
package=$(mktemp)
trap 'rm -f "$resource" "$package"' EXIT

tar -xOf "$spk" conf/resource > "$resource"
grep -Fq '"systemd-user-unit"' "$resource"

outer_units=$(tar -tf "$spk" | sed -n 's#^conf/systemd/\([^/][^/]*\)$#\1#p')
test -n "$outer_units"

tar -xOf "$spk" package.tgz > "$package"
for unit in $outer_units; do
    if tar -tzf "$package" | grep -Fqx "conf/systemd/${unit}"; then
        echo "conf/systemd/${unit} was incorrectly placed inside package.tgz" >&2
        exit 1
    fi
done
