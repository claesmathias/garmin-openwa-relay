# garmin-openwa-relay

Relay Garmin Messenger (inReach) messages to WhatsApp and back, through an
[OpenWA](https://github.com/rmyndharis/OpenWA) gateway.

```
Garmin inReach ──SignalR──▶ garmin-openwa-relay ──REST─────▶ OpenWA ──▶ WhatsApp chat
               ◀──REST────                       ◀──webhook──
```

A fork of [palchrb/garmin-messenger-relay](https://github.com/palchrb/garmin-messenger-relay)
(MIT), with WhatsApp in place of e-mail. Not affiliated with Garmin or WhatsApp. Test it
before you rely on it: satellite messages can be expensive.

## What you need

- **A Garmin Messenger account for the relay.** Use a phone number that can receive SMS
  and is **not** the one your inReach account uses. The relay ignores messages sent by its
  own account, so if it shared the inReach's account it would skip everything the inReach
  sends. The relay signs in to that account with a one-time SMS code.
- **A WhatsApp number for the relay**, paired in OpenWA. Use a dedicated one for the same
  reason: messages the number sends itself are ignored.
- **Optional: the inReach owner's Garmin account**, for the *Plan* tab (see
  [Service plan](#service-plan)). It gets its own login and session, separate from the
  relay's.

## How it works

**Mappings** pair one Garmin sender with one WhatsApp chat. A message from
`mappings[].garmin` is posted in `mappings[].whatsapp`; anything written in that chat goes
back to the Garmin sender (with a `Name: ` prefix in groups).

**Routes** pick chats by who *else* a Garmin message was sent to. From the inReach, send to
the relay's number and to, say, `mom@example.com`: the message lands in every chat of the
route that lists `mom@example.com`, and Mom still gets Garmin's e-mail. Replies go back to
the sender of the quoted message, or else to whoever last wrote into that chat from Garmin.
Add the relay's number to your check-in preset to get check-ins into WhatsApp.

**Fallback:** Garmin senders without a mapping or route go to `fallback.whatsapp`, if set.
Replies there must quote the forwarded message. WhatsApp chats you have not configured are
ignored.

| | Garmin → WhatsApp | WhatsApp → Garmin |
|---|---|---|
| Text | ✅ | ✅ |
| Photo | AVIF → JPEG, with the text as caption | JPEG/PNG/… → AVIF (max 1920 px) |
| Voice | Ogg Opus → voice note (Garmin's transcription follows as text) | voice note → Ogg Opus, 16 kbps, **cut at 30 s** |
| Location | 📍 coordinates and a Google Maps link; MapShare/LiveTrack links | 📍 coordinates as text |
| Video, documents, stickers | — | caption only, plus a "not supported" notice |

Messages sent over satellite are marked 🛰️. A message that fails to reach Garmin gets a ⚠️
notice in the chat.

**Delivery status:** a WhatsApp message gets a ✅ reaction once Garmin reports that the
inReach user has it, and a ❌ with a notice if Garmin gives up on it. Recipients Garmin gets
no report from (SMS, email) never get one.

**Commands** in a configured chat are answered by the relay and never sent to Garmin: `/last`
(last known position), `/status` and `/help`. Any other message of only a slash and a word is
held back too, so a typo costs no satellite message.

### When something is down

- **WhatsApp or OpenWA:** Garmin messages wait on disk and are tried again for up to
  `forwarding.retry_hours` (24). They go out as soon as WhatsApp is back.
- **Garmin:** WhatsApp messages wait the same way, and the chat is told so.
- **An attachment** that can't be fetched or posted does not hold up the text: that goes out
  at once, and the attachment follows.
- **The relay itself:** at every (re)connection, and every 15 minutes, it looks for Garmin
  messages that did not come in live, up to `forwarding.catch_up_hours` (24) back. Messages
  from before its first run are never forwarded.

Messages that arrive more than 10 minutes after they were written say when that was, in the
time zone of the container (`TZ`). Messages that wait stay in order: a new one goes behind
them, not past them. Only one that has failed about seven times, over half an hour or less, no
longer holds up the ones behind it. If a connection breaks while a message is being handed
over, nobody can tell whether it arrived: the relay sends it again, so in rare cases one
arrives twice.

## Setup with Docker Compose

Download [docker-compose.example.yml](docker-compose.example.yml); it runs OpenWA and the
relay image (`ghcr.io/claesmathias/garmin-openwa-relay`, linux/amd64 and arm64).

```bash
mkdir garmin-openwa-relay && cd garmin-openwa-relay
curl -fsSLo docker-compose.yml \
  https://raw.githubusercontent.com/claesmathias/garmin-openwa-relay/main/docker-compose.example.yml

# 1. Start OpenWA, open http://127.0.0.1:2785 with the key in openwa-data/.api-key,
#    pair a session with the relay's WhatsApp number and create an operator API key.
docker compose up -d openwa

# 2. Write relay-data/config.yaml and fill in garmin.phone, openwa.api_key,
#    openwa.session, openwa.webhook.secret (openssl rand -hex 24) and the mappings.
mkdir -p relay-data && docker compose run --rm relay init

# 3. Log in to Garmin (SMS code to garmin.phone), check, and start.
docker compose run --rm relay login
docker compose run --rm relay status
docker compose up -d relay
```

**Or set it up in the browser:** after `init`, uncomment `admin:` in the config
(`listen: ":8091"` and a `password`) and the relay's `ports:` line in the compose file,
then `docker compose up -d relay` and open http://127.0.0.1:8091. Fill in *Config*, log in
on *Garmin login*, and the relay restarts by itself.

`relay-data/` (config and Garmin sessions) and `openwa-data/` (WhatsApp pairing) are
secrets: keep them out of version control. Update with
`docker compose pull && docker compose up -d`. Release images are rebuilt weekly on current
Alpine packages and scanned with Trivy. Standalone binaries are on the
[releases](https://github.com/claesmathias/garmin-openwa-relay/releases) page; they need
ffmpeg with an AV1 encoder.

## Admin page

Optional, off until `admin.listen` is set. Tabs:

- **Status:** both connections, traffic counters, configured chats with a *Send test*
  button, recent warnings. Buttons to stop, start and restart the relay, and to stop or
  start the OpenWA session (the page never logs it out).
- **Messages:** the messages of the last `history.days` (7) days with their status, also
  the ones that wait, failed or had no chat to go to. They are stored on disk, text and
  positions included; 0 keeps none.
- **Config:** every setting as a form. Saving validates the config and keeps the file's
  comments. Secrets are never shown; leave them blank to keep them, or tick *Remove*.
  *Backup and restore* is at the bottom (see [Backup and restore](#backup-and-restore)).
- **Garmin login:** the relay's SMS login.
- **Plan:** the inReach service plan of the plan account, with its own SMS login.
- **Logs:** the latest 300 records.

Messages, traffic counters and the latest 300 log records are kept in `garmin.session_dir`, so
they are still there after a restart or an upgrade.

Use a password (HTTP basic auth, any user name), [OpenID Connect](#sign-in-with-openid-connect),
or behind a proxy that authenticates turn auth off and list your host names:

```yaml
admin:
  listen: ":8091"
  password: "a-long-password"
  # disable_auth: true
  # allowed_hosts: ["relay.example.com"]
```

In Docker, publish it on loopback only (`127.0.0.1:8091:8091`). Changes to `admin` and `log`
apply when the process restarts.

### Sign in with OpenID Connect

Signs you in through Authelia, Authentik, Keycloak, Google or another OpenID Connect provider
instead of with the password. Register a client there (authorization code flow) with the
redirect URL below and the scopes `openid email profile`, then:

```yaml
admin:
  listen: ":8091"
  oidc:
    issuer: "https://auth.example.com"
    client_id: "garmin-openwa-relay"
    client_secret: "..."
    redirect_url: "https://relay.example.com/oidc/callback"  # this page's address + /oidc/callback
    allowed_users: ["you@example.com"]
```

`allowed_users` takes email addresses the provider reports as verified, and user IDs (the
`sub` claim). If yours is refused, the page shows both, to copy from. `"*"` lets in everyone the
provider lets use this client: never use it with a public provider such as Google.

The password no longer counts once `issuer` is set. A sign-in lasts 12 hours, or until the
process restarts. Locked out? Clear `issuer` in `config.yaml` and restart the container.

## Alerts

The relay can tell you when Garmin or WhatsApp stays disconnected for 5 minutes, when it gives
up on a Garmin message, and when it can't run (an expired Garmin login, for example). Alerts go to every channel
you set; use one besides WhatsApp, which can't tell you that WhatsApp is down.

```yaml
alerts:
  whatsapp: "4791234567@c.us"
  ntfy:    { url: "https://ntfy.sh/my-secret-topic", token: "" }  # push notification
  webhook: { url: "https://example.com/hook" }                    # JSON: type, message, time
  email:   { host: "smtp.example.com", port: 587, username: "me@example.com",
             password: "...", to: ["me@example.com"] }
```

**Your own ntfy server:** use its address in `url`, e.g. `https://ntfy.example.com/relay`, and
for a protected topic the access token of a user who may write to it. On the ntfy server:

```bash
ntfy user add relay                   # asks for a password
ntfy access relay relay write-only    # user, topic
ntfy token add relay                  # prints the token (tk_...)
```

*Send test alert* on the *Config* tab tries every channel of the saved config. A topic or
webhook address is not treated as a secret: it is shown on the page and is in backups
without a passphrase. A relay that is not running at all can't alert; watch `/healthz` or the
Docker health status for that.

## Backup and restore

On the *Config* tab, or with the `backup` and `restore` commands:

- **With a passphrase** (8+ characters) the backup is the complete `config.yaml`, secrets
  included, encrypted (AES-256-GCM). Nobody can open it without the passphrase, you included.
- **Without one** it is a readable YAML file with the secrets left out. Restoring it keeps
  the secrets that are in place, so it does not set up a new machine on its own.

A plain copy of `config.yaml` can be restored too. A backup is checked before anything is
replaced, and the config it replaces is kept as `config.yaml.bak`, secrets included. Restart
the relay to apply it.

```bash
docker compose run --rm relay backup  -config /data/config.yaml
docker compose run --rm relay restore -config /data/config.yaml -in /data/<backup file>
```

Set `RELAY_BACKUP_PASSPHRASE` to run these without a prompt. Garmin logins and OpenWA's
WhatsApp pairing are not in the backup: log in again on a new machine.

## Service plan

The *Plan* tab (or `garmin-openwa-relay plan`) shows, for one Garmin account, each inReach
on it, whether its plan is **active**, **suspended** or **SOS only**, and whether premium
messaging is on. Usually that is the account of the inReach that writes to the relay.

```yaml
plan:
  phone: "+4798765432"            # the inReach owner's Garmin account
  session_dir: "./plan-session"   # must differ from garmin.session_dir
```

Log it in once on the *Plan* tab or with `garmin-openwa-relay plan-login`: Garmin sends an
SMS code to `plan.phone`. This login is kept in its own session directory. It does not
restart the relay and never touches the relay's own session. Garmin does not share how many
messages, track points or check-ins are left with this kind of login, so those numbers are
not shown; the inReach itself and the Garmin Messenger app show them.

## Configuration

See [config.example.yaml](config.example.yaml) for every option with comments. In short:

```yaml
garmin:     { phone: "+4712345678", session_dir: "./sessions" }   # the relay's own account
plan:       { phone: "", session_dir: "./plan-session" }          # optional, see Service plan
openwa:
  url: "http://openwa:2785"
  api_key: "..."                  # operator role
  session: "my-session"           # name or UUID
  webhook: { listen: ":8090", url: "http://relay:8090/webhooks/openwa",
             secret: "...", register: true }
mappings:
  - { name: "Dad (inReach)", garmin: "+4798765432", whatsapp: "4791234567@c.us" }
routes:   []                      # optional
fallback: { whatsapp: "" }        # optional catch-all chat
history:  { days: 7 }             # messages on the admin page; 0 = none
alerts:   { whatsapp: "" }        # optional, see Alerts
admin:    { listen: "" }          # optional web page
```

Chat IDs: a person is country code + number + `@c.us` (`4791234567@c.us`; a phone number is
accepted too), a group is `…@g.us` (find it in the OpenWA dashboard). The `garmin:` value must
match the sender as Garmin reports it: run with `log.level: debug` and copy the logged `from`.

**OpenWA elsewhere or behind a proxy:** set `openwa.url` to its address, and
`openwa.webhook.url` to an address *OpenWA* can reach the relay on. A private host must be
in OpenWA's `SSRF_ALLOWED_HOSTS`. `openwa.headers` are sent with every request to OpenWA
(e.g. a Cloudflare Access service token), and `openwa.webhook.headers` with every webhook
delivery to the relay.

## Commands

| Command | Description |
|---|---|
| `init` | Write an example `config.yaml` |
| `login` / `logout` | Log the relay in to Garmin by SMS code / remove its session |
| `plan-login` | Log the plan account (`plan.phone`) in, in its own session |
| `plan` | Show the plan account's inReach service plan |
| `backup [-out <path>]` | Write a config backup (see [Backup and restore](#backup-and-restore)) |
| `restore -in <path>` | Restore the config from a backup |
| `run` | Start the relay (the default) |
| `status` | Check the config, the Garmin session and the OpenWA session and webhook |
| `test-whatsapp [-to <chatId>]` | Send a test message to every mapped chat |
| `healthcheck` | Exit 0 if the running relay is healthy (Docker healthcheck) |
| `version` | Print the version |

Every command takes `-config <path>` (default `config.yaml`; `/data/config.yaml` in Docker).

## Development

Requires Go 1.27+, and ffmpeg with an AV1 encoder for the media tests.

```bash
go build -o garmin-openwa-relay ./cmd/garmin-openwa-relay
go test ./...
```

Live tests against real services use the `live` build tag; the environment variables each
needs are listed at the top of every `*_live_test.go` file. `scripts/live-test.sh` runs the
Garmin ones in Docker.

Known limit: WhatsApp messages OpenWA failed to deliver after its retries are not forwarded.

See [CHANGELOG.md](CHANGELOG.md) for changes. MIT licensed, see [LICENSE](LICENSE); upstream
copyright is retained.
