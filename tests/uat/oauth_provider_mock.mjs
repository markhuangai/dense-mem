import { constants, createHash, randomBytes, generateKeyPairSync, sign } from "node:crypto";
import { readFileSync } from "node:fs";
import { createServer } from "node:https";

const certificate = readFileSync(requiredEnv("DENSE_MEM_OAUTH_CERT"));
const privateKey = readFileSync(requiredEnv("DENSE_MEM_OAUTH_KEY"));
const issuerBase = requiredEnv("DENSE_MEM_OAUTH_ISSUER_BASE").replace(/\/$/, "");
const fixtureToken = requiredEnv("DENSE_MEM_OAUTH_FIXTURE_TOKEN");

const nativeSecret = requiredEnv("DENSE_MEM_NATIVE_SERVICE_SECRET");
const nativeAccess = createHash("sha256").update(`native-access:${nativeSecret}`).digest("hex");
const genericAccess=createHash("sha256").update(`generic-access:${fixtureToken}`).digest("hex");
const nativeCodes = new Map();
const profiles = {
 native: {...createProfile("RS256", "native-browser", {}), loginSubject:"native-a", roles:{"native-a":["native-reader","native-writer"],"native-b":["native-reader"]}, userActive:true, malformed:false, pageIncomplete:false},
  entra: createProfile("RS256", "dense-mem-entra", { oid: "entra-user", scp: "memory.read memory.write" }),
  pingone: createProfile("PS256", "urn:dense-mem:pingone", { scope: "ping.read ping.write" }),
  generic: createProfile("ES256", "https://dense-mem.example.test/mcp", { permissions: ["generic.read", "generic.write"] }),
};

const server = createServer({ cert: certificate, key: privateKey }, async (request, response) => {
  try {
    const requestURL = new URL(request.url ?? "/", issuerBase);
    if (request.method === "GET" && requestURL.pathname === "/.well-known/openid-configuration") {
      return sendJSON(response,200,{issuer:issuerBase,authorization_endpoint:`${issuerBase}/authorize`,token_endpoint:`${issuerBase}/token`,jwks_uri:`${issuerBase}/jwks`,response_types_supported:["code"],subject_types_supported:["public"],id_token_signing_alg_values_supported:["RS256"]});
    }
    if (request.method === "GET" && requestURL.pathname === "/jwks") return sendJSON(response,200,{keys:[publicJWK(profiles.native.keys.primary,"RS256")]});
    if (request.method === "GET" && requestURL.pathname === "/authorize") {
      const params=requestURL.searchParams;
      if (params.get("response_type")!=="code"||params.get("code_challenge_method")!=="S256"||!params.get("nonce")) return sendJSON(response,400,{error:"invalid_request"});
      const callback=new URL(params.get("redirect_uri"));
      if (!['http:','https:'].includes(callback.protocol)||!callback.pathname.endsWith("/ui/api/sso/callback")) return sendJSON(response,400,{error:"invalid_redirect_uri"});
      const code=randomBytes(32).toString("base64url");
      nativeCodes.set(code,{client:params.get("client_id"),redirect:params.get("redirect_uri"),challenge:params.get("code_challenge"),nonce:params.get("nonce"),subject:profiles.native.loginSubject,expires:Date.now()+60000});
      callback.searchParams.set("code",code);callback.searchParams.set("state",params.get("state"));
      response.writeHead(302,{Location:callback.href});return response.end();
    }
    if (request.method === "POST" && requestURL.pathname === "/token") {
      const form=new URLSearchParams(await readBody(request));
      if (form.get("grant_type")==="client_credentials") {
        profiles.native.tokenRequests=(profiles.native.tokenRequests??0)+1;
        const basic=Buffer.from((request.headers.authorization??"").replace(/^Basic /,""),"base64").toString();
        if(basic!==`native-service:${nativeSecret}`)return sendJSON(response,401,{error:"invalid_client"});
        if(profiles.native.groupsOutage)return sendJSON(response,503,{error:"temporarily_unavailable",error_description:nativeSecret});
        return sendJSON(response,200,{access_token:nativeAccess,token_type:"Bearer",expires_in:300});
      }
      const code=nativeCodes.get(form.get("code"));
      const basicUser=Buffer.from((request.headers.authorization??"").replace(/^Basic /,""),"base64").toString().split(":")[0];
      const clientID=form.get("client_id")??basicUser;
      if (!code||code.expires<Date.now()||code.client!==clientID||code.redirect!==form.get("redirect_uri")||code.challenge!==createHash("sha256").update(form.get("code_verifier")??"").digest("base64url"))return sendJSON(response,400,{error:"invalid_grant"});
      nativeCodes.delete(form.get("code"));
      const idToken=issueToken("native",profiles.native,{claims:{aud:code.client,sub:code.subject,nonce:code.nonce,email:`${code.subject}@example.test`,name:code.subject,groups:["native-reader"]}});
      return sendJSON(response,200,{id_token:idToken,access_token:randomBytes(32).toString("base64url"),token_type:"Bearer",expires_in:300});
    }
    if (request.method === "POST" && requestURL.pathname.startsWith("/zitadel.")) {
      if(request.headers.authorization!==`Bearer ${nativeAccess}`)return sendJSON(response,401,{code:"unauthenticated"});
      const body=await readJSON(request);const native=profiles.native;
      if(native.malformed)return sendJSON(response,200,{unexpected:true});
      if(requestURL.pathname.endsWith("/GetUserByID"))return sendJSON(response,200,{user:{userId:body.userId,details:{resourceOwner:"native-org"},state:native.userActive?"USER_STATE_ACTIVE":"USER_STATE_INACTIVE",human:{}}});
      if(requestURL.pathname.endsWith("/ListOrganizations"))return sendJSON(response,200,{details:{totalResult:"1"},result:[{id:"native-org",state:"ORGANIZATION_STATE_ACTIVE"}]});
      if(requestURL.pathname.endsWith("/GetProject"))return sendJSON(response,200,{project:{projectId:"native-project",organizationId:"native-org",state:"PROJECT_STATE_ACTIVE"}});
      if(requestURL.pathname.endsWith("/ListApplications")) {
        const client=body.filters?.find(f=>f.clientIdFilter)?.clientIdFilter?.clientId;
        return sendJSON(response,200,{pagination:{totalResult:"1",appliedLimit:"100"},applications:[{applicationId:"native-app",projectId:"native-project",state:"APPLICATION_STATE_ACTIVE",oidcConfiguration:{clientId:client}}]});
      }
      if(requestURL.pathname.endsWith("/ListAuthorizations")) {
        const subject=body.filters?.find(f=>f.inUserIds)?.inUserIds?.ids?.[0];
        const org=body.filters?.find(f=>f.organizationId)?.organizationId?.id;
        const project=body.filters?.find(f=>f.projectId)?.projectId?.id;
        if(!subject||org!=="native-org"||project!=="native-project")return sendJSON(response,400,{code:"invalid_argument"});
        native.groupRequests++;
        const roles=native.roles[subject]??[];
        const offset=Number(body.pagination?.offset??0);
        const assignments=roles.length?[{id:`assignment-${subject}`,state:native.assignmentInactive?"STATE_INACTIVE":"STATE_ACTIVE",user:{id:subject,organizationId:org},project:{id:project,organizationId:org},organization:{id:org},roles:roles.map(key=>({key}))}]:[];
        return sendJSON(response,200,{pagination:{totalResult:String(native.pageIncomplete?2:assignments.length),appliedLimit:"100"},authorizations:offset?[]:assignments});
      }
      return sendJSON(response,404,{code:"unimplemented"});
    }
    if (request.method === "GET" && requestURL.pathname === "/health") {
      return sendJSON(response, 200, { status: "ok" });
    }
    const discoveryMatch = requestURL.pathname.match(/^\/(entra|pingone|generic)\/\.well-known\/openid-configuration$/);
    if (request.method === "GET" && discoveryMatch) {
      const name = discoveryMatch[1];
      const profile = profiles[name];
      profile.discoveryRequests += 1;
      if (profile.discoveryOutage) return sendJSON(response, 503, { error: "temporarily_unavailable" });
      return sendJSON(response, 200, {
        issuer: profileIssuer(name),
        jwks_uri: `${issuerBase}/${name}/jwks`,
        authorization_endpoint: `${issuerBase}/${name}/authorize`,
        token_endpoint: `${issuerBase}/${name}/token`,
      });
    }
    const jwksMatch = requestURL.pathname.match(/^\/(entra|pingone|generic)\/jwks$/);
    if (request.method === "GET" && jwksMatch) {
      const profile = profiles[jwksMatch[1]];
      profile.jwksRequests += 1;
      if (profile.jwksOutage) return sendJSON(response, 503, { error: "temporarily_unavailable" });
      return sendJSON(response, 200, { keys: [publicJWK(profile.keys[profile.activeKey], profile.algorithm)] });
    }
    if (request.method === "POST" && requestURL.pathname === "/generic/token") {
      const input = new URLSearchParams(await readBody(request));
      const basic = Buffer.from((request.headers.authorization ?? "").replace(/^Basic /, ""), "base64").toString();
      const secret = basic.includes(":") ? basic.slice(basic.indexOf(":") + 1) : input.get("client_secret");
      if (input.get("grant_type") !== "client_credentials" || secret !== fixtureToken) {
        return sendJSON(response, 401, { error: "invalid_client" });
      }
      return sendJSON(response, 200, { access_token: genericAccess, token_type: "Bearer", expires_in: 300 });
    }
    if (request.method === "GET" && (requestURL.pathname === "/generic/groups" || requestURL.pathname === "/generic/users/generic-user/groups")) {
      if (request.headers.authorization !== `Bearer ${genericAccess}`) return sendJSON(response, 401, { error: "unauthorized" });
      profiles.generic.groupRequests += 1;
      if (profiles.generic.groupsOutage) return sendJSON(response, 503, { error: "temporarily_unavailable" });
      return sendJSON(response, 200, { groups: profiles.generic.groups });
    }
    if (request.method === "POST" && requestURL.pathname === "/fixture/token") {
      if (!fixtureAuthorized(request)) return sendJSON(response, 401, { error: "unauthorized" });
      const input = await readJSON(request);
      const profile = profiles[input.profile];
      if (!profile) return sendJSON(response, 400, { error: "invalid_profile" });
      return sendJSON(response, 200, { token: issueToken(input.profile, profile, input) });
    }
    if (request.method === "POST" && requestURL.pathname === "/fixture/state") {
      if (!fixtureAuthorized(request)) return sendJSON(response, 401, { error: "unauthorized" });
      const input = await readJSON(request);
      const profile = profiles[input.profile];
      if (!profile) return sendJSON(response, 400, { error: "invalid_profile" });
      if (input.active_key !== undefined) {
        if (!profile.keys[input.active_key] || input.active_key === "wrong") {
          return sendJSON(response, 400, { error: "invalid_key" });
        }
        profile.activeKey = input.active_key;
      }
      if (input.groups !== undefined) {
        if (!Array.isArray(input.groups) || input.groups.some((group) => typeof group !== "string")) {
          return sendJSON(response, 400, { error: "invalid_groups" });
        }
        profile.groups = input.groups;
      }
      if (input.profile === "native") {
        if (input.login_subject !== undefined) profile.loginSubject = input.login_subject;
        if (input.roles !== undefined) profile.roles = input.roles;
        if (input.assignment_inactive !== undefined) profile.assignmentInactive = input.assignment_inactive === true;
        if (input.user_active !== undefined) profile.userActive = input.user_active === true;
        if (input.malformed !== undefined) profile.malformed = input.malformed === true;
        if (input.page_incomplete !== undefined) profile.pageIncomplete = input.page_incomplete === true;
      }
      if (input.groups_outage !== undefined) profile.groupsOutage = input.groups_outage === true;
      if (input.jwks_outage !== undefined) profile.jwksOutage = input.jwks_outage === true;
      if (input.discovery_outage !== undefined) profile.discoveryOutage = input.discovery_outage === true;
      return sendJSON(response, 200, { status: "updated" });
    }
    if (request.method === "POST" && requestURL.pathname === "/fixture/stats") {
      if (!fixtureAuthorized(request)) return sendJSON(response, 401, { error: "unauthorized" });
      const input = await readJSON(request);
      const profile = profiles[input.profile];
      if (!profile) return sendJSON(response, 400, { error: "invalid_profile" });
      return sendJSON(response, 200, {
        discovery_requests: profile.discoveryRequests,
        jwks_requests: profile.jwksRequests,
        group_requests: profile.groupRequests,
        service_token_requests: profile.tokenRequests??0,
      });
    }
    return sendJSON(response, 404, { error: "not_found" });
  } catch {
    return sendJSON(response, 400, { error: "invalid_request" });
  }
});

server.listen(9444, "0.0.0.0");

function createProfile(algorithm, audience, extraClaims) {
  return {
    algorithm,
    audience,
    extraClaims,
    activeKey: "primary",
    jwksOutage: false,
    discoveryOutage: false,
    discoveryRequests: 0,
    groups: ["generic-team"],
    groupsOutage: false,
    groupRequests: 0,
    jwksRequests: 0,
    keys: {
      primary: generateSigningKey(algorithm, "primary"),
      secondary: generateSigningKey(algorithm, "secondary"),
      future: generateSigningKey(algorithm, "future"),
      wrong: generateSigningKey(algorithm, "wrong"),
    },
  };
}

function generateSigningKey(algorithm, label) {
  const pair = algorithm === "ES256"
    ? generateKeyPairSync("ec", { namedCurve: "P-256" })
    : generateKeyPairSync("rsa", { modulusLength: 2048, publicExponent: 0x10001 });
  return { ...pair, label };
}

function publicJWK(key, algorithm) {
  return {
    ...key.publicKey.export({ format: "jwk" }),
    use: "sig",
    kid: key.label,
    alg: algorithm,
  };
}

function issueToken(name, profile, input) {
  const now = Math.floor(Date.now() / 1000);
  const selectedKey = profile.keys[input.key ?? profile.activeKey];
  if (!selectedKey) throw new Error("invalid signing key");
  const header = {
    alg: input.header_alg ?? profile.algorithm,
    kid: input.kid ?? selectedKey.label,
    typ: "JWT",
    ...(input.header ?? {}),
  };
  const claims = {
    iss: profileIssuer(name),
    aud: profile.audience,
    sub: `${name}-user`,
    iat: now,
    nbf: now - 5,
    exp: now + 300,
    ...profile.extraClaims,
    ...(input.claims ?? {}),
  };
  for (const field of input.omit ?? []) delete claims[field];

  let encodedHeader = JSON.stringify(header);
  let encodedClaims = JSON.stringify(claims);
  if (input.mode === "duplicate_header") {
    encodedHeader = `${encodedHeader.slice(0, -1)},"alg":"${profile.algorithm}"}`;
  }
  if (input.mode === "duplicate_claim") {
    encodedClaims = `${encodedClaims.slice(0, -1)},"sub":"duplicate-subject"}`;
  }
  const signingInput = `${base64URL(encodedHeader)}.${base64URL(encodedClaims)}`;
  const signature = signJWT(signingInput, selectedKey.privateKey, input.sign_alg ?? profile.algorithm);
  return `${signingInput}.${signature.toString("base64url")}`;
}

function profileIssuer(name) {
 if (name === "native") return issuerBase;
  const issuer = `${issuerBase}/${name}`;
  return name === "generic" ? `${issuer}/` : issuer;
}

function signJWT(value, key, algorithm) {
  if (algorithm === "PS256") {
    return sign("sha256", Buffer.from(value), {
      key,
      padding: constants.RSA_PKCS1_PSS_PADDING,
      saltLength: 32,
    });
  }
  if (algorithm === "ES256") {
    return sign("sha256", Buffer.from(value), { key, dsaEncoding: "ieee-p1363" });
  }
  return sign("RSA-SHA256", Buffer.from(value), key);
}

function fixtureAuthorized(request) {
  return request.headers.authorization === `Bearer ${fixtureToken}`;
}

async function readBody(request) {
  let body = "";
  for await (const chunk of request) {
    body += chunk;
    if (body.length > 64 * 1024) throw new Error("request too large");
  }
  return body;
}

async function readJSON(request) {
  const body = await readBody(request);
  return body ? JSON.parse(body) : {};
}

function sendJSON(response, status, payload) {
  const body = JSON.stringify(payload);
  response.writeHead(status, {
    "Content-Type": "application/json",
    "Content-Length": Buffer.byteLength(body),
    "Cache-Control": "no-store",
  });
  response.end(body);
}

function base64URL(value) {
  return Buffer.from(value).toString("base64url");
}

function requiredEnv(name) {
  const value = process.env[name];
  if (!value) throw new Error(`${name} is required`);
  return value;
}
