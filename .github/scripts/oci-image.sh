#!/usr/bin/env bash
set -euo pipefail

REGCTL_BIN="${REGCTL_BIN:-regctl}"

fail() {
	printf 'image policy error: %s\n' "$*" >&2
	exit 1
}

require_tools() {
	command -v "${REGCTL_BIN}" >/dev/null || fail "regctl is not available"
	command -v jq >/dev/null || fail "jq is not available"
}

manifest_json() {
	"${REGCTL_BIN}" manifest get "$1" --format raw-body
}

require_platforms() {
	manifest_json "$1" |
		jq -e '
			.mediaType == "application/vnd.oci.image.index.v1+json" and
			([.manifests[] | (.platform.os + "/" + .platform.architecture)] | sort) ==
			["linux/amd64", "linux/arm64"]
		' >/dev/null || fail "$1 does not contain exactly linux/amd64 and linux/arm64"
}

require_labels() {
	local ref="$1"
	local version="$2"
	local revision="$3"
	local pull_number="$4"
	local main_revision="$5"
	local run_id="$6"
	local run_attempt="$7"
	local platform

	for platform in linux/amd64 linux/arm64; do
		"${REGCTL_BIN}" image inspect "${ref}" --platform "${platform}" --format '{{json .}}' |
			jq -e \
				--arg version "${version}" \
				--arg revision "${revision}" \
				--arg pull_number "${pull_number}" \
				--arg main_revision "${main_revision}" \
				--arg run_id "${run_id}" \
				--arg run_attempt "${run_attempt}" '
					.config.Labels["org.opencontainers.image.version"] == $version and
					.config.Labels["org.opencontainers.image.revision"] == $revision and
					.config.Labels["org.opencontainers.image.variant"] == "production" and
					.config.Labels["io.dense-mem.preview.pr"] == $pull_number and
					.config.Labels["io.dense-mem.preview.head"] == $revision and
					.config.Labels["io.dense-mem.preview.main"] == $main_revision and
					.config.Labels["io.dense-mem.preview.run-id"] == $run_id and
					.config.Labels["io.dense-mem.preview.run-attempt"] == $run_attempt
				' >/dev/null || fail "${ref} has invalid ${platform} preview labels"
	done
}

require_preview() {
	local ref="$1"
	local pull_number="$2"
	local head_revision="$3"
	local main_revision="$4"
	local run_id="$5"
	local run_attempt="$6"

	require_platforms "${ref}"
	require_labels \
		"${ref}" \
		"test-${pull_number}" \
		"${head_revision}" \
		"${pull_number}" \
		"${main_revision}" \
		"${run_id}" \
		"${run_attempt}"
}

validate_preview() {
	local ref="$1"
	local pull_number="$2"
	local head_revision="$3"
	local main_revision="$4"
	local run_id="$5"
	local run_attempt="$6"
	local digest

	digest="$("${REGCTL_BIN}" manifest head "${ref}")"
	[[ "${digest}" =~ ^sha256:[0-9a-f]{64}$ ]] || fail "${ref} returned an invalid manifest digest"
	require_preview \
		"${ref%@*}@${digest}" \
		"${pull_number}" \
		"${head_revision}" \
		"${main_revision}" \
		"${run_id}" \
		"${run_attempt}"
}

platform_layers() {
	local ref="$1"
	local platform="$2"
	local digest

	digest="$(
		manifest_json "${ref}" |
			jq -er --arg platform "${platform}" '
				.manifests[] |
				select((.platform.os + "/" + .platform.architecture) == $platform) |
				.digest
			'
	)"
	[[ "${digest}" =~ ^sha256:[0-9a-f]{64}$ ]] ||
		fail "${ref} returned an invalid ${platform} manifest digest"
	manifest_json "${ref%@*}@${digest}" | jq -cS '.layers'
}

publish_preview() {
	local layout="$1"
	local target_ref="$2"
	local pull_number="$3"
	local head_revision="$4"
	local main_revision="$5"
	local run_id="$6"
	local run_attempt="$7"
	local source_ref="ocidir://${layout}:test-${pull_number}"
	local source_digest
	local target_digest
	local attempt

	require_preview \
		"${source_ref}" \
		"${pull_number}" \
		"${head_revision}" \
		"${main_revision}" \
		"${run_id}" \
		"${run_attempt}"
	source_digest="$("${REGCTL_BIN}" manifest head "${source_ref}")"
	"${REGCTL_BIN}" image copy --force-recursive "${source_ref}@${source_digest}" "${target_ref}" >/dev/null
	for attempt in 1 2 3 4 5; do
		target_digest=""
		if target_digest="$("${REGCTL_BIN}" manifest head "${target_ref}")"; then
			[[ "${target_digest}" == "${source_digest}" ]] && break
		fi
		((attempt < 5)) && sleep 2
	done
	[[ "${target_digest}" == "${source_digest}" ]] ||
		fail "published digest ${target_digest} does not match artifact ${source_digest}"
	require_preview \
		"${target_ref}@${target_digest}" \
		"${pull_number}" \
		"${head_revision}" \
		"${main_revision}" \
		"${run_id}" \
		"${run_attempt}"
	printf '%s\n' "${target_digest}"
}

preview_receipt() {
	local ref="$1"
	local pull_number="$2"
	local head_revision="$3"
	local run_id="$4"
	local run_attempt="$5"
	local source_digest
	local main_revision

	source_digest="$("${REGCTL_BIN}" manifest head "${ref}")"
	[[ "${source_digest}" =~ ^sha256:[0-9a-f]{64}$ ]] ||
		fail "${ref} returned an invalid manifest digest"
	main_revision="$(
		"${REGCTL_BIN}" image inspect "${ref}@${source_digest}" \
			--platform linux/amd64 \
			--format '{{json .}}' |
			jq -er '.config.Labels["io.dense-mem.preview.main"]'
	)"
	[[ "${main_revision}" =~ ^[0-9a-f]{40}$ ]] ||
		fail "${ref} contains an invalid tested main revision"
	require_preview \
		"${ref}@${source_digest}" \
		"${pull_number}" \
		"${head_revision}" \
		"${main_revision}" \
		"${run_id}" \
		"${run_attempt}"
	printf '%s\t%s\n' "${source_digest}" "${main_revision}"
}

promote_preview() {
	local source_ref="$1"
	local target_ref="$2"
	local version="$3"
	local revision="$4"
	local created="$5"
	local source_layers_amd64
	local source_layers_arm64
	local platform
	local target_digest

	require_platforms "${source_ref}"
	source_layers_amd64="$(platform_layers "${source_ref}" linux/amd64)"
	source_layers_arm64="$(platform_layers "${source_ref}" linux/arm64)"
	"${REGCTL_BIN}" image mod "${source_ref}" \
		--create "${target_ref}" \
		--label "io.dense-mem.preview.pr=" \
		--label "io.dense-mem.preview.head=" \
		--label "io.dense-mem.preview.main=" \
		--label "io.dense-mem.preview.run-id=" \
		--label "io.dense-mem.preview.run-attempt=" \
		--label "org.opencontainers.image.version=${version}" \
		--label "org.opencontainers.image.revision=${revision}" \
		--label "org.opencontainers.image.created=${created}"
	target_digest="$("${REGCTL_BIN}" manifest head "${target_ref}")"
	for platform in linux/amd64 linux/arm64; do
		"${REGCTL_BIN}" image inspect "${target_ref}@${target_digest}" \
			--platform "${platform}" \
			--format '{{json .}}' |
				jq -e \
					--arg version "${version}" \
					--arg revision "${revision}" \
					--arg created "${created}" '
						.config.Labels["org.opencontainers.image.version"] == $version and
						.config.Labels["org.opencontainers.image.revision"] == $revision and
						.config.Labels["org.opencontainers.image.created"] == $created and
						(. as $image |
							(["pr", "head", "main", "run-id", "run-attempt"] |
								map("io.dense-mem.preview." + .)) as $preview_labels |
							([$preview_labels[] as $preview_label |
								select($image.config.Labels | has($preview_label))] | length == 0))
					' >/dev/null || fail "${target_ref} has invalid ${platform} RC metadata"
	done
	[[ "$(platform_layers "${target_ref}@${target_digest}" linux/amd64)" == "${source_layers_amd64}" ]] ||
		fail "${target_ref} changed linux/amd64 layer descriptors"
	[[ "$(platform_layers "${target_ref}@${target_digest}" linux/arm64)" == "${source_layers_arm64}" ]] ||
		fail "${target_ref} changed linux/arm64 layer descriptors"
	printf '%s\n' "${target_digest}"
}

candidate_receipt() {
	local layout="$1" tag="$2" revision="$3" variant="$4" run="$5" attempt="$6" expected="${7:-}"
	[[ "$tag" =~ ^v[0-9]+\.[0-9]+\.[0-9]+-rc\.[0-9]+$ && "$revision" =~ ^[0-9a-f]{40}$ ]] || fail "invalid candidate source"
	[[ "$variant" == production || "$variant" == demo ]] || fail "invalid candidate variant"
	[[ "$run" =~ ^[1-9][0-9]*$ && "$attempt" =~ ^[1-9][0-9]*$ ]] || fail "invalid candidate producer"
	local ref="ocidir://${layout}:${variant}" digest version="$tag" platform child config
	[[ "$variant" != demo ]] || version="demo-${tag}"
	digest="$("${REGCTL_BIN}" manifest head "$ref")"
	[[ "$digest" =~ ^sha256:[0-9a-f]{64}$ ]] || fail "missing candidate digest"
	[[ -z "$expected" || "$digest" == "$expected" ]] || fail "candidate digest changed expected=${expected} actual=${digest} source=${revision} variant=${variant}"
	ref="${ref}@${digest}"
	require_platforms "$ref"
	local manifests='[]'
	for platform in linux/amd64 linux/arm64; do
		child="$(manifest_json "$ref" | jq -er --arg platform "$platform" '.manifests[] | select((.platform.os + "/" + .platform.architecture) == $platform) | .digest')"
		config="$(manifest_json "ocidir://${layout}@${child}" | jq -er '.config.digest')"
		[[ "$child" =~ ^sha256:[0-9a-f]{64}$ && "$config" =~ ^sha256:[0-9a-f]{64}$ ]] || fail "invalid candidate child"
		"${REGCTL_BIN}" image inspect "$ref" --platform "$platform" --format '{{json .}}' |
			jq -e --arg version "$version" --arg revision "$revision" --arg variant "$variant" --arg run "$run" --arg attempt "$attempt" --arg architecture "${platform#*/}" '
				.config.Labels["org.opencontainers.image.version"] == $version and
				.config.Labels["org.opencontainers.image.revision"] == $revision and
				.config.Labels["org.opencontainers.image.variant"] == $variant and
				.config.Labels["io.dense-mem.release.run-id"] == $run and
				.config.Labels["io.dense-mem.release.run-attempt"] == $attempt and .architecture == $architecture and .os == "linux"' >/dev/null || fail "candidate metadata mismatch"
		manifests="$(jq -cn --argjson previous "$manifests" --arg platform "$platform" --arg child "$child" --arg config "$config" '$previous + [{platform:$platform, child:$child, config:$config}]')"
	done
	jq -cn --arg tag "$tag" --arg source "$revision" --arg variant "$variant" --arg run "$run" --arg attempt "$attempt" --arg digest "$digest" --argjson platforms "$manifests" \
		'{tag:$tag, source:$source, variant:$variant, run_id:$run, run_attempt:$attempt, digest:$digest, platforms:$platforms, producer_job:("Build " + $variant + " candidate / Build stamped " + $variant + " candidate")}'
}

load_candidate() {
	local layout="$1" tag="$2" revision="$3" variant="$4" run="$5" attempt="$6" digest="$7" receipt alias config child loaded
	receipt="$(candidate_receipt "$layout" "$tag" "$revision" "$variant" "$run" "$attempt" "$digest")"
	[[ "$(jq -cS . "$layout/candidate.json")" == "$(jq -cS . <<<"$receipt")" ]] || fail "candidate platform receipt differs"
	alias="dense-mem-candidate-${run}-${attempt}:${variant}"
	config="$(jq -er '.platforms[] | select(.platform == "linux/amd64") | .config' <<<"$receipt")"
	child="$(jq -er '.platforms[] | select(.platform == "linux/amd64") | .child' <<<"$receipt")"
	"${REGCTL_BIN}" image export --platform linux/amd64 --name "$alias" "ocidir://${layout}@${digest}" | docker load >/dev/null
	loaded="$(docker image inspect "$alias" --format '{{.Id}}')"
	# Docker uses config IDs in the classic store and manifest IDs in the containerd store.
	[[ "$loaded" == "$config" || "$loaded" == "$child" ]] || fail "loaded candidate identity differs expected_config=${config} expected_manifest=${child} actual=${loaded} source=${revision}"
	printf 'candidate_loaded source=%s index=%s platform=linux/amd64 child=%s config=%s image_id=%s run_id=%s run_attempt=%s\n' "$revision" "$digest" "$child" "$config" "$loaded" "$run" "$attempt" >&2
	if [[ -n "${GITHUB_ENV:-}" ]]; then
		printf 'DENSE_MEM_CI_CANDIDATE_ALIAS=%s\nDENSE_MEM_CI_CANDIDATE_IMAGE_ID=%s\nDENSE_MEM_CI_CANDIDATE_INDEX=%s\nDENSE_MEM_CI_CANDIDATE_SOURCE=%s\n' "$alias" "$loaded" "$digest" "$revision" >> "$GITHUB_ENV"
	fi
	printf '%s\n' "$receipt"
}

publish_candidate() {
	local layout="$1" target="$2" tag="$3" revision="$4" variant="$5" run="$6" attempt="$7" digest="$8" current
	local receipt
	receipt="$(candidate_receipt "$layout" "$tag" "$revision" "$variant" "$run" "$attempt" "$digest")"
	[[ "$(jq -cS . "$layout/candidate.json")" == "$(jq -cS . <<<"$receipt")" ]] || fail "candidate platform receipt differs"
	printf '%s\n' "$receipt" >&2
	if current="$("${REGCTL_BIN}" manifest head "$target" 2>"${RUNNER_TEMP:-/tmp}/candidate-registry-error")"; then
		[[ "$current" == "$digest" ]] || fail "existing candidate target has different bytes target=${target} expected=${digest} actual=${current}"
	else
		grep -Eiq '(not found|manifest_unknown|404)' "${RUNNER_TEMP:-/tmp}/candidate-registry-error" || fail "candidate target lookup failed"
		"${REGCTL_BIN}" image copy --force-recursive "ocidir://${layout}@${digest}" "$target" >/dev/null
	fi
	current="$("${REGCTL_BIN}" manifest head "$target")"
	[[ "$current" == "$digest" ]] || fail "published candidate digest differs target=${target} expected=${digest} actual=${current}"
	printf '%s\n' "$current"
}

usage() {
	printf '%s\n' \
		"usage:" \
		"  $0 validate-preview REF PR HEAD MAIN RUN_ID RUN_ATTEMPT" \
		"  $0 preview-receipt REF PR HEAD RUN_ID RUN_ATTEMPT" \
		"  $0 publish-preview LAYOUT TARGET_REF PR HEAD MAIN RUN_ID RUN_ATTEMPT" \
		"  $0 promote-preview SOURCE_REF TARGET_REF VERSION REVISION CREATED" \
		"  $0 candidate-receipt LAYOUT TAG REVISION VARIANT RUN_ID RUN_ATTEMPT [DIGEST]" \
		"  $0 load-candidate LAYOUT TAG REVISION VARIANT RUN_ID RUN_ATTEMPT DIGEST" \
		"  $0 publish-candidate LAYOUT TARGET TAG REVISION VARIANT RUN_ID RUN_ATTEMPT DIGEST" >&2
	exit 2
}

require_tools

case "${1:-}" in
candidate-receipt)
	[[ "$#" -eq 7 || "$#" -eq 8 ]] || usage
	candidate_receipt "${@:2}"
	;;
load-candidate)
	[[ "$#" -eq 8 ]] || usage
	load_candidate "${@:2}"
	;;
publish-candidate)
	[[ "$#" -eq 9 ]] || usage
	publish_candidate "${@:2}"
	;;
validate-preview)
	[[ "$#" -eq 7 ]] || usage
	validate_preview "$2" "$3" "$4" "$5" "$6" "$7"
	;;
publish-preview)
	[[ "$#" -eq 8 ]] || usage
	publish_preview "$2" "$3" "$4" "$5" "$6" "$7" "$8"
	;;
preview-receipt)
	[[ "$#" -eq 6 ]] || usage
	preview_receipt "$2" "$3" "$4" "$5" "$6"
	;;
promote-preview)
	[[ "$#" -eq 6 ]] || usage
	promote_preview "$2" "$3" "$4" "$5" "$6"
	;;
*)
	usage
	;;
esac
