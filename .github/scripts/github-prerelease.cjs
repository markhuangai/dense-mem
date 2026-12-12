"use strict";

async function ensureGitHubPrerelease({ github, core, repository, tag, targetSha, body, strict = false }) {
  try {
    const { data } = await github.rest.repos.getReleaseByTag({ ...repository, tag });
    if (!data.prerelease) {
      core.setFailed(`${tag} exists as a non-prerelease GitHub Release`);
    } else if (strict && (data.draft || data.body !== body)) {
      throw new Error(`${tag} existing prerelease does not match the approved body`);
    } else {
      core.info(`${tag} prerelease already exists`);
    }
  } catch (error) {
    if (error.status !== 404) throw error;

    await github.rest.repos.createRelease({
      ...repository,
      tag_name: tag,
      target_commitish: targetSha,
      name: tag,
      body,
      prerelease: true,
    });
  }
}

module.exports = { ensureGitHubPrerelease };
