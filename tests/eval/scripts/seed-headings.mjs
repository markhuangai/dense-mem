import { isDeepStrictEqual } from "node:util";
import imagePolicy from "../../../.github/scripts/image-release-policy.cjs";
import { seedRepository } from "../../../.github/scripts/evaluation-seeds.mjs";

export const preparationLabel = "io.dense-mem.eval.headings";
const digest = /^[0-9a-f]{64}$/;
const hasKeys = (object, names) => object && isDeepStrictEqual(Object.keys(object).sort(), names.split(" ").sort());
const revision = /^[0-9a-f]{40}$/;
const version = /^v\d+\.\d+\.\d+(?:-rc\.\d+)?$/;
const identity = ({ dataset, registry_sha256, canonical_sha256, mapping_sha256, search_sha256, embedding_model, embedding_dimensions }) =>
  ({ dataset, registry_sha256, canonical_sha256, mapping_sha256, search_sha256, embedding_model, embedding_dimensions });

function invalidProof() {
  return Object.assign(new Error("Select a prepared seed or rebuild its headings"), { code: "seed_heading_proof_incompatible" });
}

// Only stable content participates in readback. Build costs live in the
// private receipt, outside the label and each subsequent scoring report.
export function preparationLabels(seed, measured, worker, parent = null, original = seed) {
  const { policy, digest, titles, generated, skipped, vectors, embedding_contract_sha256, search_generation_sha256 } = measured;
  const proof = { policy, digest, titles, generated, skipped, vectors, embedding_contract_sha256, search_generation_sha256 };
  const receipt = { version: 1, ...identity(seed), worker, parent, eligible: titles + generated + skipped, proof,
    original_import: { source_revision: original.source_revision, base_release: original.base_release } };
  const labels = { [preparationLabel]: JSON.stringify(receipt) };
  verifiedPreparation(labels, seed, policy);
  return labels;
}

export function verifiedPreparation(labels, seed, policy) {
  const raw = labels?.[preparationLabel];
  if (typeof raw !== "string" || Buffer.byteLength(raw) > 4096) throw invalidProof();
  let receipt;
  try { receipt = JSON.parse(raw); } catch { throw invalidProof(); }
  const proof = receipt?.proof, worker = receipt?.worker, original = receipt?.original_import;
  if (receipt?.version !== 1 || !isDeepStrictEqual(identity(seed), identity(receipt)) ||
      !hasKeys(receipt, "version dataset registry_sha256 canonical_sha256 mapping_sha256 search_sha256 embedding_model embedding_dimensions worker parent eligible proof original_import") ||
      !hasKeys(proof, "policy digest titles generated skipped vectors embedding_contract_sha256 search_generation_sha256") ||
      !hasKeys(worker, "revision image model") || !hasKeys(original, "source_revision base_release") ||
      policy !== "remember.heading.v1" || proof?.policy !== policy || !digest.test(proof.digest) ||
      !digest.test(proof.embedding_contract_sha256) || !digest.test(proof.search_generation_sha256) ||
      ![proof.titles, proof.generated, proof.skipped, proof.vectors].every(n => Number.isSafeInteger(n) && n >= 0) ||
      proof.vectors < 1 || proof.titles + proof.generated < 1 || receipt.eligible !== proof.titles + proof.generated + proof.skipped ||
      receipt.eligible > seed.corpus_rows || !revision.test(original?.source_revision) || !version.test(original?.base_release) ||
      (receipt.parent === null && (original.source_revision !== seed.source_revision || original.base_release !== seed.base_release)) ||
      worker?.revision !== seed.source_revision || !revision.test(worker?.revision) ||
      !imagePolicy.validatePinnedProductionImageReference(worker?.image, "markhuangai/dense-mem").valid ||
      !/^[A-Za-z0-9@][A-Za-z0-9_./:-]{0,127}$/.test(worker?.model || "") ||
      (receipt.parent !== null && (!receipt.parent?.startsWith?.(seedRepository + "@sha256:") ||
        !digest.test(receipt.parent.slice(seedRepository.length + 8))))) throw invalidProof();
  return receipt;
}
