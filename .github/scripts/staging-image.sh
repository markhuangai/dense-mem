#!/usr/bin/env bash

pin_staging_image() {
  local base_image base_repo image image_id revision variant repository repo_digests reference pinned_image
  unset DENSE_MEM_IMAGE_REPOSITORY
  export DENSE_MEM_IMAGE="$image_tag"
  base_image="$(docker compose config --images server)" || fail "Could not resolve the staging server image."
  [[ -n "$base_image" && "$base_image" != *$'\n'* && "$base_image" != *@* ]] || fail "Compose must resolve one tagged server image."
  [[ "$base_image" == *":${image_tag}" ]] || fail "Compose must resolve the requested server image tag."
  base_repo="${base_image%":${image_tag}"}"
  [[ -n "$base_repo" && "$base_repo" != *-preview ]] || fail "Compose server image repository must not already target -preview."
  image="$base_image"
  if [[ "$image_tag" =~ ^test-[1-9][0-9]*$ ]]; then
    export DENSE_MEM_IMAGE_REPOSITORY="${base_repo}-preview"
    image="$(docker compose config --images server)" || fail "Could not resolve the staging preview server image."
    [[ "$image" == "${base_repo}-preview:${image_tag}" ]] || fail "Compose did not switch to ${base_repo}-preview for preview tag ${image_tag}; configure DENSE_MEM_IMAGE_REPOSITORY in staging compose.yaml."
  fi
  docker pull "$image" || fail "The requested image is unavailable; staging was not restarted."
  image_id="$(docker image inspect --format '{{.Id}}' "$image")" || fail "Could not inspect the pulled image."
  revision="$(docker image inspect --format '{{index .Config.Labels "org.opencontainers.image.revision"}}' "$image_id")" || fail "Could not read the image revision."
  variant="$(docker image inspect --format '{{index .Config.Labels "org.opencontainers.image.variant"}}' "$image_id")" || fail "Could not read the image variant."
  [[ "$revision" == "$expected_revision" ]] || fail "The image revision does not match the successful rehearsal; staging was not restarted."
  [[ "$variant" == production ]] || fail "The image is not the production variant; staging was not restarted."
  repository="${image%":${image_tag}"}"
  repo_digests="$(docker image inspect --format '{{range .RepoDigests}}{{println .}}{{end}}' "$image_id")" || fail "Could not read the image digest."
  while IFS= read -r reference; do
    if [[ "$reference" == "$repository@"* ]]; then
      image_digest="${reference#*@}"
      break
    fi
  done <<< "$repo_digests"
  [[ "$image_digest" =~ ^sha256:[0-9a-f]{64}$ ]] || fail "The pulled image has no matching immutable registry digest."
  export DENSE_MEM_IMAGE="${image_tag}@${image_digest}"
  pinned_image="$(docker compose config --images server)" || fail "Could not resolve the pinned staging image."
  [[ "$pinned_image" == "${image}@${image_digest}" ]] || fail "Compose did not preserve the verified image digest."
  [[ "$(docker image inspect --format '{{.Id}}' "$pinned_image")" == "$image_id" ]] || fail "The pinned image differs from the verified image."
}
