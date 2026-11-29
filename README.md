# garmin-openwa-relay

Relay Garmin Messenger (inReach) messages to WhatsApp and back, through an
[OpenWA](https://github.com/rmyndharis/OpenWA) gateway.

This is a fork of [palchrb/garmin-messenger-relay](https://github.com/palchrb/garmin-messenger-relay)
(MIT). The Garmin side (the Hermes client in `internal/hermes`, SMS login, SignalR, media)
comes from upstream. The email side (SMTP/IMAP) is replaced with WhatsApp. It is not
affiliated with Garmin or WhatsApp. Use it at your own risk, and test it before you
rely on it: satellite messages can be expensive.

```
Garmin inReach ──SignalR──▶ garmin-openwa-relay ──REST─────▶ OpenWA ──▶ WhatsApp chat
               ◀──REST────                       ◀──webhook──
```

## How routing works

Each **mapping** pairs one Garmin sender with one WhatsApp chat:

| Direction | What happens |
|---|---|
| Garmin → WhatsApp | A message from `mappings[].garmin` is posted in `mappings[].whatsapp`. |
| WhatsApp → Garmin | Any message in a mapped chat is sent to that chat's Garmin user. In a group chat it gets a `Name: ` prefix. |
| Unmapped Garmin sender | The message goes to `fallback.whatsapp` (if set), labelled with the sender. Replies there must **quote** the forwarded message. |
| Unmapped WhatsApp chat | Ignored silently. Only chats you configure can send to Garmin. |

If several mappings share a WhatsApp chat, messages from Garmin are labelled with
each sender's name, and replies must quote a message so the relay knows who they
are for. Quoting a message always routes the reply to its original Garmin sender,
but only from the chat that message was posted in.

**Use a dedicated WhatsApp session for the relay.** The relay ignores messages that the
session's own account sends (`fromMe`), because otherwise it would forward its
own messages back. People talk to the Garmin user by messaging that number, or
in a group that number belongs to. Which OpenWA session is used is set by
`openwa.session` (its name or UUID).

### What gets relayed

| | Garmin → WhatsApp | WhatsApp → Garmin |
|---|---|---|
| Text | ✅ | ✅ |
| Photo | AVIF → JPEG, sent with the text as its caption | JPEG/PNG/… → AVIF (max 1920 px) |
| Voice | Ogg Opus → voice note | voice note / audio → Ogg Opus, 16 kbps mono, **cut at 30 s** |
| Location | 📍 coordinates, altitude and a Google Maps link. MapShare/LiveTrack links too. | 📍 coordinates as text |
| Video, documents, stickers | — | The caption is relayed if there is one, and the chat gets a "not supported" notice |
| Reactions | skipped | skipped |

Messages that fail to reach Garmin get a ⚠️ notice in the WhatsApp chat. After a
Garmin message has been posted to WhatsApp, the relay marks it as delivered in
Garmin.

## Install

Each [release](https://github.com/claesmathias/garmin-openwa-relay/releases) publishes:

- a multi-arch Docker image (linux/amd64, linux/arm64):
  `ghcr.io/claesmathias/garmin-openwa-relay:<version>`, also tagged `latest`, `<major>.<minor>`
  and `<major>`;
- standalone binaries for Linux (amd64, arm64), macOS (amd64, arm64) and Windows (amd64).
  These need ffmpeg with an AV1 encoder on the `PATH` (see [Build from source](#build-from-source)).

## Setup with Docker Compose

You only need [docker-compose.example.yml](docker-compose.example.yml) from this repo. It runs
OpenWA and the published relay image side by side.

```bash
mkdir garmin-openwa-relay && cd garmin-openwa-relay
curl -fsSLo docker-compose.yml \
  https://raw.githubusercontent.com/claesmathias/garmin-openwa-relay/main/docker-compose.example.yml

# 1. Start OpenWA and open the dashboard at http://127.0.0.1:2785. On its first start
#    OpenWA logs an API key (docker compose logs openwa). Create a session there and pair
#    it with the relay's WhatsApp number. You can create a separate key with the operator role.
docker compose up -d openwa

# 2. Configure the relay.
mkdir -p relay-data
docker compose run --rm relay init     # writes relay-data/config.yaml
#    Edit it: garmin.phone, openwa.api_key, openwa.session, openwa.webhook.secret
#    (openssl rand -hex 24), and the mappings.

# 3. Log in to Garmin (one time; an SMS code is sent to garmin.phone).
docker compose run --rm relay login

# 4. Check, test, run.
docker compose run --rm relay status
docker compose run --rm relay test-whatsapp
docker compose up -d relay
docker compose logs -f relay
```

`relay-data/` holds the config and the Garmin session. `openwa-data/` holds the WhatsApp
pairing. Both are secrets, so keep them out of version control (this repo's `.gitignore`
already excludes them, as well as `docker-compose.yml` and `config.yaml`).

To build the relay from a checkout instead of pulling the image, clone the repo, copy
the example compose file, and swap `image:` for `build: .` in the `relay` service.

To update: `docker compose pull && docker compose up -d`.

### Health checks

`docker compose ps` shows each service's health:

- **openwa** is healthy when `GET /api/health/ready` succeeds (its API and database are up).
  It says nothing about whether the WhatsApp session is paired; `relay status` shows that.
- **relay** waits for OpenWA to be healthy before it starts. It serves `GET /healthz` on the
  webhook listener (`openwa.webhook.listen`), which returns JSON such as
  `{"status":"ok","garmin":"connected"}`. It answers `503` (`"status":"unhealthy"`) once the
  Garmin connection has been down for 5 minutes. While it reconnects within that window it
  reports `"degraded"` with `200`. The image's `HEALTHCHECK` runs `garmin-openwa-relay healthcheck`,
  which queries that endpoint on loopback, so it works without publishing a port.

Docker Compose does not restart unhealthy containers by itself. The status is there for
`docker compose ps`, monitoring, or a tool such as autoheal.

### Using an existing OpenWA

If OpenWA already runs elsewhere (another compose project), drop the `openwa` service:

- Put the relay on a Docker network OpenWA can reach, and set `openwa.url` to OpenWA's address
  (e.g. `http://openwa:2785`).
- Set `openwa.webhook.url` to an address *OpenWA* can reach the relay on, e.g.
  `http://garmin-openwa-relay:8090/webhooks/openwa`.
- OpenWA's SSRF guard rejects webhooks to private hosts. Add the relay's host name to
  `SSRF_ALLOWED_HOSTS` on the OpenWA container (comma-separated, e.g. `n8n,garmin-openwa-relay`)
  and restart OpenWA.

### How incoming messages arrive

On start the relay listens on `openwa.webhook.listen` and, with `openwa.webhook.register: true`,
creates (or updates) a webhook for `openwa.webhook.url` in the chosen session:

- events: `message.received` only;
- signed with `openwa.webhook.secret`; the relay rejects deliveries whose `X-OpenWA-Signature`
  does not match;
- filtered by OpenWA to the mapped chats and the fallback chat, so other chats are never sent
  to the relay at all;
- `retryCount: 5`. When the relay's queue is full it answers `503`, and OpenWA retries.

Other webhooks on the session (for example n8n) are left alone. With `register: false`, create
the webhook yourself in the dashboard with the same URL, secret and event.

### Finding chat IDs

- **Person:** country code + number, no `+`, then `@c.us` (for example `4791234567@c.us`).
- **Group:** `<digits>@g.us` or `<digits>-<digits>@g.us`. To find it, post in the group and
  look it up in the OpenWA dashboard, or `GET /api/sessions/<id>/groups`. Messages from
  chats that aren't configured never reach the relay, because the webhook is filtered.

The `garmin:` value must match the sender address exactly as Garmin reports it. That is
an E.164 phone number for Garmin Messenger app users. inReach devices may show up
differently. Run with `log.level: debug`, have the sender send a message, and copy
the logged `from` value.

## Configuration

See [config.example.yaml](config.example.yaml). The main sections are:

```yaml
garmin:   { phone: "+4712345678", session_dir: "./sessions" }   # in Docker: /data/sessions
openwa:
  url: "http://openwa:2785"
  api_key: "..."                 # operator role
  session: "my-session"          # name or UUID
  max_media_mb: 5
  webhook: { listen: ":8090", path: "/webhooks/openwa",
             url: "http://relay:8090/webhooks/openwa", secret: "...", register: true }
mappings:
  - { name: "Dad (inReach)", garmin: "+4798765432", whatsapp: "4791234567@c.us" }
fallback: { whatsapp: "" }          # optional catch-all chat
forwarding: { forward_text: true, forward_media: true, forward_location: true,
              reply_window_days: 7, prefix_sender_name: true }
alerts:   { whatsapp: "4791234567@c.us", cooldown_minutes: 30 }   # optional
```

## Commands

| Command | Description |
|---|---|
| `init` | Write an example `config.yaml` |
| `login` | Authenticate with Garmin Messenger by SMS code (one time) |
| `logout` | Remove the saved Garmin session |
| `run` | Start the relay (the default) |
| `status` | Check the config, the Garmin session, the OpenWA session and webhook, and list the mappings |
| `test-whatsapp [-to <chatId>]` | Send a test message to every mapped chat |
| `healthcheck [-url <url>]` | Exit 0 if the running relay reports healthy (used by the Docker healthcheck) |
| `version` | Print version information |

Every command accepts `-config <path>` (the default is `config.yaml`; in Docker it is `/data/config.yaml`).

## OpenWA integration details

- Sending uses `POST /api/sessions/{id}/messages/send-text`, `send-image` and `send-audio`
  (`ptt: true` for voice notes), with media as base64 and the `X-API-Key` header.
- Media in incoming messages is inlined in the webhook up to OpenWA's
  `WEBHOOK_MEDIA_INLINE_MAX_BYTES` (1 MiB by default). Larger files are fetched from
  `GET /api/sessions/{id}/messages/{chatId}/{messageId}/media`, capped at `max_media_mb`.
- Quoted replies are matched on the quoted message ID. Baileys sessions use the bare stanza ID;
  whatsapp-web.js IDs (`true_<chat>_<stanza>`) are reduced to the stanza.
- The session's readiness comes from `GET /api/sessions/{id}` (`status: ready`).

Limitations:
- WhatsApp messages that OpenWA could not deliver after its retries are not forwarded. Check the
  dashboard's webhook delivery failures and redrive them.
- Garmin messages missed during a SignalR outage are not fetched afterwards (the same as upstream).

## Tests

```bash
go test ./...                                   # unit tests, no network
```

Live tests run against real services and are behind the `live` build tag. Each one skips
unless its environment variables are set.

```bash
# OpenWA: session lookup and readiness, webhook listing (read-only).
OPENWA_LIVE_URL=http://127.0.0.1:2785 OPENWA_LIVE_API_KEY=... OPENWA_LIVE_SESSION=my-session \
  go test -tags live -run 'Live(Session|ListWebhooks|Send|Webhook)' -v ./internal/relay/
#   add OPENWA_LIVE_CHAT=<chatId> to also send a text, an image and a voice note to that chat;
#   add OPENWA_LIVE_WEBHOOK_LISTEN=:8099 OPENWA_LIVE_WEBHOOK_URL=http://<this host>:8099/ to
#   register a temporary webhook and wait for you to send a message in the chat.

# Garmin: log in with a saved session (from `login`), read one conversation, connect SignalR.
GARMIN_LIVE_SESSION_DIR=./relay-data/sessions go test -tags live -run LiveGarmin -v ./internal/relay/
```

## Build from source

Requires Go 1.27+. ffmpeg with an AV1 encoder (`libaom-av1` or `libsvtav1`) is needed at runtime.

```bash
go build -o garmin-openwa-relay ./cmd/garmin-openwa-relay
go test ./...
```

## License

MIT. See [LICENSE](LICENSE). Upstream copyright is retained.
