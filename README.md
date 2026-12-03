# Aeternus Guild Bank

Self-hosted EverQuest guild inventory for Docker on Unraid. The authoritative
specification is [`Design.md`](Design.md) v1.6.1; delivery is tracked in
[`Docs/ProjectStatus.md`](Docs/ProjectStatus.md) and
[`Docs/ImplementationPlan.md`](Docs/ImplementationPlan.md).

**Current scope: Phases 0–5 are implemented, together with partial issuance,
account administration, Discord linking/sign-in, self-service registration, the
OpenDKP roster integration and the inventory-classification enhancement.** The process builds, starts, migrates SQLite and
MariaDB, serves the four-step setup wizard, creates a bcrypt-hashed administrator,
issues server-side sessions, enforces CSRF and role-gated routes, rate-limits login
and persists typed settings. The MariaDB item repository is read-only and resolves
EQUIDs into decoded class/race/slot metadata and the source Tradeskill flag,
including the approved missing-metadata behavior; the development `GuildBank.items`
copy was validated with 144,712 rows and migration `0009` adds `SlotsMask`.
The import pipeline provides upload, parsing, normalized staging, selection and
atomic commit, with import-scoped audit writes; spells and tradeskills merge by
`(ItemType, EQUID)`, while ordinary items remain one record per staged line.
The public inventory supports
search, class/race/type/slot filters, natural/date sorts, pagination, UTC availability
states, visible slot labels and EQResource links. Administrative inventory adds create/edit/remove/
restore, bulk removal, issue/return, movement history and the audit viewer.
Member accounts can hold globally unique character names, link Discord and sign in
with it, and optionally receive claim-excluded OpenDKP roster suggestions. Officers
and Administrators can inspect the cached roster on the OpenDKP Character List,
including GuildBank claim and Discord mapping. The general audit outbox/taxonomy,
dashboard and pagination for the roster page remain future work.

## Requirements

- Go 1.27+ (module `github.com/Panazule/guildbank`)
- Docker 24+ with Compose v2 (optional, for containers)
- MariaDB 11.4+ (required to complete the setup wizard; the service still
  starts if it is unavailable, but the wizard's connection test and readiness
  remain failed until a reachable configuration is supplied)

## Build and run (local)

Linux/macOS:

```bash
make run
# or
go build -o bin/guildbank ./cmd/guildbank
GUILDBANK_SQLITE_PATH=./config/guildbank.db ./bin/guildbank
```

Windows PowerShell:

```powershell
go build -o bin\guildbank.exe .\cmd\guildbank
$env:GUILDBANK_SQLITE_PATH = ".\config\guildbank.db"
.\bin\guildbank.exe -port 8080 -log-level debug
```

The SQLite parent directory is created automatically and the Phase 1 schema is
migrated on startup. On a fresh database `/readyz` returns `503` until the
setup wizard creates an administrator; `/healthz` returns `200` whenever the
process is alive. Open `http://localhost:8080/setup` to run the wizard. The
wizard requires a reachable MariaDB instance to complete.

Passwords are hashed with bcrypt and are never stored in plaintext. Session
tokens are random 32-byte values; SQLite stores only their SHA-256 hashes.
CSRF tokens are required on login, setup and every state-changing request.
The MariaDB password is stored in SQLite (there is no SQLite-native secret
protection; the `/config` volume permission boundary is the current mitigation,
E-11). Setup routes are intentionally unauthenticated while no administrator
exists, so expose a fresh instance only to a trusted network until setup
completes.

## Docker Compose (app + MariaDB)

```bash
docker compose up --build
curl http://localhost:8080/healthz
curl -i http://localhost:8080/readyz   # 503 until setup completes
# open http://localhost:8080/setup
```

Compose uses disposable development credentials and two named volumes:
`guildbank_config` for `/config` and `guildbank_mariadb` for the database.
Both survive container recreation and `docker compose down`; only
`docker compose down -v` (or deleting the volumes) removes the data. A bare
`docker run` needs `-v guildbank_config:/config` to persist `guildbank.db` and the
`branding/guild-logo.*` upload the same way. The application container runs as
UID/GID 10001 and only writes `/config` and `/tmp`.

## Configuration

Precedence: flags > environment > defaults.

| Flag | Environment | Default | Purpose |
|---|---|---|---|
| `-port` | `GUILDBANK_PORT` | `8080` | HTTP listen port |
| `-sqlite-path` | `GUILDBANK_SQLITE_PATH` | `/config/guildbank.db` | Application database |
| `-log-level` | `GUILDBANK_LOG_LEVEL` | `info` | `debug`, `info`, `warn`, `error` |
| `-log-format` | `GUILDBANK_LOG_FORMAT` | `json` | `json` or `text` |
| `-secure-cookies` | `GUILDBANK_SECURE_COOKIES` | `false` | Set `Secure` on session and CSRF cookies; enable when served over HTTPS |
| — | `GUILDBANK_TRUSTED_PROXIES` | empty | Comma-separated IPs/CIDRs allowed to set forwarded headers; empty trusts none |
| — | `GUILDBANK_MARIADB_HOST` | empty | **Development bootstrap only**; the wizard persists Settings but the live pool still uses this value |
| — | `GUILDBANK_MARIADB_PORT` | `3306` | Bootstrap guild store port |
| — | `GUILDBANK_MARIADB_DATABASE` | `GuildBank` | Bootstrap guild store database |
| — | `GUILDBANK_MARIADB_USERNAME` | empty | Bootstrap guild store user |
| — | `GUILDBANK_MARIADB_PASSWORD` | empty | Bootstrap guild store password (never logged) |

`GUILDBANK_MARIADB_*` exists so the connection layer can be exercised before
the setup wizard stores credentials in SQLite. The wizard persists those
credentials in `Settings`, but the running pool still uses this environment
bootstrap. Phase 3 deliberately did not hot-swap the pool; changing connection
settings takes effect after a restart (PD-05/PD-18 remain in force).

### Discord and self-registration

Discord is configured in Settings, not with flags: `PublicBaseUrl` (origin
only), `DiscordEnabled`, `DiscordClientId`, `DiscordClientSecret`, optional
`DiscordGuildId`, and `SelfRegistrationEnabled` (default `false`).

Register these redirect URIs in the Discord developer portal:

| Flow | Redirect URI | Scope |
|---|---|---|
| Account linking | `PublicBaseUrl + /account/discord/callback` | `identify` |
| Discord sign-in | `PublicBaseUrl + /auth/discord/callback` | `identify` |
| Self-registration | `PublicBaseUrl + /register/discord/callback` | `identify guilds` |

Only registration requests `guilds`; linking and sign-in are never widened
(D-SR-13). Discord is the primary action on `/login`; the username/password
form lives at `/login/password` and remains available for every existing
account. With `SelfRegistrationEnabled` on and a `DiscordGuildId` set, a
visitor whose Discord account is a member of that guild is created `Approved`
and signed in immediately. Every other outcome — not a member, Discord
unreachable, or no guild ID configured — creates a `PendingApproval` account
with no session, which an Administrator approves from `/admin/users`
(`?status=pending`).

Account detail pages show the stored Discord status (Linked or Not Linked, with
the Discord username and ID when linked). Officers and Administrators can unlink
Discord from an account they administer, subject to the same rank ceiling as
other account actions. A passwordless account is refused because Discord is its
only way to sign in; reset a password first. Administrators cannot link,
replace or reassign a Discord identity on another account.

### Discord notifications (DN-001 Phase 1)

The guild bank can DM a member when their request is approved or denied, and an
Officer can send a one-off message from the account page. This is a separate
bot application from Discord sign-in; nothing is enabled until an Administrator
supplies the bot credentials.

Setup:

1. Create a **separate Discord application** and add a bot user.
2. Copy the application ID and the bot token.
3. In the bot application's **Installation** page, confirm the Guild Install
   scopes and permissions and invite the bot with the link that page provides.
   `/admin/settings` shows the same link
   (`https://discord.com/oauth2/authorize?client_id=<application ID>`): GuildBank
   passes only the application ID and never adds `scope=` or `permissions=`, so
   the portal stays the single source of truth for both. No guild permission is
   required; DMs need a shared guild, and `Send Messages` is only relevant if the
   deployment prefers an explicit minimal permission.
4. In `/admin/settings`, set `DiscordBotClientId`, `DiscordBotToken` and the
   existing `DiscordGuildId`, enable **Discord notifications**, then use
   **Check bot**. `Check bot` calls only `GET /users/@me` and
   `GET /guilds/{guildId}`; it never sends a message.

Behaviour:

- Approving or denying a **member** request commits the movement, request state
  and `REQUEST_COMPLETED`/`REQUEST_DENIED` audit row first. The DM intent is then
  written best-effort in its own transaction. A failed enqueue is logged and
  audited as `NOTIFICATION_ENQUEUE_FAILED` when the audit table accepts it, and
  it never blocks, delays or reverses the decision.
- Delivery is at-least-once: a crash between Discord accepting the message and
  `SentAt` being written can duplicate one DM. There is no exactly-once claim.
- A notification is sent only if the recipient was linked at `EventAt` (the
  request's decision time). An unlinked, relinked-later or disabled account is
  skipped, never messaged.
- Transient Discord failures retry six times over a bounded ladder; a terminal
  failure or a 24-hour expiry is visible on the request or account page, where
  an officer can retry a failed notification before it expires.
- The manual message form queues; it does not claim delivery. A manual insert
  failure is a bounded form error and nothing is sent, because that message is
  the whole operation.
- No DM is sent for a public request: `ContactDiscord` is an unverified handle,
  not a Discord snowflake.

Operations and troubleshooting:

| Symptom | Likely cause | Remedy |
|---|---|---|
| Manual form hidden | Notifications disabled or bot config incomplete | Complete Settings; the readiness predicate needs the switch, client ID, token and guild ID |
| Settings shows "Paused" | The bot token was rejected (`401`) | Paste a fresh token; queued rows stay `Pending` and no attempts were consumed |
| `Failed: recipient_unreachable` | User blocked the bot/closed DMs, or the bot left the guild | Re-invite the bot or ask the user to allow DMs; requeue if still appropriate |
| Rows stay `Pending` | Notifications off, configuration incomplete, or the worker paused | Check the Settings status block and the process log |
| Completed request with no notification row | The post-commit enqueue failed | Check the log and the request page. Nothing is retried automatically; send a manual message if the member must be told |
| Duplicate DM after a restart | Crash between Discord acceptance and `SentAt` | Documented at-least-once behaviour |

Backup and restore: the queue lives in MariaDB beside `InventoryRequest` and
`Audit` and is included in the existing guild-store dump. Discord identities stay
in SQLite (`/config/guildbank.db`). Restore both as a pair. A restored queue may
deliver notifications queued before the backup; expiry limits this, and `Pending`
rows can be purged after a restore if that is unacceptable. Terminal rows are
purged automatically after 90 days; audit metadata is retained under the normal
audit policy.

### Guild branding

`/admin/settings` starts with a **Guild branding** section: the guild name (the
existing `GuildName` setting) and one optional logo. With no logo, every page
header (including login and setup) renders the configured name followed by
*Guild Bank*. A stored logo replaces that text and is rendered at the size of the
title it stands in for, so a wordmark reads as the guild's name rather than as a
small icon.

- Formats: PNG, JPEG and WebP, up to 8 MB. The type is sniffed from the uploaded
  bytes; the file name is never trusted, so a renamed file is accepted only when
  its content really is one of those images.
- The logo is a single file in the `/config` volume, beside the SQLite database:
  `/config/branding/guild-logo.png`, `.jpg` or `.webp`. Image bytes are never
  stored in SQLite or MariaDB, and the file survives container rebuilds,
  container replacement and application upgrades. Back up `/config/branding`
  with `guildbank.db`.
- **Upload logo** replaces the previous file, leaving no orphan, and **Remove
  logo** deletes it, returning the header to the text brand. Either failure is
  reported with fixed text; a later missing or unreadable file falls back to the
  text header rather than breaking a page.

## Endpoints

| Method | Path | Behaviour |
|---|---|---|
| GET | `/healthz` | Always `200` while the process runs; JSON with version and uptime |
| GET | `/readyz` | `200` only when SQLite, setup state and MariaDB are all healthy; `503` otherwise with per-check reasons |
| GET | `/setup` | Four-step wizard while no administrator exists; `410` afterwards |
| POST | `/setup/admin`, `/setup/guild`, `/setup/database/test` | Validate a wizard step; no persistence except the connection test's transient probe |
| POST | `/setup/complete` | Atomically create the administrator and settings, then start a session |
| GET | `/` | Public inventory list; search, class/race/type filters, sort and pagination |
| GET | `/inventory/:id` | Public item detail for one active `GuildBankItemID`; absent/deleted `404` |
| GET | `/api/v1/items` | Public paginated inventory JSON with the same filters and sort contract |
| GET | `/api/v1/items/:id` | Public item-detail JSON; absent/deleted `404` |
| GET | `/login` | Discord-primary sign-in page; redirects to setup while setup is pending |
| GET | `/login/password` | Dedicated username/password sign-in page |
| POST | `/api/v1/auth/login` | Verify credentials, set the session cookie, return JSON or, for HTML, redirect to the requested page or the inventory page (`/`); HTML failures re-render `/login/password` |
| POST | `/api/v1/auth/logout` | Revoke the session; requires authentication and CSRF |
| GET | `/api/v1/auth/session` | Current account, role and expiry; any signed-in role |
| GET | `/api/v1/auth/csrf` | Issue a signed CSRF token for API clients |
| GET | `/account/profile` | Profile page: the account's character names with add and remove (with optional OpenDKP roster suggestions), its Password section (Set or Change) and its Discord section |
| GET | `/account/password` | Password page; renders **Set password** for a passwordless account and **Change password** otherwise, posting to the matching endpoint |
| POST | `/api/v1/auth/password/set` | Establish the first password from a signed-in passwordless account; no current password; JSON or `303 /account/password?set=1`; `422` when the account already has one or the fields fail policy |
| POST | `/api/v1/auth/password/change`, `/api/v1/auth/password` | Change the password with the current one; JSON or `303 /account/password?changed=1`; a passwordless account is refused (`422`). The second path is the pre-0005 alias |
| GET | `/api/v1/me/characters` | The signed-in account's character names (future requester dropdown) |
| POST | `/api/v1/me/characters` | Add a character name; JSON or `303` for HTML |
| DELETE | `/api/v1/me/characters/:id` | Remove one of the account's own names; another account's ID is `404` |
| POST | `/api/v1/me/characters/:id/delete` | HTML form adapter for DELETE |
| GET | `/account/discord/link` | Start Discord account linking (browser navigation); `303` to Discord's consent screen |
| POST | `/account/discord/link` | Same start for API clients; returns `{"authorizeUrl": …}` |
| GET | `/account/discord/callback` | OAuth callback; `303 /account/profile?notice=…` on every outcome |
| GET | `/auth/discord` | Discord sign-in start; `303` to Discord, or `/login?notice=…` when unavailable |
| GET | `/auth/discord/callback` | Discord sign-in callback; sets a session or redirects to `/login?notice=…` |
| GET | `/register` | Public self-registration landing page; renders (with "not enabled" copy) even when the switch is off |
| GET | `/register/discord` | Registration consent start; `303` to Discord with `scope=identify guilds`, or `/login?notice=…` when unavailable |
| GET | `/register/discord/callback` | Registration callback; exchanges the code, checks guild membership, then `303 /register/complete` or `/login?notice=…` |
| GET | `/register/complete` | Username form from the signed ticket; without a valid ticket `303 /register?notice=registration-expired` |
| POST | `/register/complete` | Create the account; `303 /` (approved + signed in) or `303 /login?notice=registration-pending`; `409`/`422` re-render the form |
| POST | `/admin/users/:id/approve`, `/api/v1/users/:id/approve` | Administrator approval of a pending account; one audit event per call |
| POST | `/admin/users/:id/withdraw-approval`, `/api/v1/users/:id/withdraw-approval` | Return an approved account to pending; every session is revoked |
| POST | `/admin/users/:id/discord/unlink` | HTML form adapter for the administrative Discord unlink; blocked for a passwordless account or an out-of-reach target |
| DELETE | `/api/v1/users/:id/discord` | Unlink Discord from another account through the JSON API; same rank ceiling and `409 password_required` rule |
| POST | `/admin/users/:id/discord/message` | Queue one manual Discord DM to a linked, in-reach account; CSRF; `422` bounds, `409` form expiry, `429` actor limit, `503` bounded enqueue failure |
| POST | `/admin/notifications/:id/retry` | Requeue one `Failed` notification before its expiry; CSRF; follows the subject screen's authority |
| POST | `/admin/settings/discord/check` | Administrator read-only bot check (`GET /users/@me`, `GET /guilds/{guildId}`); never sends a message |
| POST | `/account/discord/unlink` | HTML form adapter that unlinks Discord |
| GET | `/api/v1/me/discord` | The account's linked Discord identity (`linked`, name, date) |
| DELETE | `/api/v1/me/discord` | Unlink Discord from the signed-in account; `409 password_required` while the account has no password |
| GET | `/admin/settings` | Administrator settings screen |
| GET | `/api/v1/settings` | Redacted settings JSON; secrets never returned |
| PUT/POST | `/api/v1/settings` | Validate and persist settings; POST is the HTML form adapter for PUT |
| GET | `/branding/logo` | Public guild logo image on a versioned, cacheable URL; `404` when no logo is stored |
| POST | `/admin/settings/branding/logo` | Administrator multipart logo upload (PNG/JPEG/WebP, ≤ 8 MB); replaces the stored file and `303`s to `/admin/settings?branding=…` |
| POST | `/admin/settings/branding/logo/remove` | Administrator logo removal; deletes the file and `303`s to `/admin/settings?branding=removed` |
| POST | `/admin/settings/opendkp/refresh` | Administrator manual OpenDKP roster refresh; CSRF-protected and throttled |
| GET | `/admin/opendkp/characters` | Officer/Administrator cached OpenDKP character list with claim/Discord mapping, search, filters and sorts |
| POST | `/admin/opendkp/characters/refresh` | Officer/Administrator manual OpenDKP roster refresh from the character list; same shared action as Settings |
| GET | `/admin/imports` | Import history and upload form |
| GET | `/admin/imports/:batchID` | Batch review page; read-only for terminal batches |
| GET | `/api/v1/imports` | Recent batches (`limit`, `beforeId`) |
| POST | `/api/v1/imports` | Multipart upload of `InventoryExport.txt`; JSON by default or `303` for HTML |
| GET | `/api/v1/imports/:batchID` | Batch status, counts, hash and failure reason |
| GET | `/api/v1/imports/:batchID/locations` | Selector generated from distinct normalized `LocationGroup` values |
| GET | `/api/v1/imports/:batchID/rows` | Paged staged rows (`locationGroup`, `selected`, `q`, `page`, `pageSize`) |
| GET | `/api/v1/imports/:batchID/row-ids` | All staged IDs, optionally for one `LocationGroup` |
| GET/PUT | `/api/v1/imports/:batchID/selection` | Read or fully replace the persisted selection |
| GET | `/api/v1/imports/:batchID/summary` | Unit-aware selected totals and spell preview |
| POST | `/api/v1/imports/:batchID/commit` | Atomically write the persisted selection to `GuildBankItems` |

Every response carries `X-Request-ID`; logs include the same ID. JSON errors
use `{"error":{"code","message","fields","request_id"}}`. Admin API requests
without a session return `401`; admin HTML requests redirect to `/login`.

## Development

```bash
make test        # unit and API tests, including migrations and security flows
make test-race   # race detector (requires CGO_ENABLED=1 and a C toolchain; CI does this)
make vet
make lint        # gofmt check + go vet
make build
docker build -t guildbank:dev .
docker compose config
```

The Phase 1 tests cover schema migration and rollback, setup atomicity, bcrypt,
session hashing/expiry/disabled accounts, login failure parity and lockout,
CSRF rejection, default-deny routes, secure cookie flags, secret redaction and
settings validation. The four-step flow was also exercised against the Compose
topology with a live MariaDB 11.4 instance.

Phase 3 adds the parser golden test for the 548-line sample, natural-sort and
`LocationGroup` normalization tests, commit-plan quantity/merge tests, and
handler tests for multipart CSRF, upload, selection and rendered import pages.
Phase 4 adds filter/availability/EQResource unit tests, repository predicate and
allowlist tests, public JSON/HTML contract tests, forbidden-field and XSS tests,
and the live Compose public list/detail/restart/outage/recovery checks. Phase 3
and Phase 4 workflows have been executed against Compose MariaDB 11.4; see
`Docs/ProjectStatus.md` §1.5.1 and `Docs/Phase4Validation.md`.

The full Items metadata test is opt-in because it requires the provisioned
144,712-row source. Set `GUILDBANK_INTEGRATION=1` and the
`GUILDBANK_TEST_MARIADB_HOST`, `_PORT`, `_DATABASE`, `_USERNAME` and `_PASSWORD`
values, then run `go test ./internal/integration -run ItemMetadataIntegration -v`.
Normal `go test ./...` skips it. The test is read-only.

The Phase 4 inventory benchmark is also opt-in and refuses to run unless the
database is the disposable `GuildBankPhase4Perf` schema. Provision that schema,
set `GUILDBANK_PHASE4_PERF=1` plus the same `GUILDBANK_TEST_MARIADB_*` values,
then run `go test ./internal/integration -run Phase4PublicInventoryPerformance -v`.
Set `GUILDBANK_PHASE4_PERF_ROWS=1000000` for the stress run; the default is
250,000 active rows plus 10% deleted noise. Results are recorded in
`Docs/Phase4Validation.md`.

Legacy item rows written before the QTY-01 change can be folded into one stack
with the owner-run maintenance command. Always rehearse with `-dry-run` first;
the command migrates and backfills as usual, prints the group/absorbed/unit
counts in the log, and exits without serving HTTP:

```sh
guildbank -consolidate-items -dry-run
guildbank -consolidate-items -consolidate-actor <operator>
```

The survivor is the lowest ID, quantities are summed, absorbed rows are soft
deleted with `ConsolidatedInto` and audit rows, and a second run is a no-op.
See `Docs/ItemQuantityModelImplementation.md`.

Layer boundaries are enforced by tests: `internal/api` and `internal/web`
fail the build if they import `internal/repository`.

The directory map and design decisions are documented in
[`Docs/ProjectStructure.md`](Docs/ProjectStructure.md).