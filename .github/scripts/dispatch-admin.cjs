"use strict";

const { workflowEvents } = require("./workflow-events.cjs");

async function requireAdmins(actors, lookup, context, core = console) {
  const log = workflowEvents({ context, core });
  const fields = { authorization_policy: "repository_admin", event_name: context.eventName, ref: context.ref, actors };
  const deny = (reason, role) => {
    log("dispatch_permission", { ...fields, reason, role, outcome: "failure" });
    throw new Error(`Only repository admins may dispatch. Each authenticated actor needs repository-admin permission: ${reason}`);
  };
  if (!Object.keys(actors).length) deny("missing_actor", "initiator");
  for (const [role, login] of Object.entries(actors)) {
    if (typeof login !== "string" || !login.trim() || login !== login.trim()) deny("missing_actor", role);
  }
  const checked = new Set();
  for (const [role, login] of Object.entries(actors)) {
    if (checked.has(login)) continue;
    let result;
    try {
      result = await lookup(login);
    } catch {
      deny("permission_unavailable", role);
    }
    if (result?.permission !== "admin") deny(typeof result?.permission === "string" ? "not_admin" : "invalid_permission", role);
    checked.add(login);
  }
  log("dispatch_permission", { ...fields, permission: "admin", outcome: "success" });
}

function requireDispatchAdmins(github, context, triggeringActor, core) {
  const actors = { initiator: context.actor, trigger: triggeringActor };
  return checkActors(github, context, actors, core);
}

function checkActors(github, context, actors, core) {
  return requireAdmins(actors, async username =>
    (await github.rest.repos.getCollaboratorPermissionLevel({ ...context.repo, username })).data, context, core);
}

module.exports = { requireAdmins, requireDispatchAdmins, checkActors };
