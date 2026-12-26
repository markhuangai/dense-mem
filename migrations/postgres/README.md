# PostgreSQL migration history

New SQL goes in the latest stable major/minor directory. After the first
stable release on a new line, advance `CURRENT_RELEASE` in the shared
[directory policy](../../scripts/postgres-migration-release.sh) in a reviewed
change before adding more migrations. For example, v2.9.0 selects `v2_9`.
Patch releases and prereleases leave the destination unchanged. Both scripts
read this value even in a checkout without release tags.

From the repository root, generate a file, complete the review notes and
replace the placeholder with the migration. Then validate against the base.

```sh
./scripts/new-postgres-migration.sh add_example_index
./scripts/check-postgres-migrations.sh origin/main
```

Keep every released file at its original path with its original name and
bytes. A new number must be unique and greater than the highest version on
the base across **all** directories. Goose applies one numeric history.
The directory affects neither runtime ordering nor the MCP contract.
