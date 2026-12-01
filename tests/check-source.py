"""Validate the structured documentation source without rendering a site."""
import json
from pathlib import Path
import re
import subprocess
import sys
from urllib.error import URLError
from urllib.parse import quote, unquote, urlsplit
from urllib.request import urlopen

import yaml

ROOT = Path(__file__).resolve().parents[1]
SLUG = re.compile(r"^[a-z0-9]+(?:-[a-z0-9]+)*$")
SHA = re.compile(r"^[0-9a-f]{40}$")
errors = []
blobs = {}


def fail(context, message):
    errors.append(f"{context}: {message}")


def load(path):
    try:
        text = path.read_text()
        return json.loads(text) if path.suffix == ".json" else yaml.safe_load(text)
    except (OSError, ValueError, yaml.YAMLError) as error:
        raise SystemExit(f"{path}: {error}") from error


def frontmatter(path):
    text = path.read_text()
    if not text.startswith("---\n") or "\n---\n" not in text[4:]:
        raise SystemExit(f"{path}: missing YAML frontmatter")
    front, body = text[4:].split("\n---\n", 1)
    try:
        data = yaml.safe_load(front)
    except yaml.YAMLError as error:
        raise SystemExit(f"{path}: {error}") from error
    if not isinstance(data, dict):
        raise SystemExit(f"{path}: frontmatter must be a mapping")
    return data, body


def check_blob(revision, path, fragment, context):
    if not SHA.fullmatch(str(revision)) or not path or path.startswith("/") or ".." in Path(path).parts:
        fail(context, f"invalid pinned source {revision}:{path}")
        return
    ref = f"{revision}:{path}"
    if ref not in blobs:
        result = subprocess.run(["git", "show", ref], cwd=ROOT, capture_output=True)
        if result.returncode == 0:
            blobs[ref] = len(result.stdout.splitlines())
        else:
            url = f"https://raw.githubusercontent.com/markhuangai/dense-mem/{revision}/{quote(path)}"
            try:
                with urlopen(url, timeout=10) as response:
                    blobs[ref] = len(response.read().splitlines())
            except (URLError, OSError) as error:
                fail(context, f"cannot read {ref}: {error}")
                blobs[ref] = None
    for number in re.findall(r"L(\d+)", fragment):
        if blobs[ref] is not None and not 1 <= int(number) <= blobs[ref]:
            fail(context, f"line {number} outside {ref}")


def check_guide(url, context, guides, workflows):
    path = unquote(urlsplit(url).path).strip("/")
    workflow_paths = {urlsplit(workflow["url"]).path.strip("/") for workflow in workflows.values()}
    if path not in guides and path not in workflow_paths and path not in ("", "fields", "guides", "system"):
        fail(context, f"unknown documentation reference {url}")


def check_frame(frame, context, fields, fixtures):
    for name in frame.get("fields", []):
        if name not in fields:
            fail(context, f"unknown field {name}")
    for board in ("story", "flow"):
        for tile in frame.get(board, []):
            if not isinstance(tile, list) or len(tile) not in (4, 5):
                fail(context, f"invalid {board} tile {tile}")
                continue
            if isinstance(tile[2], str) and tile[2].startswith("$") and tile[2][1:] not in fixtures:
                fail(context, f"unknown fixture {tile[2]}")
    flow_ids = {tile[0] for tile in frame.get("flow", []) if isinstance(tile, list) and tile}
    for name in frame.get("flow_notes", {}):
        if name not in flow_ids:
            fail(context, f"flow note references unknown tile {name}")


def main():
    config = load(ROOT / "_config.yml")
    expected = {"title", "source_repository", "source_revision", "lesson_source_revision", "contract_version"}
    if set(config) != expected:
        fail("_config.yml", f"expected metadata keys {sorted(expected)}")
    for key in ("source_revision", "lesson_source_revision"):
        if not SHA.fullmatch(str(config.get(key, ""))):
            fail("_config.yml", f"invalid {key}")
    for path in (ROOT / "_data").rglob("*"):
        if path.is_file() and path.suffix in (".json", ".yml", ".yaml"):
            load(path)
    areas = load(ROOT / "_data/system.yml")
    fields = load(ROOT / "_data/lesson_fields.yml")
    fixtures = load(ROOT / "_data/rehearsal.yml")
    workflows = load(ROOT / "_data/workflows.json")
    sequences = load(ROOT / "_data/examples/atlas_sequences.yml")
    examples = {"atlas": load(ROOT / "_data/examples/atlas.json"), "atlas_sequences": sequences}
    area_ids = {area["id"] for area in areas}
    if fixtures.get("room_span") != fixtures["note"][:fixtures["span_end"]]:
        fail("_data/rehearsal.yml", "room_span differs from the source note span")
    for name, field in fields.items():
        if field.get("fixture") and field["fixture"] not in fixtures:
            fail(name, f"unknown fixture {field['fixture']}")

    guides = {}
    guide_slugs = set()
    texts = []
    for path in sorted((ROOT / "_guides").glob("*.md")):
        data, body = frontmatter(path)
        texts.append((path, path.read_text()))
        slug = path.stem.lower()
        if not SLUG.fullmatch(slug) or slug in guide_slugs:
            fail(path, f"invalid or duplicate guide slug {slug}")
        guide_slugs.add(slug)
        permalink = str(data.get("permalink", "")).strip("/")
        if permalink != path.stem or permalink in guides:
            fail(path, f"invalid or duplicate guide permalink {permalink}")
        guides[permalink] = path
        for workflow in data.get("workflows", []):
            if workflow not in workflows:
                fail(path, f"unknown workflow {workflow}")

    lessons = {}
    flow_slugs = {}
    for path in sorted((ROOT / "_lessons").glob("*.md")):
        data, body = frontmatter(path)
        texts.append((path, path.read_text()))
        slug = data.get("slug", "")
        if not isinstance(slug, str) or not SLUG.fullmatch(slug) or slug != path.stem:
            fail(path, f"invalid lesson slug {slug}")
        if slug in flow_slugs:
            fail(path, f"duplicate flow slug {slug}")
        flow_slugs[slug] = path
        lessons[slug] = data
        if data.get("area") not in area_ids:
            fail(path, f"unknown area {data.get('area')}")
        for reference in data.get("references", []):
            check_guide(reference[1], path, guides, workflows)
        frames = data.get("frames", [])
        frame_ids = [frame.get("id") for frame in frames]
        if not frames or len(frame_ids) != len(set(frame_ids)):
            fail(path, "missing frames or duplicate frame IDs")
        for frame in frames:
            if not SLUG.fullmatch(str(frame.get("id", ""))):
                fail(path, f"invalid frame ID {frame.get('id')}")
            check_frame(frame, path, fields, fixtures)
        variant = data.get("variant", {})
        for name, frame in variant.get("frames", {}).items():
            if name not in frame_ids:
                fail(path, f"variant references unknown frame {name}")
            else:
                original = next(item for item in frames if item.get("id") == name)
                check_frame({**original, **frame}, path, fields, fixtures)
        revision = data.get("source_revision", config["lesson_source_revision"])
        for source in data.get("sources", []):
            target = urlsplit(source[1])
            check_blob(revision, target.path, target.fragment, path)

    for name, workflow in workflows.items():
        route = urlsplit(workflow["url"]).path.strip("/").split("/")
        slug = route[-1]
        if len(route) != 2 or route[0] != "walkthroughs" or not SLUG.fullmatch(slug):
            fail(name, f"invalid workflow route {workflow['url']}")
        if slug in flow_slugs:
            fail(name, f"duplicate flow slug {slug}")
        flow_slugs[slug] = name
        lesson_route = urlsplit(workflow["lesson"]).path.strip("/").split("/")
        if len(lesson_route) != 2 or lesson_route[0] != "learn" or lesson_route[1] not in lessons:
            fail(name, f"unknown lesson {workflow['lesson']}")
        steps = sorted((ROOT / "_steps" / name).glob("*.md"))
        if not steps:
            fail(name, "workflow has no steps")
        anchors, orders = set(), set()
        for path in steps:
            data, body = frontmatter(path)
            texts.append((path, path.read_text()))
            anchor, order = data.get("anchor", ""), data.get("order")
            if data.get("workflow") != name or not SLUG.fullmatch(str(anchor)) or anchor in anchors or order in orders:
                fail(path, "invalid workflow, duplicate order, or invalid or duplicate anchor")
            if not isinstance(order, int) or not path.stem.startswith(f"{order:02d}-"):
                fail(path, f"step filename does not match its order {order}")
            anchors.add(anchor)
            orders.add(order)
            if data.get("guide"):
                check_guide(data["guide"], path, guides, workflows)
            for sequence in data.get("sequences", []):
                if sequence not in sequences:
                    fail(path, f"unknown sequence {sequence}")
            for ref in data.get("refs", []):
                ref_path, separator, line = ref.rpartition(":")
                if not separator or not line.isdigit():
                    fail(path, f"invalid source reference {ref}")
                else:
                    check_blob(data.get("source_revision", config["source_revision"]), ref_path, "L" + line, path)

    for slug, lesson in lessons.items():
        related = lesson.get("related_lesson")
        if related:
            route = urlsplit(related["url"]).path.strip("/").split("/")
            if len(route) != 2 or route[0] != "learn" or route[1] not in lessons:
                fail(slug, f"unknown related lesson {related['url']}")

    for path in (ROOT / "_steps").iterdir():
        if path.is_dir() and path.name not in workflows:
            fail(path, "step directory has no workflow")
    navigation = load(ROOT / "_data/navigation.json")
    for group in navigation:
        for link in group["links"]:
            check_guide(link["url"], "_data/navigation.json", guides, workflows)
    coverage = {item for lesson in lessons.values() for item in lesson.get("covers", [])}
    required = set(load(ROOT / "_data/contracts.json")["tools"]) | set("""
        ui:sign-in ui:workspace-picker ui:connect ui:search ui:team ui:my-credentials ui:connected-apps ui:topics
        control:all-teams control:overview control:credentials control:remember-attempts
        control:evidence-conflicts control:settings control:search control:recall-feedback control:logs
        control:maintenance control:sso control:security control:config
        control-config:general control-config:sso control-config:operation-logs
        control-config:recall-feedback control-config:telemetry-pricing control-config:decisions
        control-sso:providers control-sso:mappings control-sso:directory control-sso:oauth-connections
        worker:operation-log worker:slow-query-summaries worker:credential-activity worker:oauth-grant-activity
        worker:oauth-retention worker:usage-metrics worker:recall-feedback
        worker:private-memory worker:private-retention worker:telemetry-pricing-refresh
        worker:search-reconciliation worker:remember-diagnostics worker:topic-maintenance worker:demo-cleanup
        ops:deploy ops:migrations ops:backup ops:restore ops:monitoring ops:evaluation
        profile:production profile:demo profile:evaluation
    """.split())
    for item in sorted(required - coverage):
        fail("_lessons", f"missing coverage for {item}")
    texts.extend((path, path.read_text()) for path in (ROOT / "_data").rglob("*") if path.is_file())
    for path, body in texts:
        for match in re.finditer(r"https://github\.com/markhuangai/dense-mem/blob/([0-9a-f]{40})/([^\s)\]\"'<>]+)", body):
            target = urlsplit(match.group(2))
            check_blob(match.group(1), unquote(target.path), target.fragment, path)
        for image in re.findall(r"(?:/|\b)assets/images/([a-zA-Z0-9._/-]+)", body):
            if ".." in Path(image).parts or not (ROOT / "assets/images" / image).is_file():
                fail(path, f"missing image {image}")
        for target in re.findall(r"""{{\s*['"]([^'"]+)['"]\s*\|\s*relative_url\s*}}""", body):
            check_guide(target, path, guides, workflows)
        for target in re.findall(r"{{\s*site\.data\.examples\.([A-Za-z0-9_.]+)\s*}}", body):
            value = examples
            for part in target.split("."):
                if not isinstance(value, dict) or part not in value:
                    fail(path, f"unknown example data {target}")
                    break
                value = value[part]

    if errors:
        print("\n".join(errors), file=sys.stderr)
        raise SystemExit(1)
    print(f"Verified {len(lessons)} lessons, {len(guides)} guides, {len(workflows)} workflows, "
          f"{sum(1 for _ in (ROOT / '_steps').glob('*/*.md'))} steps and {len(blobs)} pinned sources")


if __name__ == "__main__":
    main()
