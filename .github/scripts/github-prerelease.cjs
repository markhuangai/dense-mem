"use strict";

async function checkGitHubPrerelease({ github, core, repository, tag, body, strict = false }) {
  try {
    const { data } = await github.rest.repos.getReleaseByTag({ ...repository, tag });
    if (!data.prerelease && !strict) {
      core.setFailed(`${tag} exists as a non-prerelease GitHub Release`);
    } else if (strict && (!data.prerelease || data.draft || data.body !== body)) {
      throw new Error(`${tag} existing prerelease does not match the approved body`);
    } else {
      core.info(`${tag} prerelease already exists`);
    }
    return data;
  } catch (error) {
    if (error.status !== 404) throw error;
    return null;
  }
}

async function ensureGitHubPrerelease(options) {
  const { github, repository, tag, targetSha, body } = options;
  if (!await checkGitHubPrerelease(options)) {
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

module.exports = { checkGitHubPrerelease, ensureGitHubPrerelease };
