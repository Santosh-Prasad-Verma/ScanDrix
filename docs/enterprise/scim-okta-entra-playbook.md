# SCIM 2.0 Provisioning Playbook (Okta & Microsoft Entra ID)

ScanDrix implements RFC 7643 / RFC 7644 SCIM 2.0 provisioning under `/api/v1/scim/v2`:

- `GET/POST/PUT/PATCH/DELETE /Users`
- `GET/POST/PUT/PATCH/DELETE /Groups`
- `GET /ServiceProviderConfig`, `GET /Schemas`, `GET /ResourceTypes`

## 1. Prerequisites

1. Enterprise plan active for your workspace.
2. Workspace Owner or Admin role to mint a scoped SCIM Bearer token in **Settings → Enterprise SSO & SCIM**.

## 2. Okta Configuration

1. In Okta Admin Console, add a custom SCIM 2.0 integration (`OAuth Bearer Token` auth mode).
2. Base URL: `https://<your-scandrix-domain>/api/v1/scim/v2`
3. Unique identifier field for users: `userName` (primary corporate email).
4. Enable **Create Users**, **Update User Attributes**, **Deactivate Users**, and **Push Groups**.
5. Map Okta Group Push to `/Groups` so ScanDrix repository role synchronization reflects directory groups atomically in PostgreSQL under RLS.

## 3. Microsoft Entra ID (Azure AD) Configuration

1. Create an Enterprise Application -> **Provisioning Mode: Automatic**.
2. Tenant URL: `https://<your-scandrix-domain>/api/v1/scim/v2`
3. Secret Token: Paste the workspace SCIM Bearer token generated in ScanDrix.
4. Click **Test Connection**, save, and enable both Users and Groups attribute mappings.

## 4. Security & Quota Guarantees

- Seat quotas enforced via workspace `license.Resolver` before provisioning users.
- Groups state is stored directly in PostgreSQL (`FORCE ROW LEVEL SECURITY`) with fail-closed `503` if tenant DB store is absent.
- SCIM bearer tokens are hashed at rest and never logged.
