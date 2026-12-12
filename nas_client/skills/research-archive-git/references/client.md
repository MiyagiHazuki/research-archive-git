# Connect a client or rotate a device token

Run `rag` as the device user. Use Linux or WSL2 with a Linux filesystem, Bash, OpenSSH, curl and Python 3. Use the same terminal for the blocks below. Substitute the approved values. Never request secrets in chat or place them in arguments, environment variables, traces, commits or model output.

## Reuse or install

If `rag` is installed, run `rag --json config show`, then `rag config validate`, `rag capabilities`, `rag quota` and `rag repo list`. If PATH is incomplete use `"$HOME/.local/bin/rag"`. Reuse a working connection to the intended server. The display command shows saved pairing notes without reading credentials; server responses decide access. For an ordinary transfer skip all provisioning. If the daemon is missing, first follow `rag skill server` or the server guide in this skill.

For a new client, build from a trusted checkout of `https://github.com/MiyagiHazuki/research-archive-git` with Go 1.23+, GCC and CGO. Keep both Go modules side by side. From the repository root:

```bash
set -euo pipefail
mkdir -p "$HOME/.local/bin"
test ! -e "$HOME/.local/bin/rag" && test ! -L "$HOME/.local/bin/rag" || exit 1
CGO_ENABLED=1 go -C nas_client build -mod=readonly -o "$HOME/.local/bin/rag" ./cmd/rag
export PATH="$HOME/.local/bin:$PATH"
rag --help
```

Keep the configuration and state outside the folders to upload. If a state directory ancestor allows group writes, set `XDG_STATE_HOME` to a private directory such as `"$HOME/.rag-state"` for **every** invocation, including later sessions. Do this before binding a workspace; changing it hides existing transfer journals.

New profiles live in `~/.rag_nas` (0700). Keep `config.toml`, `nas.token` and `nas.pem` private (0600). The account is the NAS username, independent of the SSH login. `--config FILE` takes precedence. A custom `XDG_CONFIG_HOME` other than `~/.config` selects its own `rag/config.toml`. When `~/.rag_nas` is absent the old `~/.config/rag/config.toml` still works. Reuse a legacy profile rather than shadowing it with another account.

For large datasets, optionally put `timeout = "2h"` at the top of the client TOML, before any section. Keep this preference on token rotation. Use `--timeout 3h` for a single command instead of editing the file when possible.

## Account and trust

1. Confirm the server host and client independently. Obtain the HTTPS origin, **without** `/api/v1`, and the trusted public certificate or CA from the administrator. Compare `openssl x509 -in server.pem -noout -fingerprint -sha256` on both ends over a trusted channel. Never fetch a certificate blindly from an unauthenticated endpoint. The private key stays on the server.
2. On the server, an authorized `rag-admin` operator checks `ragctl user list` and `ragctl user inspect alice` for an existing account. Only create a missing, requested account: `ragctl user create alice --quota 10GiB` (use the agreed quota). Use `ragctl token list alice` to identify existing device IDs. Never guess an old ID from the list order.
3. Use an already verified SSH alias with access to that server's admin socket. Check `ssh -T nas-admin ragctl status` first. If only an approved sudo group context works, use `sudo -n -g rag-admin /usr/local/bin/ragctl` in the remote command below. If interactive elevation is required, use the secure handoff at the end of this page. Retrieve **only** the public file using e.g. `scp nas-admin:/etc/ragd/certs/server.pem ./nas-public.pem` to a new path and verify it before use.
4. The example grants read/write for 30 days. For downloads only use `repo:read`; add `profile:language` only when requested. For rotation preserve the intended permissions. Never run `token issue` by itself in a captured terminal: even its JSON includes the secret.

## Configure or replace the secret

This recipe supports a fresh configuration or **only** a rotation of the exact `nas` profile it created. Set `MODE=rotate` to replace that device token. The test connection uses a private staging directory. The public ID and expiry are safe to record for later revocation. Use a trusted network and run the following on the client; edit the example values first.

```bash
MODE=new
ADMIN=nas-admin
ACCOUNT=alice
ORIGIN=https://192.0.2.10:8443
CERT=/secure/path/server.pem
SCOPES=repo:read,repo:write
```

```bash
(
  set -euo pipefail
  set +x
  umask 077
  [[ $ACCOUNT =~ ^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$ ]]
  [[ $SCOPES =~ ^repo:read(,repo:write)?(,profile:language)?$ ]]
  [[ $ORIGIN =~ ^https://[a-zA-Z0-9.-]+(:[0-9]+)?$ ]]
  base=$HOME
  cfg="$HOME/.rag_nas"
  if [[ -n ${XDG_CONFIG_HOME:-} && $XDG_CONFIG_HOME != "$HOME/.config" ]]; then
    base=$XDG_CONFIG_HOME
    cfg="$base/rag"
  elif [[ $MODE = new ]]; then
    [[ ! -e $HOME/.config/rag/config.toml && ! -L $HOME/.config/rag/config.toml ]]
  fi
  [[ $base = /* ]]
  mkdir -p "$base"
  tmp=$(mktemp -d "$base/.rag-pair.XXXXXXXX")
  trap 'rm -rf -- "$tmp"' EXIT
  cp -- "$CERT" "$tmp/nas.pem"
  printf '%s\n' 'default_remote = "nas"' '[remotes.nas]' "url = \"$ORIGIN\"" \
    "account = \"$ACCOUNT\"" "scopes = \"$SCOPES\"" \
    'token_file = "nas.token"' 'ca_file = "nas.pem"' > "$tmp/config.toml"
  case $MODE in
    new) [[ ! -e $cfg && ! -L $cfg ]] ;;
    rotate)
      [[ -d $cfg && -O $cfg && ! -L $cfg && -f $cfg/nas.token && ! -L $cfg/nas.token ]]
      [[ $(stat -c %a "$cfg") = 700 && -O $cfg/nas.token ]]
      [[ $(stat -c %a:%h "$cfg/nas.token") = 600:1 ]]
      [[ -f $cfg/config.toml && ! -L $cfg/config.toml && -O $cfg/config.toml ]]
      rag --config "$cfg/config.toml" --json config show >/dev/null
      grep -Ev '^(expires_at|language|timeout) = ' "$cfg/config.toml" > "$tmp/current.toml"
      cmp -s "$tmp/config.toml" "$tmp/current.toml"
      grep -v '^expires_at = ' "$cfg/config.toml" > "$tmp/config.toml"
      cmp -s "$tmp/nas.pem" "$cfg/nas.pem"
      cp -- "$cfg/nas.token" "$tmp/previous"
      ;;
    *) exit 2 ;;
  esac
  code=$(curl -sS --noproxy '*' --max-time 10 --cacert "$tmp/nas.pem" \
    -o /dev/null -w '%{http_code}' "$ORIGIN/api/v1/capabilities")
  [[ $code = 401 ]]
  ssh -T -o BatchMode=yes -o StrictHostKeyChecking=yes -- "$ADMIN" \
    "ragctl --json token issue $ACCOUNT --scope $SCOPES --expires 720h" |
    python3 -c 'import json,sys
reply = json.load(sys.stdin)
if not reply["ok"]: sys.exit("token issue failed")
d = reply["data"]
print("Device ID:", d["id"], "expires:", d["expires_at"], file=sys.stderr)
with open(sys.argv[1], "a") as cfg:
    cfg.write("expires_at = " + json.dumps(d["expires_at"]) + "\n")
print(d["token"])' "$tmp/config.toml" > "$tmp/nas.token"
  check() {
    rag --config "$1" config validate &&
    rag --config "$1" --json capabilities | python3 -c 'import json,sys; sys.exit(0 if json.load(sys.stdin)["data"]["transfers_enabled"] else 1)' &&
    rag --config "$1" quota && rag --config "$1" repo list
  }
  check "$tmp/config.toml"
  if [[ $MODE = new ]]; then
    mv -nT -- "$tmp" "$cfg"
    [[ ! -d $tmp ]]
  else
    mv -T -- "$tmp/nas.token" "$cfg/nas.token"
    if ! check "$cfg/config.toml" || ! mv -T -- "$tmp/config.toml" "$cfg/config.toml"; then
      mv -T -- "$tmp/previous" "$cfg/nas.token"
      exit 1
    fi
  fi
)
```

Run `rag --json config show`, `rag capabilities`, `rag quota` and `rag repo list` again without the temporary path. The CLI should report the issued account, scopes and expiry. If pairing manually, omit any metadata the administrator has not confirmed. For a new connection run the round trip in `rag skill` if authorized. Record the new **public** token ID and expiry with the device name. Restart any approved long-running consumer that cached the old token. Only after verifying the replacement and confirming which device owns the old ID, run `ragctl token revoke "$OLD_ID"` on the server and recheck `ragctl token list alice`. On failure keep the working token and revoke only a newly issued, unused ID.

## Other configurations

- **Existing custom settings:** preserve other profiles. Use `rag --remote NAME …` with the correct profile. Validate a staged candidate with the same URL and trusted CA, then atomically replace only its private token file on the same filesystem. Do not replace the whole TOML. Update or remove stale `account`, `scopes` (comma-separated string) and `expires_at` (quoted RFC 3339 timestamp) when changing credentials. Skip issuance if a device secret was supplied securely.
- **No SSH admin access:** have an authorized operator deliver the secret through a secure channel. Replace the entire SSH-to-Python pipeline above with `read -rsp 'Token: ' secret; printf '%s\n' "$secret" > "$tmp/nas.token"; unset secret` in an interactive Bash terminal. Do not paste a token into the agent. The token file must be owned by the device user, mode `0600`, with no symlinks or hard links.
- **Connection failed:** check route, listener, allowed source network, clock and certificate SAN. A `401` before sending a token is expected. After pairing, check expiry/revocation on `401`, scopes on `403`, and the server volume on `transfers_disabled`. Never disable TLS verification.
