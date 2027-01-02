#!/bin/sh
# Run in the build stage only. Never put the archive in a runtime layer.
set -eu
dest=$1
export LC_ALL=C
schema=$(cat internal/storage/postgres/v3schema/*.sql | sha256sum | cut -d' ' -f1)
cd migrations/postgres
grep -Fxq -- "-- v3schema SHA256 $schema" v2_9/20261226010001_v3_entry.sql
mkdir -p "$dest"
last=20261223120001
while read -r checksum file; do
    printf '%s\n' "$file" | grep -Eq '^v[0-9]+_[0-9]+/[0-9]{14}_[a-z0-9][a-z0-9_-]*\.sql$'
    name=${file#*/}
    version=${name%%_*}
    test "$version" -gt "$last"
    last=$version
    test ! -L "$file"
    mkdir -p "$dest/${file%/*}"
    cp "$file" "$dest/$file"
done <v3.sha256
# A new ordered migration must not silently disappear from both packaged
# startup and its manifest. Historical scripts must stay out of the tree.
for file in v*_*/*.sql; do
    if [ ! -f "$dest/$file" ]; then
        echo "missing from v3.sha256: $file" >&2
        exit 1
    fi
done
cp v3.sha256 "$dest/"
cd "$dest"
test -f v2_9/20261226010000_v3_retirement.sql
test -f v2_9/20261226010001_v3_entry.sql
test -f v2_9/20261228010000_v3_integrity.sql
test -f v2_9/20261229031632_retire_external_mcp_oauth.sql
test -f v2_9/20261229032116_retire_recall_feedback.sql
test -f v2_9/20261229180059_audit_log_retention.sql
test -f v2_9/20261230121500_local_team_deletion.sql
test -f v2_9/20261231135819_retire_team_transfer.sql
test -f v2_9/20270102155427_separate_evidence_groups.sql
test -f v2_9/20270102191700_prepare_personal_credentials.sql
test -f v2_9/20270102191701_complete_private_cleanup.sql
test -f v2_9/20270102191702_verify_deleted_spaces.sql
sha256sum -c v3.sha256
chmod -R a+rX .
