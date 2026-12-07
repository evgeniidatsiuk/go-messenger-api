# Deploying to Hetzner (staging)

Runs next to easy_crm_backend on the same Hetzner server, the same way: GitHub
Actions over SSH, nginx and certbot in front, no Docker. The difference: Go
compiles to one static binary, so CI builds it and the server needs no Go,
and it runs as a systemd user service (restart on crash, logs in journald)
instead of PM2.

| | |
|---|---|
| URL | `https://msg-staging.saguaro.com.ua` (pick another name if you like) |
| Port | `127.0.0.1:8090` (easy_crm uses 3001/3002 and staging 8080) |
| Directory | `~/go-messenger-api` of the deploy user (`appuser`) |
| Deploy | "Run workflow" on Deploy Staging; every push to `main` once the `push` trigger is uncommented |
| Logs | `journalctl --user -u go-messenger-api -f` |

```
~/go-messenger-api/
  .env              settings (0600)
  accounts.json     accounts and their API tokens (0600)
  data/             sessions: Telegram auth keys, WhatsApp device keys (0700)
  releases/<sha>/   the last 5 builds
  current -> releases/<sha>
```

`data/` and `accounts.json` grant full access to the messenger accounts.
They never leave the server and are not in git; back `data/` up, or be ready
to scan the QR codes again.

## One-time setup

### 1. DNS

An `A` record `msg-staging.saguaro.com.ua` → the server's IP.

### 2. Directory and settings (as `appuser`)

```bash
mkdir -p ~/go-messenger-api/{releases,data} && chmod 700 ~/go-messenger-api ~/go-messenger-api/data
cd ~/go-messenger-api

cat > .env <<'ENV'
ADDR=127.0.0.1:8090
GIN_MODE=release
ACCOUNTS_FILE=accounts.json
DATA_DIR=data
PUBLIC_URL=https://msg-staging.saguaro.com.ua
ADMIN_TOKEN=<openssl rand -hex 32>
TELEGRAM_APP_ID=<from my.telegram.org>
TELEGRAM_APP_HASH=<from my.telegram.org>
ENV
chmod 600 .env
```

`accounts.json`, one entry per store and messenger (see `accounts.example.json`).
Each `api_token` is what that store's integration in the CRM holds as its
Telegram / WhatsApp API key. easy_crm staging runs on the same server, so
webhooks can go to it directly:

```json
{
  "accounts": [
    { "id": "store-a-telegram", "messenger": "telegram", "api_token": "<openssl rand -hex 32>",
      "echat_webhook_url": "http://127.0.0.1:8080/webhooks/telegram" },
    { "id": "store-b-telegram", "messenger": "telegram", "api_token": "<openssl rand -hex 32>",
      "echat_webhook_url": "http://127.0.0.1:8080/webhooks/telegram" }
  ]
}
```

```bash
chmod 600 accounts.json
```

> **Use test numbers on staging.** A number linked here is still linked to
> e-chat, so its messages would reach both production (through e-chat) and
> staging. WhatsApp allows 4 linked devices per number.

### 3. Service

```bash
# as root, once: let appuser's services run without a login session
loginctl enable-linger appuser

# as appuser
mkdir -p ~/.config/systemd/user
curl -fsSL https://raw.githubusercontent.com/evgeniidatsiuk/go-messenger-api/main/devops/go-messenger-api.service \
  -o ~/.config/systemd/user/go-messenger-api.service
systemctl --user daemon-reload
systemctl --user enable go-messenger-api   # started by the first deploy
```

### 4. nginx and HTTPS (as root)

```bash
curl -fsSL https://raw.githubusercontent.com/evgeniidatsiuk/go-messenger-api/main/devops/nginx.conf \
  -o /etc/nginx/sites-available/go-messenger-api
ln -s /etc/nginx/sites-available/go-messenger-api /etc/nginx/sites-enabled/
nginx -t && systemctl reload nginx
certbot --nginx -d msg-staging.saguaro.com.ua
```

### 5. GitHub

In the go-messenger-api repository → Settings → Secrets and variables → Actions:

secrets `SSH_PRIVATE_KEY`, `SSH_HOST`, `SSH_USER`: the same values as
easy_crm_backend's (`SSH_USER` = `appuser`).

Then Actions → Deploy Staging → Run workflow. Once that works, uncomment the
`push` trigger in `.github/workflows/deploy-staging.yml` so every push to
`main` deploys. It builds, uploads, restarts,
and waits for `/health` to report the new version; if it does not, the
previous build is restored.

### 6. Link the accounts

For each account open `https://msg-staging.saguaro.com.ua/telegram/login?token=<its api_token>`
(or `/whatsapp/login?…`) and scan the code with that number's phone. Check:

```bash
curl -s -H "Authorization: Bearer $ADMIN_TOKEN" https://msg-staging.saguaro.com.ua/accounts
```

### 7. Point easy_crm staging at it

In easy_crm staging's `.env` (issues #682 / #683):

```
E_CHAT_TELEGRAM_BASE_URL=https://msg-staging.saguaro.com.ua/echat/telegram/api
E_CHAT_WHATSAPP_BASE_URL=https://msg-staging.saguaro.com.ua/echat/whatsapp/v1
```

and set each store's Telegram / WhatsApp API key to its account's `api_token`.

## Changing accounts

Edit `accounts.json`, then `systemctl --user restart go-messenger-api`.
A restart forgets webhook subscriptions made through the API (those in
`accounts.json` are restored) and the CRM-ID → message-ID links, so edits
and deletes of messages sent before it answer `Message not found`.
