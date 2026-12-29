# Poll GitHub as your own GitHub App

By default the dashboard reads GitHub as a person: the account that approved **Connect GitHub**, or the owner of a pasted token. That person's hourly limit (5,000 requests) is shared with every other tool they are signed in to, so AgentSmith holds back.

A GitHub App of your own has a limit of its own: at least 5,000 requests an hour for each installation, up to 12,500 as repositories and users grow, and 15,000 on GitHub Enterprise Cloud. The dashboard then polls with the App's installation token, which GitHub lets live for one hour.

The dashboard never holds the App's private key. It asks a **token source** for each token: a command you name, or an HTTPS URL. Anything that answers in this form works:

```json
{"token": "ghs_…", "expires_at": "2026-01-02T17:00:00Z"}
```

That is also what GitHub answers when a token is made, so a signer can pass GitHub's answer on as it is.

## 1. Create the App

On GitHub: your organization's **Settings → Developer settings → GitHub Apps → New GitHub App** (or the same under your own account).

- **Webhook:** off. No callback URL.
- **Where can this be installed:** only on this account.
- **Repository permissions,** all **Read-only**:

| Permission | What for |
|---|---|
| Actions | runs and jobs |
| Administration | the runner list, and whether fork pull requests may run workflows |
| Checks | only to tell when GitHub gave up on a job because no runner took it. Without it those jobs look like any cancelled job |
| Metadata | always on |

- **Organization permissions,** only when you use organization runners: **Self-hosted runners: Read-only**, for runner groups.

If you add a permission to an App that is already installed, its owner has to accept it on the installation's page. Give it nothing more. AgentSmith only reads with this token; it never registers a runner with it.

After creating it, note the **App ID** (or the Client ID) and click **Generate a private key**. GitHub downloads a `.pem` file once.

## 2. Install it

On the App's page: **Install App** → your organization → **Only select repositories** → the repositories you watch. The address of the page you land on ends in the **installation ID**: `https://github.com/organizations/acme/settings/installations/INSTALLATION_ID`.

The App must be on at least one watched repository, or its token is not used. A watched repository it is not on is not synced with it; the sync status names one, and `token-source check` lists them all.

One token source is one installation. Repositories of another organization need the App's installation there, and a dashboard polls with one of them.

## 3. Keep the key where no CI job can read it

Whoever has the private key can act as the App on every installation. In order of preference:

1. In a cloud key vault that signs for you and never gives the key out ([below](#a-signer-that-keeps-the-key-in-a-key-vault)).
2. On another machine that answers at an HTTPS URL.
3. In a file on the dashboard's machine, readable only by the account the server runs as. No CI job may run as that account.

```sh
# as root, for a server that runs as the user "agentsmith-server"
install -d -m 0700 -o agentsmith-server /etc/agentsmith-app
install -m 0600 -o agentsmith-server app.pem /etc/agentsmith-app/app.pem
```

Then delete the downloaded copy.

## 4. Point the dashboard at it

Run these on the dashboard's machine, as the account the server runs as, then restart the server.

**A command.** `agentsmith` comes with a signer that uses a key file:

```sh
agentsmith server github token-source set -- \
  /usr/local/bin/agentsmith server github app-token \
  --app-id APP_ID --installation-id INSTALLATION_ID --key-file /etc/agentsmith-app/app.pem
```

Everything after `--` is the program and its arguments. The program needs its absolute path. It runs without a shell, as the server's account, and must print the JSON above on stdout and exit 0. Never put a secret in the arguments: other accounts on the machine can see them.

**Its environment** is not the server's, which may hold secrets the program has no use for. It gets only these, when they are set: `HOME`, `USER`, `LOGNAME`, `PATH`, `LANG`, `LANGUAGE`, `LC_*`, `TZ`, `TMPDIR`, `HTTP_PROXY`, `HTTPS_PROXY`, `NO_PROXY` (also in lower case), `SSL_CERT_FILE` and `SSL_CERT_DIR`. A program that needs another one, such as `AWS_PROFILE`, sets it itself, or gets it from `env` (nothing secret: these are arguments too):

```sh
agentsmith server github token-source set -- /usr/bin/env AWS_PROFILE=signer /usr/local/bin/my-signer
```

**A URL.** The dashboard sends `GET` with `Authorization: Bearer <credential>` and expects status 200 and the JSON above:

```sh
agentsmith server github token-source set --url https://signer.example.com/token --credential-file ./signer-credential
```

The credential comes from that file (it must be `0600`) or from stdin. It is stored in the dashboard's database next to its other secrets, never in `server.json`, and no page or API shows it. It is stored together with the URL and sent to no other: to use another URL, run `set` again with its credential. The URL must be `https://`, except to the same machine. Redirects are not followed.

`set` first asks the source for a token and tries it on GitHub. It changes nothing when that fails.

**Restart the server after `set` with another source, and after `clear`.** Until then it does not ask the old source any more, says "Restart the server to use the new token source", and polls with its current token until that expires, then with the login. A new credential for the same URL needs no restart: the next renewal uses it.

| Command | What it does |
|---|---|
| `server github token-source set …` | Checks a source and saves it. `--no-check` saves it without asking. |
| `server github token-source check` | Asks the saved source for a token and tries it on GitHub. |
| `server github token-source clear` | Removes the source and the URL's credential. |
| `server github app-token …` | Prints one token for the App: the built-in signer. |

The source can only be set here, on the server: a command runs as the server's account, so no page, API or MCP tool can change it.

## What happens then

- **Renewal.** The dashboard asks for a new token 5 minutes before the current one expires. A source has 30 seconds to answer, with at most 64 KiB.
- **A new token is tried first**: GitHub must accept it, and it must read at least one watched repository. One that does not never replaces a login that works.
- **A command past 30 seconds or 64 KiB is killed,** with everything it started. A command that ends by itself must not leave anything running in the background: the dashboard does not clean that up, and a leftover process that still holds stdout makes the call fail.
- **Only in memory.** Tokens are never written to disk or to a log. After a restart the dashboard asks for a new one.
- **When renewal fails,** the Overview and the GitHub card in Settings say so and why, and MCP's `what_needs_attention` lists `github_token_source`. The current token stays in use until it expires. Then the login (Connect GitHub or a poll token) polls, with its own limits. Keep one connected as a fallback: without one, sync stops. The dashboard tries again after 1, 2, 4 and 8 minutes, then every 15, or at once with **Try again now**. When a token comes, it goes back to the App.
- **Requests.** The App has a budget and an hourly cap of its own: 4,000 unless you set another (Settings → GitHub → **GitHub App: requests per hour**, 60 to 15,000). If other tools use the same installation, lower it. The rules for a person's login (sync at most every 2 minutes, 1,000 requests left for their other tools) do not apply; AgentSmith stops when GitHub says 200 are left. The fast read of waiting and running jobs counts apart, up to 3,000 an hour, and comes first: full syncs wait when the rest of the App's allowance is needed for it.
- **Settings** still lists repositories to tick from the connected account. Without one, type them as `owner/repo`.

If it does not work, run `token-source check`: it shows what your command writes to stderr. The server itself throws that away, because it could hold a secret.

| The dashboard says | Look at |
|---|---|
| answered with an error | the command's exit status, or the URL's status code and the credential |
| did not answer in time | 30 seconds were not enough |
| could not be reached | the URL's name, port and certificate |
| gave an answer in another form | the JSON above; the token must start with `ghs_`, since any other acts as a person |
| gave a token that has expired | a cache in the signer, or a wrong clock |
| GitHub did not accept the token | the App is suspended or uninstalled |
| GitHub App is not installed on the watched repositories | the repositories in the App's installation (step 2). The dashboard looks again on its own, at once with **Try again now** |
| no credential is stored for the token URL | run `token-source set --url` again; the stored one, if any, is for another URL |
| Restart the server to use the new token source | `set` or `clear` was run and the server not restarted |

A permission the App lacks shows as a sync error that names the repository and what could not be read.

## A signer that keeps the key in a key vault

With the key in a cloud key vault, nothing on the dashboard's machine can copy it: the machine may only ask the vault to sign. This example is not part of AgentSmith. It uses AWS KMS with the App's key imported as an RSA 2048 `SIGN_VERIFY` key; it needs `aws`, `openssl`, `curl` and `jq`.

```sh
#!/bin/sh
# /usr/local/bin/app-token-kms APP_ID INSTALLATION_ID KMS_KEY_ID
set -eu
export AWS_DEFAULT_REGION=us-east-1
app=$1 installation=$2 key=$3

b64url() { openssl base64 -A | tr '+/' '-_' | tr -d '='; }

now=$(date +%s)
head=$(printf '{"alg":"RS256","typ":"JWT"}' | b64url)
claims=$(printf '{"iat":%d,"exp":%d,"iss":"%s"}' $((now - 60)) $((now + 540)) "$app" | b64url)

# The vault signs; the key never leaves it.
msg=$(mktemp)
trap 'rm -f "$msg"' EXIT
printf '%s.%s' "$head" "$claims" > "$msg"
sig=$(aws kms sign --key-id "$key" --message "fileb://$msg" --message-type RAW \
  --signing-algorithm RSASSA_PKCS1_V1_5_SHA_256 --query Signature --output text | tr '+/' '-_' | tr -d '=')

# The JWT goes to curl on stdin, so the process list does not show it.
printf 'header = "Authorization: Bearer %s.%s.%s"\n' "$head" "$claims" "$sig" |
  curl -fsS --config - --max-time 20 -X POST -H 'Accept: application/vnd.github+json' \
    "https://api.github.com/app/installations/$installation/access_tokens" |
  jq -c '{token, expires_at}'
```

```sh
agentsmith server github token-source set -- /usr/local/bin/app-token-kms APP_ID INSTALLATION_ID alias/github-app
```

- Give the dashboard machine's identity `kms:Sign` on that one key and nothing else. Whoever can run code as the server can still ask for signatures, but only while they are on the machine, and the vault logs each one.
- Keep the script writable by root only.
- The same script can run elsewhere, behind an HTTPS URL that checks a bearer credential.
- **Google Cloud KMS** signs with an `RSA_SIGN_PKCS1_2048_SHA256` key. It signs the SHA-256 digest of `head.claims` instead of the text itself; the rest is the same.

### Azure Key Vault

[`examples/app-token-azure.sh`](examples/app-token-azure.sh) is a complete signer for Azure Key Vault. It needs only `sh`, `curl` and `openssl`, and it signs in to Azure with a certificate, so no shared secret exists anywhere: the certificate's private key is made on the dashboard's machine and stays there.

1. **In Azure:** a key vault with role-based access, and an **App registration** for the dashboard (in the portal: Microsoft Entra ID, **App registrations**). It needs no redirect URI and no client secret. Its overview page shows the two ids for step 5: **Application (client) ID** is `CLIENT_ID` and **Directory (tenant) ID** is `TENANT_ID`. The registration's service principal, which has the same name, is what gets the right to sign in step 4.
2. **On the dashboard's machine,** install the script and make the certificate it signs in with. Only `signer.crt`, the public half, goes to Azure (the App registration's **Certificates & secrets**):

   ```sh
   # as root, for a server that runs as the user "agentsmith-server"
   install -m 0755 -o root app-token-azure.sh /usr/local/bin/app-token-azure.sh
   install -d -m 0700 -o agentsmith-server /etc/agentsmith-app

   # as agentsmith-server
   umask 077
   openssl req -x509 -newkey rsa:2048 -nodes -days 365 -subj "/CN=agentsmith-signer" \
     -keyout /etc/agentsmith-app/signer.key -out /etc/agentsmith-app/signer.crt
   ```

3. **Import the App's key** into the vault, allowed to do nothing but sign, then delete the downloaded file. A key imported this way cannot be read back out:

   ```sh
   az keyvault key import --vault-name VAULT --name github-app --pem-file app.pem --ops sign
   ```

4. **Give the service principal the right to sign with that one key** and nothing else: a role with the single data action `Microsoft.KeyVault/vaults/keys/sign/action`, assigned on the key itself. The built-in **Key Vault Crypto User** also works, but allows more than signing.
5. **Write the config as `agentsmith-server`,** the account that made the certificate in step 2: `/etc/agentsmith-app/signer.conf`, mode `0600`. If you write it as root instead, give it to that account afterwards (`chown agentsmith-server`), or the server cannot read it. Nothing in it is a secret, but it decides where tokens are sent, so only root or the server's account may be able to write it; the script refuses one that group or others can write. Both file paths must be absolute. `KEY_VERSION=…` is optional and names one version of the key; without it the vault uses the current one:

   ```
   APP_ID=123456
   INSTALLATION_ID=12345678
   TENANT_ID=00000000-0000-0000-0000-000000000000
   CLIENT_ID=11111111-1111-1111-1111-111111111111
   CERT_FILE=/etc/agentsmith-app/signer.crt
   CERT_KEY_FILE=/etc/agentsmith-app/signer.key
   VAULT_URL=https://VAULT.vault.azure.net
   KEY_NAME=github-app
   ```

6. **Point the dashboard at it** and restart the server:

   ```sh
   agentsmith server github token-source set -- \
     /bin/sh /usr/local/bin/app-token-azure.sh /etc/agentsmith-app/signer.conf
   ```

- **The certificate ends** after the days you gave it (365 above). Renewal then fails with "the sign-in to Azure failed" and the dashboard falls back to the login, so note the date: make a new certificate, add its public half to the App registration, then remove the old one.
- **`signer.key` can be copied.** Unlike a cloud machine's own identity, whoever copies it can ask the vault for signatures from anywhere, until the certificate is removed from the App registration. After a break-in, remove it there first. They still never get the App's key, and the vault logs each signature.
- A vault of its own for this one key keeps the role simple.
