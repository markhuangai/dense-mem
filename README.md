# Dense-Mem documentation source

The `docs-source` branch holds the structured source for
[Dense-Mem documentation](https://markhuang.ai/docs/dense-mem). The
`content.markhuang.ai` service pulls it every 30 minutes and compiles it for
publication. GitHub Pages and Jekyll are retired.

The [documentation delivery policy](https://github.com/markhuangai/dense-mem/blob/main/.github/workflows/README.md#publish-documentation)
covers companion PRs, worktrees, and publication.

## Edit the source

- Put interactive lessons in `_lessons`, with a unique slug, an area from
  `_data/system.yml`, stable frame IDs, and guide references. Story and flow
  tiles are `[id, label, value, style]`; reuse IDs for the same object across
  frames. The optional fifth value identifies an earlier tile or fragment.
- Use `_data/lesson_fields.yml` for field handoffs and `_data/rehearsal.yml`
  for shared fixture values and requests. Variants override frames by ID.
  Documented tool fields cite `_data/contracts.json`. Keep lesson `sources`
  paths and lines valid on current `main`.
- Put reference guides in `_guides` and walkthrough steps in
  `_steps/<workflow>`. Keep heading and step anchors stable. Register
  walkthroughs in `_data/workflows.json` and keep their step references valid.
  Define the 2D zoomable system overview canvas (zones, nodes, edges, field
  handoffs, and branch overrides) in `_data/system_atlas.yml`.
  Store shared Atlas examples under `_data/examples` and lesson images in
  `assets/images`.
- Link to application source on `main` and distinguish source
  behavior from release and deployment availability.

## Verify

The **Documentation site** workflow validates the source and the current main Go
registry directly. To run the same checks locally, install Python 3.10 or newer,
Go 1.26, and the pinned Python dependency:

```bash
python3 -m pip install -r tests/requirements.txt
python3 tests/check-source.py /path/to/application-checkout
python3 tests/contracts.py /path/to/application-checkout
```

Use the same fresh checkout of `main` for both commands. After an MCP schema change, regenerate the field reference with the following command.

```bash
python3 tests/contracts.py /path/to/application-checkout --write
```

Source checks validate paths and line ranges locally. The contract check validates the registry snapshot, documented fields, tool names and rehearsal requests against the same files.

## Publication

After merge, wait for the next sync or, when authorized, run:

```bash
gh workflow run sync-docs.yml --repo markhuangai/content.markhuang.ai -f project=dense-mem
```

Check that `https://cdn.markhuang.ai/docs/dense-mem/sync-state.json` names
`docs-source` and compare `commitSha` with the merged documentation commit.
Open the affected public routes and deep links. A passing PR
check establishes the candidate source; the sync receipt and live routes
establish publication.

The WebP photographs in `assets/images/` are ImageGen artwork for the
fictional band story.
