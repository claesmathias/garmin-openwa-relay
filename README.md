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

Everything can be set up and run from a **web admin page**: a form for every setting
(OpenWA, webhook, mappings and routes, custom headers, alerts), the Garmin SMS login, live
status of both connections, start and stop controls, test messages and the logs. It is
optional; see [Admin page](#admin-page) and [Setup from the web page](#setup-from-the-web-page).
The command line (`init`, `login`, `status`, …) does the same without it.

## How routing works

Each **mapping** pairs one Garmin sender with one WhatsApp chat:

| Direction | What happens |
|---|---|
| Garmin → WhatsApp | A message from `mappings[].garmin` (a phone number or e-mail address) is posted in `mappings[].whatsapp`. |
| WhatsApp → Garmin | Any message in a mapped chat is sent to that chat's Garmin user. In a group chat it gets a `Name: ` prefix. |
| Unmapped Garmin sender | The message goes to `fallback.whatsapp` (if set), labelled with the sender. Replies there must **quote** the forwarded message. |
| Unmapped WhatsApp chat | Ignored silently. Only chats you configure can send to Garmin. |

### Routing by recipient

**Routes** pick the WhatsApp chats by who *else* a Garmin message was sent to. Give the
relay its own Garmin account, then from the inReach send to the relay's number and to, say,
`mom@example.com`:

```yaml
routes:
  - name: "Mom"
    garmin: ["mom@example.com", "+4791111111"]       # recipient addresses
    whatsapp: ["+47 911 11 111", "120363...@g.us"]   # one or more chats or numbers
```

| Direction | What happens |
|---|---|
| Garmin → WhatsApp | The relay reads the message's recipients (its conversation members, minus the sender and the relay). For every route with a matching address, the message is posted in each of the route's chats, labelled with the sender (the sender's mapping name, or its address). A chat shared by several matching routes gets it once. Mom still gets the e-mail from Garmin. |
| WhatsApp → Garmin | A message in a route chat goes back to the Garmin sender: the sender of the quoted message, or else whoever last wrote into that chat from Garmin (within `reply_window_days`). It is prefixed with the WhatsApp sender's name. |
| No route matches | E.g. a message sent to the relay only: the mappings and the fallback apply as above. |

Add the relay's number as a recipient of your inReach check-in preset (together with the
people it is meant for) to get check-ins into WhatsApp. WhatsApp entries may be phone numbers;
they become `<digits>@c.us`. If someone's replies never arrive, OpenWA may know their chat by a
`…@lid` ID: use the chat ID OpenWA shows for them instead.

### Shared chats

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
| Satellite | Messages sent over satellite (not over the internet) start with 🛰️ (`forwarding.mark_satellite`) | — |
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
#    OpenWA creates an admin API key and saves it in openwa-data/.api-key: log in with it.
#    Create a session and pair it with the relay's WhatsApp number, and create an API key
#    with the operator role for the relay.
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

### Setup from the web page

Instead of editing `config.yaml` and running `login` (steps 2 to 4), you can do both in the
browser:

1. Run `docker compose run --rm relay init`, and in `relay-data/config.yaml` uncomment the
   `admin:` section: set `listen: ":8091"` and a `password` (8+ characters).
2. In `docker-compose.yml`, uncomment the relay's `ports:` lines (`127.0.0.1:8091:8091`).
3. `docker compose up -d relay` and open http://127.0.0.1:8091 (any user name, your password).
4. On *Config*, fill in the Garmin phone number, the OpenWA API key and session, the webhook
   secret and your mappings, and save. On *Garmin login*, request the SMS code and enter it.
   The relay restarts and the *Status* tab shows both connections.

With the page on, the relay keeps running when the config is incomplete or the Garmin session
is missing, so you can finish the setup there.

`relay-data/` holds the config and the Garmin session. `openwa-data/` holds the WhatsApp
pairing. Both are secrets, so keep them out of version control (this repo's `.gitignore`
already excludes them, as well as `docker-compose.yml` and `config.yaml`).

To build the relay from a checkout instead of pulling the image, clone the repo, copy
the example compose file, and swap `image:` for `build: .` in the `relay` service.

To update: `docker compose pull && docker compose up -d`.

### Security updates

- Every Monday the latest release's image is rebuilt on the current Alpine packages and
  republished under the same tags (`<version>`, `<major>.<minor>`, `<major>`, `latest`), so
  fixes in ffmpeg, OpenSSL and the like arrive without a new release. Pull it as above, or let
  a tool such as Watchtower do it.
- Each published image is scanned with [Trivy](https://trivy.dev); the findings are in the
  repository's *Security → Code scanning* tab, and a fixable critical or high vulnerability
  fails the run.
- [govulncheck](https://go.dev/doc/security/vuln/) checks the Go code on every push and weekly.
- Dependabot proposes updates to Go modules, base images and GitHub Actions every week, and
  security updates as soon as an advisory is published.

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

### Admin page

An optional web page shows and manages the running relay:

- **Status:** the Garmin connection (with the account the saved session belongs to, and a
  warning when that is not `garmin.phone`), the OpenWA session and webhook, messages relayed in
  each direction, the configured chats (with a *Send test* button each) and recent warnings and
  errors. *Clear failed* resets the failed-delivery counters.
- **Controls:** *Stop relay* stops relaying, and *Start relay* starts it again; the page keeps
  running in between. Messages that arrive while it is stopped are not relayed. *Restart relay*
  reconnects both sides and applies a saved config. On the WhatsApp card, *Stop session* and
  *Start session* stop and start the session in OpenWA. Stopping keeps the pairing, so starting
  needs no new QR scan, but it disconnects WhatsApp for every app that uses that session, not
  only the relay. The page never logs the session out.
- **Config:** a form for every setting. Saving checks the config the same way `run` does and
  writes `config.yaml` in place, keeping its comments. Secrets are never shown; leave them
  blank to keep them. Allowed host names are edited as a list: type one and press Enter.
- **Garmin login:** request the SMS code and enter it in the browser instead of running `login`.
- **Logs:** the latest 300 records at info level and above.

It is off unless `admin.listen` is set. With the page on, the relay keeps running when the
Garmin session is missing or the config is invalid, so both can be fixed from the page.

```yaml
admin:
  listen: ":8091"                  # in Docker; "127.0.0.1:8091" on a host
  password: "a-long-password"      # HTTP basic auth, any user name; required unless loopback
```

Behind a proxy that already authenticates (Cloudflare Access, Authelia, oauth2-proxy, …) you
can turn basic auth off. The page then only answers to the host names you list (and to
`localhost`), so another web site cannot reach it through your browser by DNS rebinding:

```yaml
admin:
  listen: ":8091"
  disable_auth: true
  allowed_hosts: ["relay.example.com"]   # the host name you open the page with
```

Only do this when every request really goes through the proxy: anyone who reaches the port
directly can change the config. A 403 names the host it received, which is what to add to
`allowed_hosts` if the proxy passes a different one.

In Docker Compose, publish it on the host's loopback only and open http://127.0.0.1:8091:

```yaml
  relay:
    ports:
      - "127.0.0.1:8091:8091"
```

Without a password the page answers only to `localhost`/`127.0.0.1` and `allowed_hosts`. Changes to
`admin` and `log` take effect when the process restarts (`docker compose restart relay`).
The *Garmin login* tab logs in `garmin.phone` only. To switch accounts, change `garmin.phone`,
save, and log in with the new number: until then the relay refuses to start on the old
account's session.

### Using an existing OpenWA

If OpenWA already runs elsewhere (another compose project), drop the `openwa` service:

- Put the relay on a Docker network OpenWA can reach, and set `openwa.url` to OpenWA's address
  (e.g. `http://openwa:2785`).
- Set `openwa.webhook.url` to an address *OpenWA* can reach the relay on, e.g.
  `http://garmin-openwa-relay:8090/webhooks/openwa`.
- OpenWA's SSRF guard rejects webhooks to private hosts ("Destination address is not
  allowed"). Add the relay's host name or IP address to `SSRF_ALLOWED_HOSTS` on the OpenWA
  container (comma-separated, no scheme or port, e.g. `n8n,garmin-openwa-relay`) and restart
  OpenWA.

### OpenWA behind a proxy or on another host

The relay talks to OpenWA, and OpenWA must be able to reach the relay's webhook, so both
directions need a working address.

- **Headers to OpenWA:** `openwa.headers` adds HTTP headers to every request the relay makes,
  for a proxy in front of OpenWA. For [Cloudflare Access](https://developers.cloudflare.com/cloudflare-one/identity/service-tokens/),
  create a service token, allow it with a *Service Auth* policy on the application, and add
  it as two headers:

  ```yaml
  openwa:
    url: "https://openwa.example.com"
    headers:
      - { name: "CF-Access-Client-Id", value: "....access" }
      - { name: "CF-Access-Client-Secret", value: "..." }
  ```

  Without it the relay gets the proxy's login page and reports `got text/html … instead of
  JSON`. The relay drops these headers and the API key if a redirect leads to another host.
- **Headers to the relay:** `openwa.webhook.headers` are sent by OpenWA with each delivery,
  for a proxy in front of the relay. The relay sets them when it registers the webhook.
- **The webhook address:** `openwa.webhook.url` must be reachable *from OpenWA*. A Docker
  name such as `relay` only works on the same Docker network. Otherwise publish the
  webhook port (or a tunnel) and use that address; a private IP also has to be in OpenWA's
  `SSRF_ALLOWED_HOSTS`.

On the admin page both header lists are under *Config*, with common header names to pick
from. Their values are never shown again after saving.

### How incoming messages arrive

On start the relay listens on `openwa.webhook.listen` and, with `openwa.webhook.register: true`,
creates (or updates) a webhook for `openwa.webhook.url` in the chosen session:

- events: `message.received` only;
- signed with `openwa.webhook.secret`; the relay rejects deliveries whose `X-OpenWA-Signature`
  does not match;
- filtered by OpenWA to the mapped chats, the route chats and the fallback chat, so other chats
  are never sent to the relay at all;
- with the headers in `openwa.webhook.headers`, if any;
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
garmin:   { phone: "+4712345678", email: "", session_dir: "./sessions" }   # in Docker: /data/sessions; email is optional, shown on the admin page
openwa:
  url: "http://openwa:2785"
  api_key: "..."                 # operator role
  session: "my-session"          # name or UUID
  max_media_mb: 5
  headers: []                    # optional, sent on every request to OpenWA
  webhook: { listen: ":8090", path: "/webhooks/openwa",
             url: "http://relay:8090/webhooks/openwa", secret: "...", register: true,
             headers: [] }       # optional, sent by OpenWA with each delivery
mappings:
  - { name: "Dad (inReach)", garmin: "+4798765432", whatsapp: "4791234567@c.us" }
routes:                             # optional, see "Routing by recipient"
  - { name: "Mom", garmin: ["mom@example.com"], whatsapp: ["4791111111@c.us"] }
fallback: { whatsapp: "" }          # optional catch-all chat
forwarding: { forward_text: true, forward_media: true, forward_location: true,
              reply_window_days: 7, prefix_sender_name: true, mark_satellite: true }
alerts:   { whatsapp: "4791234567@c.us", cooldown_minutes: 30 }   # optional
log:      { level: "info", pretty: false }
admin:    { listen: "127.0.0.1:8091", password: "", disable_auth: false, allowed_hosts: [] }   # optional web page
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

The image and voice tests need ffmpeg with an AV1 encoder; without it they are skipped
locally (and fail in CI, where `CI` is set).

Live tests run against real services and are behind the `live` build tag. Each one skips
unless its environment variables are set.

```bash
# OpenWA: session lookup and readiness, webhook listing (read-only).
OPENWA_LIVE_URL=http://127.0.0.1:2785 OPENWA_LIVE_API_KEY=... OPENWA_LIVE_SESSION=my-session \
  go test -tags live -run 'Live(Session|ListWebhooks|Send|Webhook)' -v ./internal/relay/
#   add OPENWA_LIVE_CHAT=<chatId> to also send a text, an image and a voice note to that chat;
#   add OPENWA_LIVE_WEBHOOK_LISTEN=:8099 OPENWA_LIVE_WEBHOOK_URL=http://<this host>:8099/ to
#   register a temporary webhook and wait for you to send a message in the chat.

# Garmin: log in with a saved session (from `login`), connect SignalR, and list the messages
# in conversations updated within GARMIN_LIVE_SINCE (default 168h). Sends and marks nothing.
GARMIN_LIVE_SESSION_DIR=./relay-data/sessions GARMIN_LIVE_PHONE=+4791234567 \
  go test -tags live -run LiveGarmin -v ./internal/relay/
#   GARMIN_LIVE_PHONE (your garmin.phone) splits received from sent messages;
#   GARMIN_LIVE_LIMIT sets messages per conversation (default 20);
#   GARMIN_LIVE_LISTEN=3m also waits on SignalR and prints messages as they arrive;
#   GARMIN_LIVE_DEBUG=1 logs the raw HTTP requests and responses;
#   GARMIN_LIVE_RAW=1 prints every message and member as JSON.
#   The listen test also checks pushed events for fields the models do not decode.

# Garmin API schema: fetches every read-only endpoint as raw JSON and fails on fields
# (or types) the models do not decode, so API changes are noticed.
GARMIN_LIVE_SESSION_DIR=./relay-data/sessions go test -tags live -run LiveSchema -v ./internal/hermes/
```

Or in Docker, without a local Go: `scripts/live-test.sh garmin` (login and recent messages)
and `scripts/live-test.sh garmin-listen 3m` (wait for new messages).

## Build from source

Requires Go 1.27+. ffmpeg with an AV1 encoder (`libaom-av1` or `libsvtav1`) is needed at runtime.

```bash
go build -o garmin-openwa-relay ./cmd/garmin-openwa-relay
go test ./...
```

## Changes

See [CHANGELOG.md](CHANGELOG.md).

## License

MIT. See [LICENSE](LICENSE). Upstream copyright is retained.
