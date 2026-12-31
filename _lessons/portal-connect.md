---
slug: "portal-connect"
area: "user-portal"
order: 2
title: "Connect your assistant"
summary: "Copy the shared MCP address and choose the team your assistant can use."
references: [["Portals and API keys", "/Portals-And-API-Keys/"], ["MCP clients", "/MCP-Clients/"], ["User Portal SSO", "/User-Portal-SSO/"]]
covers: ["ui:sign-in", "ui:workspace-picker", "ui:connect", "mcp:discovery", "integrations"]
frames:
  - id: sign-in
    title: "Sign in and choose a team"
    behavior: "Maya signs in and chooses her band’s workspace."
    mechanics: "On deployments with the Workspace redesign, sign in with an API key or company SSO. Check the team and role in the workspace. SSO users can switch among eligible teams. On builds with personal keys, Maya opens My credentials for her own assistant. A manager uses Team to issue a key for a shared job that must keep working after the manager leaves."
    story:
      - ["identity", "Maya", "Sign in", ""]
      - ["team", "Workspace picker", "Band", "result"]
    flow:
      - ["identity", "Browser sign-in", "Resolve current identity", "gate"]
      - ["team", "Session response", "Selected team and grants", "result"]
    fields: ["workspace", "role"]
  - id: connect
    title: "Open Connect"
    behavior: "Connect shows which address Maya should put in her assistant."
    mechanics: "Maya copies the full MCP URL from Connect, including any public prefix, and chooses Streamable HTTP in her assistant. During browser sign-in, a verified team key selects its team. With company SSO, Maya chooses an eligible team and approves. If the client requires different URLs for separate connections, she can use /mcp/c/<alias>."
    story:
      - ["team", "User Portal · Connect", "Band workspace", ""]
      - ["client", "Assistant settings", "MCP endpoint", "result"]
    flow:
      - ["team", "Connect", "Portal team and checked MCP URL", ""]
      - ["client", "Assistant", "Authenticated tools/list", "result"]
    fields: ["workspace", "mcp-base"]
sources: [["Connect dialog", "web/src/user/App.tsx#L523"], ["Team selection and approval", "web/src/user/OAuthAuthorizePage.tsx#L175"]]
---
