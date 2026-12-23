"""Validate the structured documentation source without rendering a site."""
import json
from pathlib import Path
import re
import argparse
import sys
from urllib.parse import unquote, urlsplit

import yaml

ROOT = Path(__file__).resolve().parents[1]
SLUG = re.compile(r"^[a-z0-9]+(?:-[a-z0-9]+)*$")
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
    if "source_revision" in data or "lesson_source_revision" in data:
        fail(path, "source references must use main")
    return data, body


def check_blob(app, path, fragment, context):
    if "#" in fragment:
        fail(context, f"invalid source fragment {fragment}")
        return
    target = (app / path).resolve()
    if not path or path.startswith("/") or ".." in Path(path).parts or not target.is_relative_to(app):
        fail(context, f"invalid source path {path}")
        return
    if target not in blobs:
        try:
            blobs[target] = len(target.read_bytes().splitlines())
        except OSError as error:
            fail(context, f"cannot read {path}: {error}")
            return
    if fragment.startswith("L") and fragment[1:2].isdigit():
        match = re.fullmatch(r"L(\d+)(?:-L?(\d+))?", fragment)
        if not match or not 1 <= int(match[1]) <= int(match[2] or match[1]) <= blobs[target]:
            fail(context, f"invalid line range {fragment} in {path}")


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


def check_system_atlas(atlas, workflows, area_ids, flow_slugs, guide_slugs, contracts, app):
    context = "_data/system_atlas.yml"
    valid_roles = {"input", "gate", "processor", "store", "output", "muted"}
    valid_edge_styles = {"solid", "branch", "trace"}
    workflow_name = atlas.get("workflow")
    if workflow_name not in workflows:
        fail(context, f"unknown workflow {workflow_name}")
        return
    if not SLUG.fullmatch(str(atlas.get("slug", ""))):
        fail(context, f"invalid slug {atlas.get('slug')}")
    if atlas.get("area") not in area_ids:
        fail(context, f"unknown area {atlas.get('area')}")
    for required_text in ("title", "summary"):
        if not isinstance(atlas.get(required_text), str) or not atlas[required_text].strip():
            fail(context, f"missing {required_text}")
    related = atlas.get("relatedFlow")
    if related and related.get("slug") not in flow_slugs:
        fail(context, f"unknown relatedFlow {related.get('slug')}")
    tool_names = set(contracts.get("tools", {}))
    for tool in atlas.get("tools", []):
        if tool not in tool_names:
            fail(context, f"unknown tool {tool}")
    for ref in atlas.get("guideRefs", []):
        if ref.get("slug") not in guide_slugs:
            fail(context, f"unknown guideRef {ref.get('slug')}")
    for ref in atlas.get("sourceRefs", []):
        ref_path, separator, line = str(ref).rpartition(":")
        if not separator or not line.isdigit():
            fail(context, f"invalid sourceRef {ref}")
        else:
            check_blob(app, ref_path, "L" + line, context)
    zones = atlas.get("zones", [])
    if not zones:
        fail(context, "missing zones")
    zone_ids = set()
    for zone in zones:
        zone_id = zone.get("id", "")
        if not SLUG.fullmatch(str(zone_id)) or zone_id in zone_ids:
            fail(context, f"invalid or duplicate zone id {zone_id}")
        zone_ids.add(zone_id)
    node_ids = set()
    for node in atlas.get("nodes", []):
        node_id = node.get("id", "")
        if not node_id or node_id in node_ids:
            fail(context, f"invalid or duplicate node id {node_id}")
        node_ids.add(node_id)
        if node.get("role") not in valid_roles:
            fail(context, f"invalid role for node {node_id}")
        if node.get("zoneId") and node["zoneId"] not in zone_ids:
            fail(context, f"node {node_id} references unknown zone {node['zoneId']}")
        if not isinstance(node.get("column"), int) or node["column"] < 0:
            fail(context, f"invalid column for node {node_id}")
        if "row" in node and (not isinstance(node["row"], int) or node["row"] < 0):
            fail(context, f"invalid row for node {node_id}")
    edge_ids = set()
    for edge in atlas.get("edges", []):
        edge_id = edge.get("id", "")
        if not edge_id or edge_id in edge_ids:
            fail(context, f"invalid or duplicate edge id {edge_id}")
        edge_ids.add(edge_id)
        if edge.get("from") not in node_ids or edge.get("to") not in node_ids:
            fail(context, f"edge {edge_id} references unknown node")
        if edge.get("style") and edge["style"] not in valid_edge_styles:
            fail(context, f"edge {edge_id} has invalid style {edge['style']}")
    steps = atlas.get("steps", [])
    if not isinstance(steps, list) or not steps:
        fail(context, "steps must be a non-empty list")
        return
    step_ids = set()
    for step in steps:
        step_id = step.get("id", "")
        if not SLUG.fullmatch(str(step_id)) or step_id in step_ids:
            fail(context, f"invalid or duplicate step id {step_id}")
        step_ids.add(step_id)
        for key in ("title", "narrative", "mechanics"):
            if not isinstance(step.get(key), str) or not step[key].strip():
                fail(f"{context}#steps.{step_id}", f"missing {key}")
    for zone in zones:
        zone_id = zone.get("id", "")
        if not zone.get("nodeIds"):
            fail(context, f"zone {zone_id} has no nodeIds")
        for node_id in zone.get("nodeIds", []):
            if node_id not in node_ids:
                fail(context, f"zone {zone_id} references unknown node {node_id}")
        if not zone.get("stepIds"):
            fail(context, f"zone {zone_id} has no stepIds")
        for step_id in zone.get("stepIds", []):
            if step_id not in step_ids:
                fail(context, f"zone {zone_id} references unknown step {step_id}")
        for slug in zone.get("relatedFlowSlugs", []):
            if slug not in flow_slugs:
                fail(context, f"zone {zone_id} references unknown flow {slug}")
        for ref in zone.get("guideRefs", []):
            if ref.get("slug") not in guide_slugs:
                fail(context, f"zone {zone_id} references unknown guide {ref.get('slug')}")

    def check_step_body(body, label):
        for node_id in body.get("activeNodes", []) + body.get("blockedNodes", []):
            if node_id not in node_ids:
                fail(label, f"unknown node {node_id}")
        for edge_id in body.get("activeEdges", []):
            if edge_id not in edge_ids:
                fail(label, f"unknown edge {edge_id}")
        field_ids = set()
        for field in body.get("fields", []):
            field_ids.add(field.get("id"))
            if field.get("contractAnchor") and field["contractAnchor"] not in tool_names:
                fail(label, f"unknown contractAnchor {field['contractAnchor']}")
        packet_ids = set()
        for packet in body.get("packets", []):
            packet_id = packet.get("id", "")
            if not packet_id or packet_id in packet_ids:
                fail(label, f"duplicate packet id {packet_id}")
            packet_ids.add(packet_id)
            if packet.get("role") not in valid_roles:
                fail(label, f"invalid packet role {packet_id}")
            at = packet.get("at", {})
            if "nodeId" in at and at["nodeId"] not in node_ids:
                fail(label, f"packet {packet_id} references unknown node {at['nodeId']}")
            if "edgeId" in at and at["edgeId"] not in edge_ids:
                fail(label, f"packet {packet_id} references unknown edge {at['edgeId']}")
            if "nodeId" not in at and "edgeId" not in at:
                fail(label, f"packet {packet_id} missing location")
            for field_id in packet.get("fieldIds", []):
                if field_id not in field_ids:
                    fail(label, f"packet {packet_id} references unknown field {field_id}")
        for packet in body.get("packets", []):
            if packet.get("splitFromId") and packet["splitFromId"] not in packet_ids:
                fail(label, f"packet {packet.get('id')} references unknown parent {packet['splitFromId']}")

    for step in steps:
        check_step_body(step, f"{context}#steps.{step.get('id')}")
    variant_ids = set()
    for variant in atlas.get("variants", []):
        vid = variant.get("id", "")
        if not SLUG.fullmatch(str(vid)) or vid in variant_ids:
            fail(context, f"invalid or duplicate variant id {vid}")
        variant_ids.add(vid)
        for step_id, override in variant.get("steps", {}).items():
            if step_id not in step_ids:
                fail(f"{context}#variants.{vid}", f"unknown step {step_id}")
            else:
                check_step_body(override, f"{context}#variants.{vid}.{step_id}")

    if "explorer" in atlas:
        check_explorer(atlas, flow_slugs, guide_slugs, tool_names, app)


def check_explorer(atlas, flows, guides, tools, app):
    context = "_data/system_atlas.yml#explorer"
    data = atlas["explorer"]
    nodes = {item["id"]: item["zoneId"] for item in atlas["nodes"]}
    steps = {item["id"]: item for item in atlas["steps"]}
    variants = {item["id"]: item["steps"] for item in atlas["variants"]}
    fields = {f["id"]: f["value"] for step in steps.values() for f in step["fields"]}

    def readings(item):
        seen = set()
        for ref in item.get("readingRefs", []):
            kind = ref["kind"]
            target = ref.get("slug") or ref.get("name") or ref.get("ref")
            key = (kind, target, ref.get("anchor"))
            if key in seen:
                fail(context, f"duplicate reference {key} in {item['id']}")
            seen.add(key)
            if kind == "source":
                path, _, line = target.rpartition(":")
                if not line.isdigit():
                    fail(context, f"invalid source reference {target}")
                else:
                    check_blob(app, path, "L" + line, context)
            elif target not in {"guide": guides, "flow": flows, "tool": tools}.get(kind, set()):
                fail(context, f"unknown {kind} reference {target}")
        if not seen:
            fail(context, f"no reading references for {item['id']}")

    chapters = data["chapters"]
    order = ["intake", "assessment", "storage", "topics", "recall", "trace"]
    if data["version"] != 1 or [ch["id"] for ch in chapters] != order:
        fail(context, "expected version 1 with the six Atlas chapters")
    covered, primary, failures = [], set(), set()
    zones = dict(zip(order, ["intake", "assess", "storage", "organize", "recall", "recall"]))
    for chapter in chapters:
        if chapter["zoneId"] != zones.get(chapter["id"]):
            fail(context, f"wrong zone for chapter {chapter['id']}")
        readings(chapter)
        if chapter["focus"] not in {item["id"] for item in chapter["components"]}:
            fail(context, f"unknown focus in {chapter['id']}")
        if chapter["exampleField"] not in fields:
            fail(context, f"unknown example field {chapter['exampleField']}")
        for item in chapter["components"]:
            readings(item)
            node, step = item["id"], item["stepId"]
            covered.append(node)
            if nodes.get(node) != chapter["zoneId"] or step not in steps:
                fail(context, f"invalid node or step for {node}")
            if (chapter["id"] == "trace") != (step in {"trace-source", "answer-with-evidence"}):
                fail(context, f"wrong chapter for step {step}")
            primary.add(step)
            if "variantId" in item:
                variant = item["variantId"]
                failures.add(variant)
                if step not in variants.get(variant, {}):
                    fail(context, f"{variant} has no override for {step}")
    if sorted(covered) != sorted(nodes) or primary != set(steps):
        fail(context, "cover each component once and every technical step")
    if sorted(item["id"] for item in data["variants"]) != sorted(variants) or failures != set(variants):
        fail(context, "variant mappings do not match the failure examples")
    for item in data["variants"]:
        readings(item)
    for name, overrides in variants.items():
        for step, override in overrides.items():
            if override.get("fields") != [] or not {"badges", "packets"} <= override.keys():
                fail(context, f"{name}/{step} must clear unavailable outputs")
    subject = load(ROOT / "_data/examples/atlas.json")["subject"]
    note = subject["content"]
    first, separator, rest = note.partition("\n")
    start, end = int(fields["f-span-start"]), int(fields["f-span-end"])
    if not separator or not rest or start != 0 or note[start:end] != first + separator or note[end:] != rest:
        fail(context, "the first span must end immediately after the newline and preserve both passages")
    span = f"[{start}, {end})"
    for key in ("split-by-meaning", "trace-source"):
        if span not in " ".join(steps[key]["badges"]):
            fail(context, f"incorrect span in {key} badges")
    if span not in next(n["sublabel"] for n in atlas["nodes"] if n["id"] == "provenance-span"):
        fail(context, "incorrect source span label")

def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("application", type=Path, help="Application checkout from main")
    app = parser.parse_args().application.resolve()
    config = load(ROOT / "_config.yml")
    expected = {"title", "source_repository", "contract_version"}
    if set(config) != expected:
        fail("_config.yml", f"expected metadata keys {sorted(expected)}")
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
        for source in data.get("sources", []):
            target = urlsplit(source[1])
            check_blob(app, target.path, target.fragment, path)

    workflow_anchors = {}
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
                    check_blob(app, ref_path, "L" + line, path)
        workflow_anchors[name] = anchors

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
    contracts = load(ROOT / "_data/contracts.json")
    check_system_atlas(
        load(ROOT / "_data/system_atlas.yml"), workflows, area_ids, flow_slugs, guide_slugs, contracts, app
    )
    coverage = {item for lesson in lessons.values() for item in lesson.get("covers", [])}
    required = set(contracts["tools"]) | set("""
        ui:sign-in ui:workspace-picker ui:connect ui:search ui:team ui:my-credentials ui:connected-apps ui:topics
        control:all-teams control:overview control:credentials control:remember-attempts
        control:evidence-conflicts control:settings control:search control:recall-feedback control:logs
        control:maintenance control:sso control:security control:config
        control-config:general control-config:sso control-config:operation-logs
        control-config:recall control-config:recall-feedback control-config:telemetry-pricing control-config:decisions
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
        for match in re.finditer(r"https://github\.com/markhuangai/dense-mem/blob/([^/]+)/([^\s)\]\"'<>]+)", body):
            target = urlsplit(match.group(2))
            if match.group(1) != "main":
                fail(path, "application source links must use main")
            check_blob(app, unquote(target.path), target.fragment, path)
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
          f"{sum(1 for _ in (ROOT / '_steps').glob('*/*.md'))} steps and {len(blobs)} main source files")


if __name__ == "__main__":
    main()
