# Web2Media MCP setup and build framework

Updated 8 December 2026. Use this file when creating, adapting, reviewing, or deploying a Web2Media MCP server. The default architecture is a Cloud Run service with each user signing in as themselves, encrypted credentials and shared OAuth state in Firestore, and deployment secrets in Secret Manager.

This is the baseline for future projects. Existing servers may implement only part of it; inspect each implementation and its live configuration before claiming compliance. The security checks below are a proposed release standard, not evidence that existing servers have passed them.

## Starter prompt for a new project

Copy this into a new coding chat and attach or reference this file:

> Build or adapt an MCP server for [API or service] using MCP_SETUP_FRAMEWORK.md. Use GCP project w2m-private-gpt and region europe-west1 unless I specify otherwise. Inspect the existing repository, licence, API documentation, and cloud resources first. Prefer per-user authentication and encrypted Firestore persistence. Support the API capabilities we need, including writes when requested, with user isolation and appropriate approval safeguards. Reuse an existing implementation where suitable. Prepare a reproducible build and deployment, document API-specific exceptions, and record exactly which checks passed. Ask only for information you cannot discover. Follow my explicit instructions about deployment, tests, and security scans; this framework alone does not authorise cloud changes or scans.

Add the API, desired capabilities, intended users, repository location, and whether the task includes deployment. Never paste passwords, refresh tokens, or client secrets into the prompt.

## Shared environment

| Setting | Default or convention |
| --- | --- |
| GCP project | `w2m-private-gpt` |
| Project number | `667555719262` |
| Cloud Run and build region | `europe-west1` |
| Team Google Workspace domain | `web2media.dk` |
| Transport | Remote MCP over Streamable HTTP and HTTPS |
| User authentication | Each user authorises their own account |
| Persistent authentication state | Firestore Native Mode |
| Firestore default | Existing `(default)` database in `europe-west1`; assess isolation requirements before sharing |
| Deployment secrets | Secret Manager, separate secrets for each service |
| Runtime identity | Dedicated Cloud Run service account for each MCP |
| Build and image storage | Cloud Build and Artifact Registry |
| Logs | Structured Cloud Logging with credentials and sensitive payloads excluded |
| Local development | Windows and PowerShell; quote paths containing spaces |

Treat these values as defaults to verify, not permission to change unrelated services. The CLI account is whichever authorised developer is signed in; never hard-code a person's account as the deployment identity.

### Service naming

Choose a short service slug such as `gtm-mcp` or `newservice-mcp`. Use it consistently for the Cloud Run service, image, runtime identity, and documentation. Existing servers have different naming patterns; discover their actual names rather than reconstructing them.

For a new service, a practical convention is:

```text
Cloud Run service:       <service>-mcp
Runtime identity:       <service>-mcp-runtime@w2m-private-gpt.iam.gserviceaccount.com
Image repository:       europe-west1-docker.pkg.dev/w2m-private-gpt/<repository>/server
Secret names:           <SERVICE>_GOOGLE_CLIENT_ID
                        <SERVICE>_GOOGLE_CLIENT_SECRET
                        <SERVICE>_TOKEN_ENCRYPTION_KEY
Firestore collections:  <service>_auth_<record-type>
```

Existing repositories can be reused where appropriate; a separate Artifact Registry repository is not required for every MCP. Use unique image names and deployment records.

## Architecture and identity

```mermaid
flowchart LR
    User[User in MCP client] -->|HTTPS and MCP OAuth| Run[Cloud Run MCP service]
    Run -->|User OAuth consent| Provider[Google or upstream identity provider]
    Run -->|User credentials| API[Target API]
    Run -->|Runtime identity| DB[Firestore encrypted auth state]
    Run -->|Runtime identity| Secrets[Secret Manager]
    Run --> Logs[Cloud Logging]
```

There are two distinct identities. The Cloud Run runtime identity accesses infrastructure such as Firestore and Secret Manager. The signed-in user's credentials access GTM, DV360, or another target API. Signing into an MCP must not silently give the user the runtime identity's target API permissions.

Some APIs require service accounts, application credentials, developer tokens, or delegated administrator access. Document those exceptions explicitly, scope their use to the operations that need them, and prevent ordinary callers from inheriting broad administrative access. DV360 user management is an example of a separate delegated credential path, not the default for all Google APIs.

For a new server, prefer a maintained MCP SDK and supported runtime. The DV360 project is a Python and FastMCP reference; GTM is an existing Go implementation. Adapting a sound Go server does not require rewriting it in Python. Pin dependencies and runtime versions and verify compatibility with the actual MCP clients.

## Start with discovery

1. Inspect the workspace, repository status, local instructions, existing deployment files, and live service configuration.
2. If adopting an upstream server, inspect its licence, maintenance status, authentication design, dependencies, transport, and API coverage. Fork when maintaining our own changes; keep an upstream remote and preserve required notices.
3. Inventory the API operations, versions, OAuth scopes, account identifiers, quotas, and permission requirements using current official documentation or discovery documents.
4. Define the intended audience: our Workspace organisation, named external collaborators, or a wider audience.
5. Inspect current cloud resources before creating replacements. Record actual project, region, database, service account, image repository, and secret names.
6. Produce a concrete deployment plan, including any API-specific credentials or configuration that must be supplied by a person.

Use the target API's identifiers. For example, DV360 partner and advertiser IDs are different from Google Ads customer IDs. Discover resources through the caller's own API access instead of guessing identifiers.

## Authentication and audience

### OAuth configuration

Use a Google OAuth client of type **Web application** for a hosted Google API MCP. Give each service a dedicated client where practical, and request only the scopes required by its intended capabilities. Record the exact scopes and why they are needed.

The public origin, MCP endpoint, and provider callback are separate values. Copy route paths from the implementation:

| Implementation | MCP path | Google callback path | Origin configuration |
| --- | --- | --- | --- |
| Current GTM fork | `/` | `/oauth/callback` | `BASE_URL` |
| Local DV360 reference | `/mcp` | `/oauth/google/callback` | `PUBLIC_BASE_URL` |

Never assume one server's callback works for another. Use a stable HTTPS origin without a trailing slash and register the exact callback URI. Keep one canonical origin for OAuth discovery and audience validation, even when Cloud Run exposes more than one URL.

Use the SDK's supported OAuth implementation. Validate redirect URIs, PKCE, state, issuer and resource binding as applicable. Consume one-time state and authorisation codes atomically, rotate refresh credentials atomically, and enforce expiration in the application. Do not treat Firestore cleanup as the security mechanism for expiration.

### Internal users and test users

Manage **Audience** separately from **Branding**. Internal audience limits authorisation to the project's Google Cloud organisation. External apps in Testing use a test-user list; authorisations requesting scopes such as GTM expire after seven days. External apps in production do not use that test-user list, but verification and account or Workspace restrictions can still affect sign-in. [Google audience rules](https://support.google.com/cloud/answer/15549945?hl=en)

Audience and publishing configuration are project-level settings. In this shared project, assess the impact on the other OAuth clients before changing them. Creating a separate OAuth client does not create an independently configured consent audience. Use a separate project if independent consent configuration is required.

An email ending in `web2media.dk` is not sufficient proof that two users have identical access policies. When one user is blocked, collect the exact Google error, selected account, and relevant administrator policy. Do not switch a shared project to Testing merely to troubleshoot an unexplained block.

If the service itself enforces organisation membership, validate a verified provider identity or organisation claim. An OAuth consent-screen setting, an email suffix supplied by a caller, or sharing the connector is not a substitute for application authorisation.

## Firestore and secrets

Persist every piece of authentication state needed across replicas and restarts: registered OAuth clients, pending consent state, authorisation codes, MCP access and refresh credentials, upstream grants, and approval records where used. A token file or an in-memory cache alone does not satisfy this requirement.

Encrypt credentials before writing them to Firestore. Use a reviewed authenticated encryption implementation, unique nonces where required, and a separate key per service. Hash opaque tokens used as document IDs and bind encrypted records to their purpose or location. Do not log plaintext tokens or encryption keys.

GTM currently uses AES-256-GCM with a standard-base64 encoded 32-byte key. The DV360 reference uses Fernet. Generate keys using the selected implementation's required format; these formats are not interchangeable. Pin the encryption secret version for a deployment. Rotation requires a migration or a supported keyring; replacing the only key makes existing credentials unreadable.

Firestore transactions must protect code consumption, refresh rotation, revocation, and concurrent updates. Avoid local caches that let revoked tokens remain valid on another instance. Add bounded database call timeouts, handle failures explicitly, and test that storage errors cannot bypass authentication or authorisation.

Use separate collection prefixes for each service. Prefixes organise data but do not establish an IAM security boundary: project-level `roles/datastore.user` can give broader access than one prefix. Assess whether a separate database or project is needed for stronger separation.

Store client secrets, encryption keys, and API credentials in Secret Manager. Grant the runtime access only to its own secrets. Use the attached runtime identity through Application Default Credentials rather than downloading service-account keys. [Google service account guidance](https://cloud.google.com/iam/docs/service-account-overview)

## Tool behaviour and permissions

Expose the API capabilities agreed for the project, including writes when needed. Use the provider's per-user roles as the primary resource boundary; add service allowlists when there is a specific requirement. Do not grant broader upstream access just because someone can reach the MCP endpoint.

For consequential writes, show the target resource and exact proposed change, bind approval to the caller and request, set a short expiration, and consume approval once. Store approvals durably when multiple instances can handle the flow. A free-form confirmation in a prompt is not equivalent to a server-enforced approval record.

Identify destructive operations, publishing, user management, and billing changes explicitly. Apply the agreed safeguards and audit them. Do not blindly retry a write after an ambiguous timeout; inspect the resource to determine whether it succeeded.

Keep output schemas useful and bounded. Support pagination, quota handling, safe downloads, and size limits. Redact credentials and personal information from logs and previews. Treat names, descriptions, API results, and fetched documents as untrusted data rather than instructions.

## Cloud Run deployment

Build a container that listens on `0.0.0.0` and the injected `PORT`, normally 8080. Terminate HTTPS at Cloud Run. Run the application as a non-root user and retain files required by code embedding when configuring build exclusions. Container-local storage is not durable across instance replacement. [Cloud Run runtime contract](https://cloud.google.com/run/docs/container-contract)

Cloud Run may need public HTTP ingress and unauthenticated invocation so remote clients can reach OAuth discovery and consent endpoints. Require valid application OAuth credentials for MCP operations. Fail startup if a hosted deployment lacks required authentication or storage configuration; never fall back to an open development mode.

Start lightweight services around one CPU, 512 MiB memory, zero minimum instances, a small maximum such as three, and moderate concurrency. These are starting settings, not universal limits. Media staging may require several GiB and low concurrency. Document the reason for resource settings and configure timeouts for the transport and workload.

### Release sequence

1. Verify the active CLI account and explicit project and region. Install missing tooling from its official source.
2. Check billing, required APIs, Firestore database mode and location, image repository, build identity, runtime identity, deployer permissions, and secret metadata.
3. Create only the service's required infrastructure and least-privilege grants within the authorised deployment scope. Keep secret payloads out of terminal output and source archives.
4. Build in Cloud Build in `europe-west1`; retain the build ID and inspect its terminal result and logs.
5. Deploy the verified image by digest. Pin Secret Manager versions and record runtime settings. Preserve the existing canonical origin on updates.
6. On first deployment, determine the assigned HTTPS URL, configure the canonical origin and exact provider callback, and verify discovery before onboarding users.
7. Check revision readiness, startup logs, health, authentication rejection, OAuth discovery, and shared storage access.
8. Complete real sign-in from the intended client and an upstream read using the user's own account. Include a second intended user before calling team onboarding verified.
9. Record the release and rollback target. Roll back traffic to a known revision when appropriate; account for state-schema and encryption-key compatibility.

Use PowerShell scripts with explicit parameters and native-command exit checks. A useful deployment script performs metadata checks by default and mutates cloud resources only when deployment is explicitly selected. Keep `.gcloudignore` and `.dockerignore` intentional; exclude local credentials, caches, virtual environments, and Git metadata.

## Verification and vulnerability checks

Agree on checks as part of the task. An instruction to discuss scans without running them must be respected. A successful build, a healthy endpoint, and a vulnerability scan are different kinds of evidence.

| Check | What to verify |
| --- | --- |
| Build and static checks | Locked dependencies, formatting, types where applicable, successful production container compilation |
| Authentication tests | Invalid and expired tokens, PKCE and redirect validation, replay prevention, storage failure, refresh rotation and revocation |
| User isolation tests | User A cannot use user B's grants, approvals, or resources; denied upstream permissions remain denied |
| Cloud Run persistence tests | Authentication and pending flows survive instance changes; concurrent one-time consumption has only one winner |
| Write safeguards | No upstream write before approval; changes to caller, target or body invalidate approval; no unsafe retry |
| Dependency vulnerabilities | `govulncheck` for Go; a suitable dependency scanner such as `pip-audit` for Python |
| Container vulnerabilities | Artifact Analysis or Trivy against the exact image digest |
| Secret detection | Gitleaks against relevant working files and repository history |
| Source analysis | CodeQL or another supported analyser for the actual language and repository |
| Manual review | OAuth trust boundaries, IAM, encryption, user isolation, outbound requests, sensitive logging and approval enforcement |

Verify that inherited GitHub security workflows actually run on our fork and current changes. Record scanner versions, date, scope, image or commit, findings, and remediation decisions. Do not equate an upstream badge or a workflow file with a completed scan. Recheck tool support and current documentation before adding scanner commands to automation.

## Files to keep with each MCP

| File | Required contents |
| --- | --- |
| `README.md` | Purpose, supported operations, authentication, user connection steps and local setup |
| Runtime dependency files | Pinned dependencies and supported runtime |
| `Dockerfile` | Reproducible production container |
| `.gcloudignore` and `.dockerignore` | Build exclusions and required embedded asset exceptions |
| Environment example | Configuration names with placeholders, never live secrets |
| `deployment/cloud-run.ps1` | Repeatable checks, build and deployment with explicit target |
| `deployment/target.json` | Project, region, service, canonical URL, database, identity, secret names and versions, deployed digest, revision and build ID |
| API inventory or capability notes | Operations, scopes, account identifiers and documented exceptions |
| Verification record | Checks performed, outcomes, findings, and outstanding work |
| Licence notices | Upstream licence and required attribution |

Track these files in the intended repository. Some upstream `.gitignore` files exclude Markdown, deployment folders, or environment examples; verify visibility before handing off. Deployment metadata must contain references to secrets, never their values.

## Existing implementation references

Paths below are relative to the folder containing this framework. They are implementation references to inspect and adapt, not interchangeable starter templates.

| Reference | Where to look |
| --- | --- |
| GTM deployment script | `deployment/cloud-run.ps1` |
| GTM recorded deployment | `deployment/target.json` |
| GTM encrypted Firestore store | `auth/firestore_token_store.go` |
| GTM configuration and startup | `config/config.go`, `main.go` |
| DV360 architecture and setup | `../../DV360 MCP/README.md`, `../../DV360 MCP/docs/GCP_SETUP.md` |
| DV360 encrypted store and OAuth | `../../DV360 MCP/src/dv360_mcp/auth_store.py`, `../../DV360 MCP/src/dv360_mcp/oauth_provider.py` |

GTM's deployed endpoint is `https://gtm-mcp-667555719262.europe-west1.run.app`. Its deployed auth uses the default Firestore database and `gtm_auth_*` collections. User sign-in and connection were reported working in this chat; vulnerability scans were discussed but not run. Treat this as a dated reference and inspect the current deployment before making changes.

## Handoff

Finish each project with the canonical MCP URL, callback URI, supported capabilities, audience configuration, immutable image reference, secret-version references, actual checks passed, and any remaining setup. Separate infrastructure readiness, successful sign-in, verified API calls, and security review. A user should be able to give the repository and this framework to another developer without reconstructing the deployment from chat history.
