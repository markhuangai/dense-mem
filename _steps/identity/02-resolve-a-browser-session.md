---
workflow: "identity"
order: 2
anchor: "resolve-a-browser-session"
title: "Resolve a browser session"
chapter: "Sign in"
figure: "Connect SSO and directory roles"
caption: "Validated claims determine the authorized team and membership."
guide: "/User-Portal-SSO/#browser-login-flow"
question: "Inspect this step"
details: ["Login visibility and control permissions are governed separately. Confirm the effective role with a permitted action and a negative permission check."]
---

A user completes the provider login. The callback validates the exchange, resolves the team membership and role, and creates its scoped browser session.

For MCP connections, [automatic membership renewal]({{ '/User-Portal-SSO/#automatic-mcp-renewal' | relative_url }})
uses current directory membership or a configured role lookup. Browser session
expiry remains independent. Configure the ZITADEL service credential on the
server before selecting its project-role source, then reconnect affected MCP
clients once.
