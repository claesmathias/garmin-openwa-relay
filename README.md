# garmin-openwa-relay

Relay Garmin Messenger (inReach) messages to WhatsApp and back, through an
[open-wa/wa-automate](https://github.com/open-wa/wa-automate-nodejs) EASY API server.

This is a fork of [palchrb/garmin-messenger-relay](https://github.com/palchrb/garmin-messenger-relay)
(MIT). The Garmin side (the Hermes client in `internal/hermes`, SMS login, SignalR, media)
comes from upstream. The email side (SMTP/IMAP) is replaced with WhatsApp. It is not
affiliated with Garmin or WhatsApp. Use it at your own risk, and test it before you
rely on it: satellite messages can be expensive.

```
Garmin inReach ──SignalR──▶ garmin-openwa-relay ──REST──▶ open-wa ──▶ WhatsApp chat
               ◀──REST────                       ◀──SSE───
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

**Use a dedicated WhatsApp number for open-wa.** The relay ignores messages that the
open-wa account sends itself (`fromMe`), because otherwise it would forward its
own messages back. People talk to the Garmin user by messaging that number, or
in a group that number belongs to.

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

## Setup with Docker Compose

> **Known issue (Nov 2026):** the stock `openwa/wa-automate:latest` image currently
> exits on start. It upgrades itself to npm `latest` (v5.15.0) and then launches the v4
> entry point `bin/server.js`, which v5 no longer ships. Pinning `W_A_V` to 4.x avoids the
> crash, but this relay speaks the v5 API. A pinned v5 open-wa image is in progress. Until
> then, run open-wa v5 yourself (`npx @open-wa/wa-automate@5 --api-key …`) and point
> `openwa.url` at it.

```bash
git clone <this repo> garmin-openwa-relay && cd garmin-openwa-relay
cp docker-compose.example.yml docker-compose.yml
echo "WA_API_KEY=$(openssl rand -hex 24)" > .env

# 1. Pair WhatsApp: start open-wa and scan the QR code with the relay's WhatsApp number.
docker compose up -d openwa
docker compose logs -f openwa          # find the pairing QR here, or at http://127.0.0.1:8080/health

# 2. Configure the relay.
mkdir -p relay-data
docker compose run --rm relay init     # writes relay-data/config.yaml
#    Edit it: garmin.phone, openwa.url = http://openwa:8080, openwa.api_key = the WA_API_KEY from .env, mappings.

# 3. Log in to Garmin (one time; an SMS code is sent to garmin.phone).
docker compose run --rm relay login

# 4. Check, test, run.
docker compose run --rm relay status
docker compose run --rm relay test-whatsapp
docker compose up -d relay
docker compose logs -f relay
```

### Finding chat IDs

- **Person:** country code + number, no `+`, then `@c.us` (for example `4791234567@c.us`).
- **Group:** `<digits>@g.us` or `<digits>-<digits>@g.us`. To find it, post in the group and
  run the relay with `log.level: debug`: messages from unmapped chats are logged with their
  `chat` value. You can also use the open-wa API explorer at `http://127.0.0.1:8080/api-docs/`.

The `garmin:` value must match the sender address exactly as Garmin reports it. That is
an E.164 phone number for Garmin Messenger app users. inReach devices may show up
differently. Run with `log.level: debug`, have the sender send a message, and copy
the logged `from` value.

## Configuration

See [config.example.yaml](config.example.yaml). The main sections are:

```yaml
garmin:   { phone: "+4712345678", session_dir: "./sessions" }
openwa:   { url: "http://openwa:8080", api_key: "...", max_media_mb: 5 }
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
| `status` | Check the config, the Garmin session and open-wa readiness, and list the mappings |
| `test-whatsapp [-to <chatId>]` | Send a test message to every mapped chat |
| `version` | Print version information |

Every command accepts `-config <path>` (the default is `config.yaml`; in Docker it is `/data/config.yaml`).

## open-wa integration details

The relay targets the **open-wa v5 EASY API**:

- Calls are `POST /api/messages/sendText`, `/sendImage`, `/sendPtt` and `/api/media/decrypt`, with a flat
  JSON body and the `X-API-Key` header. A successful response is `{"success": true, "data": ...}`.
- Incoming messages arrive on the **SSE stream** `GET /api/events?topics=message.received`. This needs
  no webhook plugin and no port open on the relay. The relay reconnects with backoff.
- `GET /health` is used to check readiness.

Limitations:
- The SSE stream does **not replay** events. WhatsApp messages sent while the relay was
  disconnected from open-wa are not forwarded. Garmin messages missed during a SignalR
  outage are not fetched afterwards either (the same as upstream).
- The image caption is sent as `options.caption`. If open-wa rejects that call, the relay
  sends the image without a caption, followed by the text as a separate message.
- The coordinates of a WhatsApp location (`lat`/`lng`) and quoted-message IDs (`quotedStanzaID`,
  `quotedMsgObj.id`) are read from fields open-wa does not formally document. If quoting
  doesn't route replies, check a message with `log.level: trace`.

## Build from source

Requires Go 1.27+. ffmpeg with an AV1 encoder (`libaom-av1` or `libsvtav1`) is needed at runtime.

```bash
go build -o garmin-openwa-relay ./cmd/garmin-openwa-relay
go test ./...
```

## License

MIT. See [LICENSE](LICENSE). Upstream copyright is retained.
