# Changelog

All notable changes to this project. Versions follow [semantic versioning](https://semver.org/).

## [Unreleased]

### Fixed

- An alert by ntfy or webhook to an address that redirects (http to https, or to the login page
  of a proxy) was counted as sent but never arrived. It is now reported as failed.

## [0.7.0] - 2026-12-27

### Added

- Backup and restore of the config, on the *Config* tab and with the `backup` and `restore`
  commands. With a passphrase the backup is encrypted and holds everything, secrets included;
  without one it is readable and the secrets are left out. A backup is checked before it
  replaces the config, and the replaced config is kept as `config.yaml.bak`.

- Admin page: sign in with an OpenID Connect provider (Authelia, Authentik, Keycloak, Google,
  …) instead of the password, with a list of who may use the page (`admin.oidc`).

- Garmin messages that came in while the relay was not connected are forwarded afterwards,
  up to `forwarding.catch_up_hours` (24) back.
- A delivery that fails because WhatsApp or Garmin can't be reached is kept on disk and tried
  again for up to `forwarding.retry_hours` (24), instead of being dropped.
- A WhatsApp message gets a ✅ reaction once Garmin reports it delivered, or a ❌ and a
  notice when Garmin could not deliver it (`forwarding.delivery_status`).
- WhatsApp commands `/last`, `/status` and `/help`, answered by the relay
  (`forwarding.commands`). A message of only a slash and a word no longer goes to Garmin.
- Admin page: a *Messages* tab with the recent messages and their status. The messages are
  stored for `history.days` (7) days, text and positions included; set 0 to keep none.
- Admin page: the traffic counters and the logs survive a restart, like the messages. The
  latest 300 log records are in `recent_logs.jsonl` in the session directory.
- Alerts by ntfy, webhook and email besides WhatsApp, with a *Send test alert* button. New
  alerts: WhatsApp disconnected, a Garmin message given up on, the relay not able to run.

### Fixed

- The relay no longer goes deaf for Garmin messages until someone restarts it. A reconnect had
  no time limit and could hang for good, and a connection that Garmin ended for good was never
  opened again, while the admin page kept showing *connected*. Connecting now has a time limit,
  a new connection is made whenever one ends, and each is replaced about every hour, before the
  token it was opened with expires.
- Garmin login: a new token is no longer lost when the page is closed or the relay restarts
  while it is being fetched; the running relay, a restart, the `check` command and a new login
  no longer use up each other's token; a token that Garmin refuses early is replaced; the login
  file survives a crash; and a login that could not be saved is reported as failed.
- A damaged `forwarded_messages.json` no longer keeps the relay from starting.
- Admin page: asking for an SMS code while an earlier one is still valid no longer times out.
- The signed address of a Garmin attachment no longer ends up in logs and error messages.
- Lost Garmin connections are noticed: only the first connection was reported, so an outage
  did not show on the admin page or `/healthz` and sent no alert. When reconnecting failed for
  15 minutes the relay stayed up without relaying anything; now it keeps trying.
- While Garmin can't be reached the relay starts and runs all the same, so that messages from
  WhatsApp are taken and kept.
- A photo or voice note whose upload to Garmin fails is tried again, and no longer reported as
  sent when Garmin gives no address to upload it to.
- Docker image: `plan` and `plan-login` work as `docker compose run --rm relay plan`, like the
  other commands.

## [0.6.4] - 2026-12-21

### Fixed

- Docker image: the relay no longer fails to start with `/data/config.yaml: permission
  denied` after an upgrade. Images built on the newer Alpine base gave the `relay` user
  another ID (101 instead of 100), and the config and plan session stayed owned by the
  old one. The user now has a fixed ID, 10001, and on start the entrypoint (when run as
  root, the default) hands everything in `/data` to it. If you run the container with
  `--user` or a Kubernetes `securityContext`, nothing changes for you.

## [0.6.3] - 2026-12-21

### Fixed

- The relay starts again on its own when it stopped because OpenWA or Garmin could not be
  reached (DNS, refused or reset connections, timeouts, HTTP 5xx or 429). It retries after
  5 s, doubling up to every 5 minutes; the admin page shows *Retrying…* with the error, when
  the next attempt is, and *Retry now*. Errors that need someone (config, a rejected API key,
  an expired Garmin login, an untrusted certificate) still stop the relay until restarted.
  An unreachable Garmin no longer sends a "Garmin session invalid" WhatsApp alert.
- Admin page, *Logs*: times are shown in the relay's time zone (`TZ` in the container), as in
  the process log, instead of the browser's. Garmin token expiry times in the logs
  (`token_expires`) are in that zone too instead of always UTC.

## [0.6.2] - 2026-12-19

### Fixed

- Admin page, *Plan* tab: the devices are listed in the card's own label/value rows
  instead of a table, so everything lines up on one column, and nothing breaks mid-word
  on a phone any more. The plan state is a green or red badge ("suspended" when it is).
  Labels on all cards line up with the first line of their value.
- Admin page on a phone (checked at 320–430 px, the iPhone widths): the page no longer
  scrolls sideways. The header puts the title on one line and the state and buttons on the
  next, and the round logo is no longer squashed. All five tabs fit. The *Chats* table on
  *Status* shows each chat as a stacked block of label/value lines instead of columns that
  broke words mid-word. Form fields use 16 px text, so iOS Safari no longer zooms in when
  one gets focus.
- Admin page: the values in the Status and Plan cards line up. Every card, and the chat
  list on a phone, now uses one label width instead of sizing it to its own labels.

## [0.6.1] - 2026-12-19

### Fixed

- No more false "Garmin SignalR has been disconnected for 5+ minutes" alerts after a
  restart or config save from the admin page. The stopped relay's alert timer kept
  running although the new relay was connected within a second. A planned shutdown no
  longer counts as a disconnect.

### Changed

- `garmin.phone` and `plan.phone` must be international numbers: `+`, the country code
  and the number, 7 to 15 digits (e.g. `+32470123456`). Spaces, dashes, dots and
  parentheses are removed. The config check, the admin page and both SMS logins reject a
  number without `+` or with `00` before an SMS code is requested.

## [0.6.0] - 2026-12-19

### Added

- Service plan check: a new *Plan* tab on the admin page, and the `plan` command, show for
  one Garmin account (`plan.phone`, usually the inReach owner's) each inReach, whether its
  plan is active, suspended or SOS only, and whether premium messaging is on.
- The plan account has its own SMS login (*Plan* tab or `plan-login`) and its own session
  directory (`plan.session_dir`, default `./plan-session`). It must differ from
  `garmin.session_dir`. Logging it in does not restart the relay or touch its session.

### Changed

- README: shorter, and it now says up front which accounts the relay needs.

## [0.5.4] - 2026-12-19

### Fixed

- Voice messages from Garmin reached WhatsApp's servers but never showed up on iPhones: only
  the transcription text arrived. They are now sent as `audio/ogg; codecs=opus` instead of
  plain `audio/ogg`, which WhatsApp on iPhone drops.

## [0.5.3] - 2026-12-19

### Added

- Admin page: *Stop relay* and *Start relay* buttons. A stopped relay stays stopped until it
  is started from the page; the page itself keeps running.
- Admin page: *Stop session* and *Start session* on the WhatsApp card, to stop and start the
  session in OpenWA. Stopping keeps the pairing; the page does not offer a logout.
- Admin page: *Clear failed* resets the failed-delivery counters.
- The allowed host names are edited as removable chips instead of a comma-separated field.

## [0.5.2] - 2026-12-19

### Added

- More detail in the logs: the Garmin account, device registration and token expiry when the
  relay connects, a connection count with the downtime on each SignalR reconnect and the
  uptime on each disconnect, the OpenWA session's name, ID, status and WhatsApp number, and a
  line each time the Garmin token is refreshed.
- Optional `garmin.email`: the Garmin account's email address, shown on the admin page
  (Garmin Messenger knows the account only by its phone number).
- The admin page is titled "Garmin ↔ WhatsApp Relay".

### Fixed

- Changing `garmin.phone` no longer leaves the relay running on the old account's Garmin
  session. The relay refuses to start when the saved session is for another number, and asks
  for a login with the new one. The admin page shows the session's real account next to the
  configured number, warns when they differ and warns again when you save. `status` fails on
  a mismatch too.
- A token refresh by the running relay no longer overwrites a login for another account that
  was just saved from the admin page.
- Moving the relay to another OpenWA session, gateway or webhook URL removes its old webhook
  once the relay restarts on the new settings. Before, the old session kept posting to the
  relay.

## [0.5.1] - 2026-12-19

### Security

- The image is based on Alpine 3.25 and upgrades the base image's own packages (busybox,
  OpenSSL) when it is built, fixing 12 high-severity vulnerabilities the first scan of 0.5.0
  found. One busybox `wget` FTP issue (CVE-2026-124747) has no fix in Alpine 3.25 yet and does
  not affect the relay, which never runs `wget`; it is accepted in `.trivyignore.yaml` until
  2027-01-31.

## [0.5.0] - 2026-12-19

### Added

- `admin.disable_auth` turns the admin page's basic auth off, for a page behind a proxy that
  authenticates. `admin.allowed_hosts` lists the host names it then answers to (besides
  `localhost`), against DNS rebinding; it is required with `disable_auth` on a non-loopback
  address, and also restricts the host names when a password is set.

### Security

- The latest release's image is rebuilt every week on the current Alpine packages and
  republished under the same tags, so security fixes ship without a release.
- Images are scanned with Trivy after every build; findings go to the repository's code
  scanning alerts, and fixable critical or high vulnerabilities fail the run.
- govulncheck runs in CI and weekly.
- Go 1.27.5, which fixes vulnerabilities in the standard library (`encoding/json` and others)
  that the release binaries were built with. The Docker image already used it.
- `golang.org/x/net` 0.64.0 and `golang.org/x/crypto` 0.60.0 (GO-2026-7051, GO-2026-7052; the
  relay did not call the affected code).

### Tests

- Photos and voice notes are tested end to end in both directions: AVIF to JPEG with the
  caption, JPEG to AVIF scaled to 1920 px, voice to Ogg Opus with its duration, plus failed
  downloads and conversions. Videos, documents and stickers are covered too.
- CI installs ffmpeg, and the media tests fail in CI instead of being skipped without it.

## [0.4.0] - 2026-12-17

### Added

- **Admin page** (`admin.listen`, optional): a web page to see the Garmin connection, the
  OpenWA session and webhook, and the messages relayed in each direction, with a test send
  per chat. Also on the page:
  - edit every setting, written back to `config.yaml` with its comments kept;
  - restart the relay without restarting the container;
  - log in to Garmin by SMS code;
  - read recent logs.

  Secrets are never sent to the browser. HTTP basic auth (`admin.password`) is required unless
  the page listens on loopback. With the page on, the relay keeps running when the config is
  invalid or the Garmin session is missing, so both can be fixed from the page.
- **Routing by recipient** (`routes`): a Garmin message sent to the relay and to one of a route's
  addresses is posted in each of the route's WhatsApp chats. Replies there go back to the last
  Garmin sender.
- **Custom HTTP headers:**
  - `openwa.headers` are sent on every request to OpenWA, e.g. a Cloudflare Access service token
    (`CF-Access-Client-Id`, `CF-Access-Client-Secret`) or a token for another proxy.
  - `openwa.webhook.headers` are sent by OpenWA with each webhook delivery. The relay sets them
    when it registers the webhook.
- Senders that Garmin reports by user ID are resolved to their address through the conversation
  members, and mappings match either form.
- Garmin messages record whether they were sent over satellite or the internet (`sentVia`),
  and IMEIs decode whether Hermes sends them as strings or numbers.
- Live schema test (`-tags live -run LiveSchema ./internal/hermes/`): fetches every read-only
  Garmin endpoint and fails on fields the models do not decode.

### Changed

- When OpenWA answers with a web page instead of JSON, the error now says so. It names
  Cloudflare Access when that is what redirected the relay, instead of reporting
  "invalid character '<'".
- Redirects to another host no longer carry the OpenWA API key or the custom headers.
- `log.level` is read case-insensitively.

## [0.3.0] - 2026-11-29

### Added

- Health checks: the relay serves `GET /healthz` on the webhook listener, the image has a
  `HEALTHCHECK` (`garmin-openwa-relay healthcheck`), and the compose file waits for OpenWA to be
  healthy before starting the relay.

## [0.2.0] - 2026-11-29

First release of the WhatsApp relay, forked from
[palchrb/garmin-messenger-relay](https://github.com/palchrb/garmin-messenger-relay).

### Added

- Relay between Garmin Messenger and WhatsApp through an [OpenWA](https://github.com/rmyndharis/OpenWA)
  gateway: text, photos, voice notes and locations, both ways. The e-mail side of upstream is
  replaced.
- Incoming WhatsApp messages arrive by a signed OpenWA webhook that the relay registers itself,
  filtered to the configured chats.
- Mappings (one Garmin sender ↔ one WhatsApp chat), a fallback chat, and alerts for an expired
  session or a lost Garmin connection.
- Commands: `init`, `login`, `logout`, `run`, `status`, `test-whatsapp`, `version`.
- Multi-arch Docker image on GHCR and standalone binaries for each release.

## Earlier versions

`v0.1.x` are releases of the upstream e-mail relay; see
[palchrb/garmin-messenger-relay](https://github.com/palchrb/garmin-messenger-relay).

[0.6.2]: https://github.com/claesmathias/garmin-openwa-relay/compare/v0.6.1...v0.6.2
[0.6.1]: https://github.com/claesmathias/garmin-openwa-relay/compare/v0.6.0...v0.6.1
[0.6.0]: https://github.com/claesmathias/garmin-openwa-relay/compare/v0.5.4...v0.6.0
[0.7.0]: https://github.com/claesmathias/garmin-openwa-relay/compare/v0.6.4...v0.7.0
[0.5.4]: https://github.com/claesmathias/garmin-openwa-relay/compare/v0.5.3...v0.5.4
[0.5.3]: https://github.com/claesmathias/garmin-openwa-relay/compare/v0.5.2...v0.5.3
[0.5.2]: https://github.com/claesmathias/garmin-openwa-relay/compare/v0.5.1...v0.5.2
[0.5.1]: https://github.com/claesmathias/garmin-openwa-relay/compare/v0.5.0...v0.5.1
[0.5.0]: https://github.com/claesmathias/garmin-openwa-relay/compare/v0.4.0...v0.5.0
[0.4.0]: https://github.com/claesmathias/garmin-openwa-relay/compare/v0.3.0...v0.4.0
[0.3.0]: https://github.com/claesmathias/garmin-openwa-relay/compare/v0.2.0...v0.3.0
[0.2.0]: https://github.com/claesmathias/garmin-openwa-relay/releases/tag/v0.2.0
