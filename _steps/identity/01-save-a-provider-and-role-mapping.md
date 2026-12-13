---
workflow: "identity"
order: 1
anchor: "save-a-provider-and-role-mapping"
title: "Save a provider and role mapping"
chapter: "Configure"
figure: "Connect SSO and directory roles"
caption: "The team maps trusted provider claims to supported roles."
guide: "/User-Portal-SSO/#generic-oidc-group-and-role-mapping"
question: "Inspect this step"
details: ["The guide includes a generic OIDC example and separate control portal configuration. Read the provider requirements for the specific login surface."]
---

Register the portal callback and configure the provider for the chosen team. Set the expected issuer and map the relevant groups or role claims.

For MCP connections, [automatic membership renewal]({{ '/User-Portal-SSO/#automatic-mcp-renewal' | relative_url }})
uses current directory membership or a configured role lookup. Browser session
expiry remains independent. Configure the ZITADEL service credential on the
server before selecting its project-role source, then reconnect affected MCP
clients once.
