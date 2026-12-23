#!/bin/sh
# app-token-azure.sh CONFIG_FILE
#
# A token command for AgentSmith's GitHub token source (docs/github-app.md).
# It prints
#   {"token":"ghs_...","expires_at":"..."}
# for a GitHub App whose private key is a sign-only key in Azure Key Vault.
# The App's key never leaves the vault: this script asks the vault to sign a
# 10-minute JWT and trades it at GitHub for a one-hour installation token.
#
# It signs in to Azure as a service principal with a certificate, so no
# shared secret exists: the certificate's private key is made on this machine
# and stays here; Azure only ever gets the public certificate.
#
# CONFIG_FILE holds KEY=value lines (no quotes, no spaces around "="):
#   APP_ID, INSTALLATION_ID   the GitHub App and its installation
#   TENANT_ID, CLIENT_ID      the app registration that may only "sign"
#   CERT_FILE                 its public certificate (PEM, absolute path)
#   CERT_KEY_FILE             that certificate's private key (PEM, mode 0600,
#                             absolute path)
#   VAULT_URL                 https://<vault>.vault.azure.net
#   KEY_NAME                  the App key's name in the vault
#   KEY_VERSION               optional: that key's version; the current one if absent
# Nothing in it is a secret, but it decides where tokens are sent: only root
# or the account that runs this may be able to write it.
#
# Nothing secret is put in a program argument or written to stdout or stderr.
# Needs: sh, curl, openssl, sed, tr, date, stat.
set -eu
umask 077

fail() { echo "app-token-azure: $1" >&2; exit 1; }

[ $# -eq 1 ] || fail "usage: app-token-azure.sh CONFIG_FILE"
cfg=$1
[ -f "$cfg" ] || fail "config file not found"
[ -r "$cfg" ] || fail "cannot read the config file: the account that runs this has no right to"

# mode FILE: its permission bits in octal, a symlink's target's. GNU stat
# first: its -f means something else and prints before it fails. Quiet, as
# stat's own error would print the path; the caller refuses what is not octal.
mode() { stat -L -c '%a' -- "$1" 2> /dev/null || stat -L -f '%Lp' -- "$1" 2> /dev/null; }
m=$(mode "$cfg") || m=''
case $m in
  '' | *[!0-7]*) fail "cannot read the permissions of the config file" ;;
  *[2367]? | *[2367]) fail "the config file must not be writable by group or others" ;;
esac

APP_ID='' INSTALLATION_ID='' TENANT_ID='' CLIENT_ID='' CERT_FILE='' CERT_KEY_FILE='' VAULT_URL='' KEY_NAME='' KEY_VERSION=''
LOGIN_URL=https://login.microsoftonline.com GITHUB_API=https://api.github.com
n=0 cr=$(printf '\r')
while IFS= read -r line || [ -n "$line" ]; do
  n=$((n + 1))
  line=${line%"$cr"} # a file saved with Windows line ends
  case $line in
    '#'*) continue ;;
    *=*) ;;
    *[![:space:]]*) fail "line $n of the config file has no \"=\"" ;;
    *) continue ;;
  esac
  k=${line%%=*} v=${line#*=}
  case $k in
    APP_ID) APP_ID=$v ;;
    INSTALLATION_ID) INSTALLATION_ID=$v ;;
    TENANT_ID) TENANT_ID=$v ;;
    CLIENT_ID) CLIENT_ID=$v ;;
    CERT_FILE) CERT_FILE=$v ;;
    CERT_KEY_FILE) CERT_KEY_FILE=$v ;;
    VAULT_URL) VAULT_URL=${v%/} ;;
    KEY_NAME) KEY_NAME=$v ;;
    KEY_VERSION) KEY_VERSION=$v ;;
    LOGIN_URL) LOGIN_URL=${v%/} ;;   # for tests
    GITHUB_API) GITHUB_API=${v%/} ;; # for tests
    *) fail "unknown setting in the config file, line $n" ;;
  esac
done < "$cfg"
[ -n "$APP_ID" ] && [ -n "$INSTALLATION_ID" ] && [ -n "$TENANT_ID" ] && [ -n "$CLIENT_ID" ] &&
  [ -n "$CERT_FILE" ] && [ -n "$CERT_KEY_FILE" ] && [ -n "$VAULT_URL" ] && [ -n "$KEY_NAME" ] ||
  fail "the config file needs APP_ID, INSTALLATION_ID, TENANT_ID, CLIENT_ID, CERT_FILE, CERT_KEY_FILE, VAULT_URL and KEY_NAME"
case $APP_ID$INSTALLATION_ID in *[!0-9]*) fail "APP_ID and INSTALLATION_ID must be numbers" ;; esac
case $TENANT_ID$CLIENT_ID$KEY_NAME$KEY_VERSION in *[!A-Za-z0-9.-]*) fail "TENANT_ID, CLIENT_ID, KEY_NAME and KEY_VERSION may hold only letters, digits, dot and dash" ;; esac
# These become parts of a URL's path, where dots alone would climb it.
for v in "$APP_ID" "$INSTALLATION_ID" "$TENANT_ID" "$CLIENT_ID" "$KEY_NAME" "$KEY_VERSION"; do
  case $v in . | *..* | -*) fail "an ID, KEY_NAME or KEY_VERSION starts with a dash, holds two dots in a row or is a single dot" ;; esac
done
for u in "$LOGIN_URL" "$VAULT_URL" "$GITHUB_API"; do
  case $u in
    *[!A-Za-z0-9.:/-]*) fail "a URL in the config file has a character that is not allowed" ;;
    https://* | http://127.0.0.1:*) ;;
    *) fail "URLs must be https://" ;;
  esac
done
case $CERT_FILE in /*) ;; *) fail "CERT_FILE must be an absolute path" ;; esac
case $CERT_KEY_FILE in /*) ;; *) fail "CERT_KEY_FILE must be an absolute path" ;; esac
[ -f "$CERT_FILE" ] || fail "CERT_FILE not found"
[ -f "$CERT_KEY_FILE" ] || fail "CERT_KEY_FILE not found"
[ -r "$CERT_FILE" ] || fail "cannot read CERT_FILE as the account that runs this"
[ -r "$CERT_KEY_FILE" ] || fail "cannot read CERT_KEY_FILE as the account that runs this"
m=$(mode "$CERT_KEY_FILE") || m=''
case $m in '' | *[!0-7]*) fail "cannot read the permissions of the key file (CERT_KEY_FILE)" ;; esac
[ "$m" = 600 ] || [ "$m" = 400 ] || fail "CERT_KEY_FILE must be mode 0600 (it is $m)"

b64url() { openssl base64 -A | tr '+/' '-_' | tr -d '='; }
# field NAME: the string value of "NAME" in the JSON on stdin. The values read
# here (tokens, a signature, a time) hold no quote or backslash.
field() { tr -d '\r\n' | sed -n 's/.*"'"$1"'"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p'; }
# call: curl that reads its secret part as a config on stdin. -q: no ~/.curlrc,
# which could turn on a trace file.
call() { curl -q -sS --fail --max-time 8 --config - "$@"; }

# A pipe's status is its last command's, so the thumbprint, the signatures and
# the digest are checked for being there before they are used. An empty header
# or claims part is not: the service it goes to refuses it.
now=$(date +%s)

# 1. Sign in to Azure: a 5-minute assertion signed with the certificate's key
# (PS256, named by the certificate's SHA-256 thumbprint).
der=$(openssl x509 -in "$CERT_FILE" -outform DER 2> /dev/null | openssl base64 -A) || der=''
[ -n "$der" ] || fail "CERT_FILE is not a certificate"
thumb=$(printf '%s' "$der" | openssl base64 -d -A | openssl dgst -sha256 -binary | b64url)
[ -n "$thumb" ] || fail "openssl gave no thumbprint of the certificate"
jti=$(openssl rand -hex 16) || jti=''
[ -n "$jti" ] || fail "openssl gave no random number"
token_url="$LOGIN_URL/$TENANT_ID/oauth2/v2.0/token"
ahead=$(printf '{"alg":"PS256","typ":"JWT","x5t#S256":"%s"}' "$thumb" | b64url)
aclaims=$(printf '{"aud":"%s","iss":"%s","sub":"%s","jti":"%s","nbf":%d,"exp":%d}' \
  "$token_url" "$CLIENT_ID" "$CLIENT_ID" "$jti" $((now - 60)) $((now + 300)) | b64url)
asig=$(printf '%s.%s' "$ahead" "$aclaims" |
  openssl dgst -sha256 -sigopt rsa_padding_mode:pss -sigopt rsa_pss_saltlen:32 -sign "$CERT_KEY_FILE" 2> /dev/null |
  openssl base64 -A | tr '+/' '-_' | tr -d '=') || asig=''
[ -n "$asig" ] || fail "CERT_KEY_FILE is not a private key that can sign"
login=$(printf 'data = "client_assertion=%s.%s.%s"\n' "$ahead" "$aclaims" "$asig" |
  call -X POST "$token_url" \
    --data "grant_type=client_credentials" \
    --data "client_id=$CLIENT_ID" \
    --data "scope=https%3A%2F%2Fvault.azure.net%2F.default" \
    --data "client_assertion_type=urn%3Aietf%3Aparams%3Aoauth%3Aclient-assertion-type%3Ajwt-bearer") ||
  fail "the sign-in to Azure failed (tenant, client id, or the certificate is not the principal's or has expired)"
access=$(printf '%s' "$login" | field access_token)
[ -n "$access" ] || fail "Azure gave no access token"
case $access in *[!A-Za-z0-9._-]*) fail "Azure's access token has an unexpected character" ;; esac

# 2. The App's JWT, signed by the vault. Key Vault signs a digest, not the text.
head=$(printf '{"alg":"RS256","typ":"JWT"}' | b64url)
claims=$(printf '{"iat":%d,"exp":%d,"iss":"%s"}' $((now - 60)) $((now + 540)) "$APP_ID" | b64url)
digest=$(printf '%s.%s' "$head" "$claims" | openssl dgst -sha256 -binary | b64url)
[ -n "$digest" ] || fail "openssl gave no digest to sign"
signed=$(printf 'header = "Authorization: Bearer %s"\n' "$access" |
  call -X POST "$VAULT_URL/keys/$KEY_NAME${KEY_VERSION:+/$KEY_VERSION}/sign?api-version=7.4" \
    -H 'Content-Type: application/json' \
    --data "{\"alg\":\"RS256\",\"value\":\"$digest\"}") ||
  fail "the key vault refused to sign (vault URL, key name, or the principal's right to sign)"
sig=$(printf '%s' "$signed" | field value)
[ -n "$sig" ] || fail "the key vault gave no signature"
case $sig in *[!A-Za-z0-9_-]*) fail "the key vault's signature has an unexpected character" ;; esac

# 3. The installation token.
answer=$(printf 'header = "Authorization: Bearer %s.%s.%s"\n' "$head" "$claims" "$sig" |
  call -X POST "$GITHUB_API/app/installations/$INSTALLATION_ID/access_tokens" \
    -H 'Accept: application/vnd.github+json' -H 'X-GitHub-Api-Version: 2022-11-28') ||
  fail "GitHub refused (App id, installation id, or the key in the vault is not this App's)"
token=$(printf '%s' "$answer" | field token)
expires=$(printf '%s' "$answer" | field expires_at)
[ -n "$token" ] && [ -n "$expires" ] || fail "GitHub's answer had no token"
case $token in ghs_*) ;; *) fail "GitHub's token is not an installation token" ;; esac
case $token$expires in *[!A-Za-z0-9_:.+-]*) fail "GitHub's answer has an unexpected character" ;; esac
printf '{"token":"%s","expires_at":"%s"}\n' "$token" "$expires"
