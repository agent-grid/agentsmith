# GitHub Actions in AgentSmith Cloud

Signing in to AgentSmith Cloud grants no repository access. To see Actions jobs, connect a separate read-only GitHub App to the workspace. The private AgentSmith server uses its own credentials.

## Sign in and verify your identity

On hosted Cloud, choose **Continue with AgentGrid**. Your first sign-in creates a private workspace. AgentGrid manages your identity and account recovery. If you lose access, recover your account in AgentGrid. Cloud offers no local recovery codes or additional sign-in methods in this mode.

For sensitive actions, choose **Verify with AgentGrid** and actively confirm your identity with the same account in AgentGrid. Return to Cloud in the same tab and repeat the action. Cloud never submits the original action automatically. You can also start verification from **Account → Verify identity**.

Under **Account → Cloud sessions**, revoke another Cloud session or sign out of this one. Signing out leaves your AgentGrid session active. On a shared device, sign out of AgentGrid separately. **Delete Cloud account** permanently removes your Cloud account, memberships and the data in every workspace you own. Export any history you need first. Your shared AgentGrid identity remains intact.

Legacy installations with direct sign-in offer **Continue with Google** and **Continue with GitHub**. Manage linked sign-in methods and recovery codes under **Account**. The GitHub sign-in client is separate from the GitHub App below, even if you use the same GitHub account for both.

Cloud reads `GET /api/auth/providers` before offering sign-in options. If you see **Sign-in options unavailable**, retry. If it persists, ask the operator to check that the endpoint returns only the configured set (`["agentgrid"]` or `["google","github"]` in the `providers` field) and that your account uses that mode.

## Register the App

1. In GitHub developer settings, create a GitHub App. Use the public HTTPS origin of your Cloud service as its homepage. For a service used by other accounts, allow installation on other accounts.
2. Set the URLs below, replacing `https://example.com` with that same origin. Enable **Redirect on update**. Leave **Request user authorization (OAuth) during installation** off. If enabled, the installation can return to the callback instead. Cloud performs a fresh authorization with PKCE on either path.
3. Enable expiring user access tokens. Set repository **Actions** and **Metadata** to **Read-only**. Leave other repository, organization and account permissions unset. Leave device flow disabled.
4. Activate webhooks with a unique high-entropy secret of at least 32 bytes. GitHub delivers [installation and authorization lifecycle events](https://docs.github.com/en/webhooks/webhook-events-and-payloads#installation) automatically. Job events are unnecessary.
5. Generate a client secret and RSA private key. Configure Cloud using the fields below. Keep the configuration and secret files outside the repository, with mode `0600` inside directories with mode `0700`.

| App setting | URL |
| --- | --- |
| Callback URL | `https://example.com/connect/github/callback` |
| Setup URL | `https://example.com/connect/github/setup` |
| Webhook URL | `https://example.com/connect/github/webhook` |

| Cloud configuration | Value |
| --- | --- |
| `app_id` | Numeric GitHub App ID as a string |
| `app_slug` | The slug after `/apps/` in the App's GitHub URL |
| `app_client_id` | Client ID for this App |
| `app_client_secret_file` | Absolute path to the client secret file |
| `app_private_key_file` | Absolute path to the PEM private key |
| `webhook_secret_file` | Absolute path to the shared webhook secret |

Preserve webhook request bytes and the signature, event and delivery headers through the TLS proxy. Allow JSON payloads up to 25 MiB. Suppress query strings, request bodies, cookies and authorization headers in logs. Keep system time synchronized for signed App requests.

## Connect a workspace

Sign in again if your session needs verification. As the workspace owner, start **Connect GitHub** from the intended workspace and choose your personal account or an organization you administer. Choose **Only select repositories** and grant the App access to the repositories you need. Finish authorization in the same browser within ten minutes. In Cloud, enable the subset you want to monitor. Additions on GitHub require a separate selection in Cloud.

Each workspace binds one installation, and each installation can bind one workspace. To change accounts, disconnect first. A personal installation must match the authenticated GitHub user ID. For an organization, Cloud checks the [authenticated user's memberships](https://docs.github.com/en/rest/orgs/members#list-organization-memberships-for-the-authenticated-user) for an active administrator role on the matching organization ID. Repository administration alone is insufficient.

Each viewer connects separately after the owner. Cloud verifies [installation and repository access](https://docs.github.com/en/rest/apps/installations#list-repositories-accessible-to-the-user-access-token) for the owner and viewer before returning enabled repositories, jobs or runner mappings. If access cannot be verified, those details stay hidden. For a smoke check, compare a viewer with access to a selected repository against one without access. Only the first should see its jobs.

## Refresh and troubleshoot

Cloud polls once per minute when eligible. The poller reads runs created in the last 24 hours and follows previously open runs until completion. A rerun of an older completed run can fall outside this window. Dashboard results include up to 250 recent jobs. Export includes the retained authorized history. Polling removes completed runs after 30 days. Queued jobs have no confirmed start time. Runner mapping uses the repository and runner ID reported by a device. Cloud never requests runner inventory or administration access.

| Signal | What to do |
| --- | --- |
| `approval_pending` | Wait for organization approval, then start Connect GitHub again as an organization administrator. |
| `saml_required` or missing organization | Start an active SSO session with the organization on GitHub, then reconnect and authorize the App. |
| `reauth_required` | Sign in again and reconnect. Verify expiring GitHub user tokens are enabled. |
| `selected_required` or `permission_denied` | Check the installation selection and the two read-only permissions. Reconnect after correcting them. |
| `admin_required` | Connect with the personal owner or an active organization administrator. |
| `already_bound` | Disconnect the existing workspace before using that installation elsewhere. |
| `rate_limited` or stale jobs | Check the last sync time. Cloud backs off on errors and respects GitHub retry and reset headers. Installation polling reserves 1,000 GitHub requests and spends at most 1,200 requests across the current minute and the preceding 60 minutes. |

## Revoke access

Disconnecting a viewer removes that viewer's grant. Removing a member also deletes their grant. Disconnecting the owner clears the workspace binding, grants and cached GitHub history. Deselecting or removing a repository clears its jobs. Suspension and uninstall clear the binding. After reinstatement, reconnect and select repositories again.

Local disconnect leaves the App installed on GitHub. To withdraw GitHub access, revoke the App under authorized GitHub Apps or uninstall it from the account. Check recent webhook deliveries and redeliver failed events. Cloud verifies the raw body with HMAC-SHA256 and remembers delivery and payload digests for 30 days.

Cloud encrypts access and refresh tokens with AES-GCM using a key derived from the App private key. Installation tokens stay in memory. A rotated or unreadable key hides repository data until access is verified again. Cloud keeps the workspace binding and retained history. Reconnect after rotation. If a key was configured incorrectly, restore the correct key and verify access. Export any history you need before rotation. Protect backups and expire old copies according to your retention policy.
