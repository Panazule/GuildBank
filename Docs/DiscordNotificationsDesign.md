# Discord Notifications and Direct Messages — Design

| Field | Value |
|---|---|
| Document ID | DN-001 |
| Status | **Design only — nothing in this document is implemented.** No code, migration, table, configuration or deployment change accompanies it. |
| Revision | 3 (2026-11-30) — notification enqueue is best-effort; architecture unchanged |
| Scope | Phase 1: request-approved DM, request-denied DM, officer-initiated DM, delivery status, retry and audit |
| Builds on | `internal/service/discord.go`, `internal/service/request.go`, `internal/service/admin_request.go`, `internal/platform/discord/client.go`, `internal/repository/sqlite/discord.go`, `internal/repository/mariadb/request.go`, the MariaDB `Audit` table, the account-detail and request-detail pages, and the existing single-container Unraid deployment |
| Non-goals | Slash commands, Discord inventory browsing, request creation from Discord, role synchronization, account reassignment, moderation, attachments, channel notifications, user notification preferences, and implementation of any kind |

> **Design boundary.** The SQL, settings, routes, UI layouts and component names below are recommendations, not a change set. No migration is created by this document. The next additive guild-store migration is referred to as `0010_discord_notification.sql`, and the SQLite settings seed as `0007_discord_notification_settings.sql`, so implementation has stable names; neither file exists.

---

## 0. Summary of recommendations

| # | Question | Recommendation | Section |
|---|---|---|---|
| 1 | Integrated or standalone bot | **Integrated worker inside the GuildBank process, using a separately registered Discord bot application and Discord's REST API only.** No second container and no gateway connection. | §4.1 |
| 2 | Delivery model | **MariaDB notification queue plus an in-process background worker.** The decision commits first; the notification intent is written best-effort afterwards in its own short transaction; Discord is contacted only after that. A notification failure never blocks a decision. | §4.2 |
| 3 | Queue store | **MariaDB**, beside `InventoryRequest` and `Audit`. SQLite remains the identity store; its Discord columns are read at delivery time, never used as a second queue. | §4.3 |
| 4 | Recipient binding | Queue a notification intent for a member account, then resolve the **current** Discord link at delivery. A link must have existed at or before the notification's `EventAt` — the request's `DecidedAt`, not the enqueue time; otherwise the row is skipped. This prevents “linked later” and “relinked to someone else” sends. | §6.8 |
| 5 | Reliability | At-least-once with a bounded retry ladder, a 24-hour expiry, terminal failure classification and an officer-visible retry. Exactly-once delivery is not promised because Discord has no idempotency key for message creation. | §6 |
| 6 | Manual DM placement | A labelled **Send Discord message** disclosure inside the existing Discord Status section on `/admin/users/:id`. The label is primary; an envelope glyph is decorative only. No arbitrary Discord ID entry. | §8 |
| 7 | Audit | Record `NOTIFICATION_QUEUED`, `NOTIFICATION_SENT`, `NOTIFICATION_FAILED`, `NOTIFICATION_SKIPPED`, `NOTIFICATION_REQUEUED` and `NOTIFICATION_ENQUEUE_FAILED`. Store metadata and bounded error codes, never the full message body. | §9 |
| 8 | Deployment | One container, no new port, no inbound Discord traffic. The app needs outbound HTTPS to `discord.com`; the bot must be invited to the configured guild. Bot credentials live in `Settings` as a secret. | §11 |
| 9 | Default state | **Off.** `DiscordNotificationsEnabled=false` until an Administrator supplies a bot application ID, bot token and guild ID. | §5.3 |
| 10 | Public requests | **No DM.** A public request has no linked GuildBank account; its `ContactDiscord` handle remains an officer-facing contact value, not an addressable Discord user. | §6.8 |

### 0.1 Deliverable map

| Requested item | Where it is covered |
|---|---|
| 1. Executive summary | §1 |
| 2. Requirements | §2 (with current-state constraints in §3) |
| 3. Architecture recommendation | §4.1–§4.3 |
| 4. Notification flow diagrams | §4.4–§4.7, plus the eligibility algorithm in §6.8 |
| 5. Data model recommendations | §5 |
| 6. Reliability and retry strategy | §6 |
| 7. Security considerations | §7 |
| 8. Administrative UX design | §8 |
| 9. Audit history recommendations | §9 |
| 10. Future expansion considerations | §10 and §12 |
| 11. Open questions and risks | §13 |

### 0.2 Revision 2 — accepted review refinements

The approved architecture is unchanged: integrated worker, separate bot application, REST-only Discord access, a MariaDB notification queue, SQLite identity re-validation, existing audit table, no new container or inbound port. Revision 2 applied the following corrections and simplifications. One of them — R2's rule that a failed queue insert aborts the decision — is superseded by Revision 3 (§0.3); the row is kept and annotated so the record of what was decided stays readable.

| # | Change | Where |
|---|---|---|
| R1 | `EventAt` becomes the authoritative event-time anchor. It is the request's `DecidedAt` for approvals/denials and the submission time for manual messages. `CreatedAt` remains enqueue time. | §5.1, §6.8 |
| R2 | Failure policy is split explicitly: Discord delivery failures are asynchronous and never block decisions; a local MariaDB queue-insert failure aborts the business transaction exactly like an audit-insert failure. **Superseded in part by R15/R16 (§0.3): the queue-insert half no longer aborts the decision.** | §2.2, §4.5, §6.1, §14.4 |
| R3 | Manual messages gain a per-form nonce and a deterministic `DedupeKey`, making double-submit and browser retry idempotent. | §4.6, §5.1, §6.1, §8.2 |
| R4 | SQLite `not found`/disabled/unlinked outcomes are terminal `Skipped`; SQLite unavailable/read failures are transient and never consume a delivery attempt. | §6.8 |
| R5 | A `401` pauses only the worker, leaves rows `Pending`, consumes no attempt, and clears automatically after a bounded re-check once the token is corrected. | §6.3, §8.4 |
| R6 | Lease fields and stale-lease sweeps are removed. One worker claims one row, sets `Sending`, and startup resets any `Sending` rows to `Pending`. `SKIP LOCKED` remains as a cheap double-claim guard. | §5.1, §6.2 |
| R7 | Retry is a shorter fixed ladder with no jitter; 24-hour expiry, terminal classification, 429 handling and the 401 pause remain. Requeue never extends `ExpiresAt`. | §6.3 |
| R8 | Retention is a code constant, not a setting. `DiscordNotificationRetentionDays` is removed. Purge runs at startup and every 24 hours over terminal rows only. | §5.3, §5.5, §6.4 |
| R9 | `messageSha256` is removed. Audit keeps `messageLength` only. | §9.1, §9.2 |
| R10 | Manual-message throttling is one process-local limiter of 5 messages per actor per hour. Per-recipient and layered limits are removed. | §7.4 |
| R11 | Optional notification list/detail APIs and their JSON manual/retry twins are removed from Phase 1. Only the two HTML form actions and the existing settings route remain. | §8.5 |
| R12 | Terminology is `MANUAL_MESSAGE` and `method=manual`. `ADMIN_MESSAGE` and `method=administrator` are removed. | §4.6, §5.1, §9.1 |
| R13 | The enqueue gate uses the full ready predicate. Settings save per-field only; readiness is derived, not enforced by cross-field rejection. | §5.3, §8.4 |
| R14 | `Check bot` validates the token and guild membership with `GET /users/@me` and `GET /guilds/{guildId}`. | §6.6, §8.4 |

### 0.3 Revision 3 — notification enqueue is best-effort

Revision 2 made the notification intent part of the decision transaction, so a failed queue insert rolled the approval or denial back. That gave exact atomicity between the decision and its intent, but it also made inventory issuance depend on the notification subsystem's ability to write: a revoked table grant, a missing table after a partial migration, a changed constraint, or a full disk on `DiscordNotification` would stop officers from issuing stock. For a guild bank that is the wrong trade. Revision 3 reverses that half of R2.

| # | Change | Where |
|---|---|---|
| R15 | The decision transaction commits the inventory movement, the request state and the `REQUEST_COMPLETED` / `REQUEST_DENIED` audit row. The notification intent is written immediately afterwards in its own short transaction. Its failure never rolls the decision back and never changes the officer's response. | §2.2, §4.5, §6.1, §14.4 |
| R16 | A failed enqueue is logged with a bounded code and the correlation ID, and audited as `NOTIFICATION_ENQUEUE_FAILED` when the database will accept that insert. Nothing is backfilled, retried or reconciled; the member's in-app request state remains authoritative and an officer may send a manual message instead. | §4.5, §6.1, §8.3, §9.1, §9.4 |

What is preserved: the `REQUEST_*` audit row is still written inside the decision transaction, and an audit failure there still rolls the decision back. Delivery semantics, retry ladder, expiry, dedupe keys, the event-time link rule and the audit taxonomy are unchanged. What is given up: the design no longer claims that a committed decision has exactly one notification intent. It claims that a committed decision is authoritative, and that its notification is attempted exactly once, best effort.

Two consequences are accepted deliberately and stated here so they are not rediscovered as surprises:

- **A notification can be lost permanently.** If the enqueue transaction fails, no row exists, so nothing will ever deliver or retry it. There is no outbox reconciliation, no dead-letter queue and no backfill job in this design.
- **The officer's page may be the only lasting evidence.** When the queue insert fails the request detail page states that no notification could be queued, because the audit history it already loads carries the `NOTIFICATION_ENQUEUE_FAILED` entry.

---



## 1. Executive summary

GuildBank already knows which application accounts have a Discord identity. `Users.DiscordUserID`, `Users.DiscordUserName` and `Users.DiscordLinkedAt` are authoritative, uniqueness is enforced, and the account-detail page already displays and administers the link. The request workflow is also in place: a member request can be approved and issued, or denied, and each decision writes an append-only audit row in MariaDB.

Phase 1 adds a narrow delivery capability on top of those facts:

1. an approval of a **member** request creates one Discord DM notification;
2. a denial of a **member** request creates one Discord DM notification;
3. an Officer or Administrator can send a free-text DM from the account-detail page;
4. every notification has a visible status, bounded retry and an audit trail.

The recommended architecture is deliberately small. GuildBank gains a Discord **bot client** that uses only Discord's HTTPS REST API. It does not open a gateway WebSocket, does not accept interactions, does not need a public callback, and does not need a second service. The bot is a separate Discord *application registration* with its own token, so a compromised OAuth client secret cannot send messages and a compromised bot token cannot sign users in.

Delivery is decoupled from Discord availability, and the notification queue is decoupled from the decision. An approval or denial commits its inventory/request changes and its existing audit row in one MariaDB transaction; that transaction is the authoritative business record. The notification intent is then written in a second, short transaction. A background worker in the same process claims one due row, re-reads the current Discord link from SQLite, sends the message outside any database transaction, and records the outcome. A Discord outage delays DMs; a failure to write the notification row loses that one intent; neither delays an officer's approval, rolls back inventory, nor changes the officer's response.

The notification row carries both `EventAt` and `CreatedAt`. `EventAt` is the request's `DecidedAt` for approvals and denials, and the submission time for manual messages. It is the timestamp used by the “was the account linked when this happened?” rule. `CreatedAt` is only when the queue row was written. For a normal decision the two are seconds apart; after a retry or replay the distinction matters, and using enqueue time would let a member who linked Discord later receive an old decision notification.

The failure policy is stated once here for the whole document: **the decision and its own audit row are the business commit; the notification intent is a best-effort side effect that never blocks or reverses that commit.** Three failures are kept distinct. A failed `REQUEST_COMPLETED` / `REQUEST_DENIED` audit insert rolls the decision back, exactly as today. A failure to persist the notification intent is logged, audited when the database will accept it, and ignored by the request path. A Discord delivery failure is handled asynchronously by the worker. GuildBank would rather have a recorded approval with no DM than an approval an officer cannot perform.

The design keeps the queue in MariaDB rather than SQLite. MariaDB already holds the request, its audit trail and the backup that contains them; it already provides row locking and a bounded purge path; and the queue is guild-operational state, not identity. SQLite remains the right home for the Discord identity itself. Revision 3 means the queue no longer claims an atomic boundary with the decision — that guarantee is traded for availability (§0.3) — but it is still the single store an operator backs up, inspects and restores as one unit.

Phase 1 keeps administration inside existing screens. The account-detail page gains the manual-message form and recent account notification status; the request-detail page gains the notification status for that request. A central notification operations page is intentionally deferred to the diagnostics phase.

---

## 2. Requirements

### 2.1 Functional requirements

| ID | Requirement |
|---|---|
| FR-1 | When a **member** request is approved, attempt to queue one DM to the requester's linked Discord identity containing the item name, the request character name, the issued quantity and the officer note when present. The attempt is best effort; failing to persist it never fails, delays beyond one short write, or rolls back the approval. |
| FR-2 | When a **member** request is denied, attempt to queue one DM containing the item name, the requested quantity and the denial reason. The same best-effort rule applies. |
| FR-3 | Permit an Officer or Administrator who can administer the target account to queue one free-text DM from the account-detail page. |
| FR-4 | Never send a request DM for a public request, because no linked application account exists. |
| FR-5 | Show a notification's current state on the request detail page and recent notification state on the account detail page. |
| FR-6 | Retry transient failures automatically with bounded backoff and allow an officer to retry a terminally failed notification. |
| FR-7 | Audit queueing, delivery, terminal failure, skipping and manual requeue. |
| FR-8 | Keep notification configuration, queue state and delivery diagnostics available to the roles that already own the related screen: Officers for request/account operations, Administrators for Settings. |
| FR-9 | Allow the feature to be fully disabled without affecting Discord sign-in, Discord linking, request decisions or account administration. |
| FR-10 | Preserve existing security rules: CSRF on every state-changing request, rank ceiling for account actions, no arbitrary Discord-user targeting, and secret redaction. |

### 2.2 Non-functional requirements

| ID | Requirement |
|---|---|
| NFR-1 | Discord API unavailability, timeout, rate limiting, invalid credentials or 5xx responses must not fail or delay an approval or denial, and must not fail a manual-message POST after its intent is committed. Those outcomes are handled by the asynchronous worker. |
| NFR-2 | A committed notification intent must survive process restart, container replacement and MariaDB reconnect. |
| NFR-3 | Delivery must be at-least-once; duplicate delivery after a crash is accepted and documented rather than hidden. |
| NFR-4 | The feature must add no container, no inbound port, no public webhook and no Discord gateway connection. |
| NFR-5 | No bot token, OAuth token or message body may appear in logs, API responses or audit JSON. |
| NFR-6 | The design must be additive: no existing table is rebuilt and no existing request, audit or identity behaviour changes when notifications are off. |
| NFR-7 | Stored message content must be bounded and validated before queueing; provider error text must never be persisted or rendered. |
| NFR-8 | The feature must remain operable on the existing Unraid/Docker deployment and be backed up by the existing MariaDB and `/config` procedures. |
| NFR-9 | The request decision is authoritative and must remain available when the notification subsystem is not. The notification intent is written after the decision commits, in its own transaction. A failure to persist it (other than a duplicate `DedupeKey`, which is an idempotent success) is logged and audited when possible and never aborts or alters the decision or the officer's response. |
| NFR-10 | Notification persistence is best effort; the decision's own `REQUEST_COMPLETED` / `REQUEST_DENIED` audit row is not. An audit failure there rolls the decision back, so the existing request/audit contract is preserved unchanged. |

### 2.3 Explicit non-goals

- Slash commands, buttons, modals or any Discord interaction endpoint.
- Reading inventory or creating requests from Discord.
- Discord role synchronization, guild membership enforcement, moderation, kicks or bans.
- Reassigning or linking a Discord identity on another account.
- Attachments, embeds, components, polls, threads or channel messages.
- Per-user notification preferences or opt-out screens in Phase 1.
- A general-purpose messaging or chat feature.

---

## 3. Current state and design constraints

| Area | Current fact | Consequence for this design |
|---|---|---|
| Process | One static Go binary, one `guildbank` container, one HTTP listener, graceful ten-second shutdown. | The worker belongs in `platform/app` and must use the same context and shutdown path. |
| Identity store | SQLite owns `Users`, `Settings`, `Sessions` and `UserCharacters`, including the three Discord identity columns and the unique Discord-ID index. | Discord identities are read from SQLite at delivery time. MariaDB must not duplicate the identity table. |
| Discord linking | `internal/service/discord.go` reads/writes the identity, refuses a duplicate Discord ID, refuses passwordless unlink, and audits `DISCORD_LINKED` / `DISCORD_UNLINKED`. | Notifications must never loosen the unlink lockout rule or change the link workflow. |
| Discord transport | `internal/platform/discord/client.go` is a bounded OAuth client: 10-second timeout, 1 MiB response cap, 512-byte error excerpt. It uses OAuth bearer tokens for `/users/@me`. | A **new** bot client is required; an OAuth `identify` token cannot send messages. Reuse the bounded-client shape. |
| Requests | `InventoryRequest` is in MariaDB with immutable item/quantity/requester snapshots, `RequesterUserID`, `CharacterName`, `DecisionNote`, `DecidedAt`, `CorrelationID` and guarded Pending transitions. | `DecidedAt` is the authoritative event time for the link rule; the decision already has everything needed to render a message without joining inventory again. |
| Approval | `ApproveRequest` locks the request then the lot, issues stock, completes the request and writes `REQUEST_COMPLETED` in one transaction. | That transaction is the whole business commit. The notification intent is attempted after it commits, and no Discord call occurs on either path. |
| Denial | `DenyRequest` locks the request, writes `REQUEST_DENIED` and never touches inventory. | The denial reason is mandatory and becomes the DM's officer note. |
| Audit | MariaDB `Audit` is append-only with `EventType`, `TableName`, `RecordID`, `OldValues`, `NewValues`, `CorrelationID` and `SourceIP`; the audit viewer already supports role scoping. | Notification transitions should use the same audit table and correlation ID, not a second event log. |
| Authorization | `Member < Officer < Admin`; account administration uses `CanManageUsers()` plus `CanManageRole(target)`; request decisions are Officer work. | Manual DMs follow the account rank ceiling. Retry follows the screen's existing authority. |
| Deployment | Unraid/Docker, one `/config` volume, operator-owned MariaDB, outbound Discord HTTPS already required for OAuth. | No new container, volume or port. One new MariaDB table and a few settings are the only operational additions. |
| Defaults | Discord OAuth is off by default; the account page still shows stored links when OAuth is disabled. | Notifications are independent of OAuth and also default off. Existing links remain visible when either feature is off. |

### 3.1 Why the obvious shortcuts are rejected

| Shortcut | Why it is not acceptable |
|---|---|
| Send the DM inside `ApproveRequest` | A Discord timeout would hold a MariaDB transaction, worsen lock contention and could roll back a completed issue. A retry could send twice. |
| Abort the decision when the notification intent cannot be stored | It couples inventory issuance to the notification subsystem's schema, grants, constraints and disk. A guild that cannot approve a request because a DM row would not insert has its priorities backwards: the decision is the business event, the notification is an optional courtesy. The failure is recorded and surfaced, not made fatal. |
| Fire a goroutine from the handler after the response | A process restart loses the intent; there is no durable retry or audit. |
| Store the queue in SQLite | It would split one workflow across two stores with two backup stories and two locking domains. It also would not make delivery more reliable: after Revision 3 the enqueue is best effort in either store. |
| Reuse the OAuth access token | Linking requests only `identify`; that token cannot send messages, is short-lived and is deliberately never persisted. |
| Store a Discord ID in MariaDB and send to it later | The user may have unlinked or relinked. Recipient eligibility must be re-read from the identity store at delivery. |
| Make notifications a hard `/readyz` dependency | A Discord outage would mark the whole guild bank unhealthy. Notifications are useful but not part of inventory correctness. |

---

## 4. Architecture recommendation

### 4.1 Integrated bot versus standalone bot

**Recommendation: integrated runtime, separately registered Discord bot application.**

The word “bot” hides two separate decisions:

1. **Where the code runs.** Recommend inside the existing GuildBank process.
2. **Which Discord application owns the bot token.** Recommend a separate Discord application from the OAuth login/linking application.

The worker is a normal service in `internal/service`, backed by a narrow `NotificationStore` interface and a `DiscordBotAPI` interface. `internal/platform/app` constructs it and starts one goroutine. It uses the existing MariaDB pool and the existing SQLite identity methods. It does not listen on a port, accept Discord interactions or hold a gateway connection.

| Option | Assessment |
|---|---|
| **A. Integrated worker in the GuildBank process (recommended)** | One image, one container, one `/config`, one log stream, one shutdown path, no new credentials exchange between services. The bot token can be read from `Settings` and rotated without redeploying. The process already has both stores. |
| B. Separate bot process/container | Adds a deployment unit, a second configuration surface, a second database client and a second failure domain. It must authenticate to GuildBank or share MariaDB and SQLite, increasing operational and security complexity for no Phase 1 benefit. The app is explicitly single-instance. |
| C. Gateway bot with WebSocket | Adds intents, reconnect state, heartbeat handling and a long-lived outbound socket. Phase 1 never needs to receive Discord events, so the gateway is pure cost. |
| D. Reuse the OAuth application as the bot | Works technically, but couples login/linking credentials to message-sending authority. A leaked bot token then belongs to the same application that signs users in. Separation is cheap and limits blast radius. |

The bot still needs a Discord **application registration** and a bot user. The application is separate; the runtime is integrated. This is not a contradiction: it is the smallest operational footprint with the narrowest credential scope.

**Bot invite shape.** GuildBank does not choose the bot's scopes or permissions. It links the bot application ID to Discord's own install URL and lets the Developer Portal's **Installation** page decide. Invite the bot to the configured guild from that page with the `bot` scope, no privileged intents and no guild permission; Phase 1 needs no slash commands, so `applications.commands` is not required either. Discord allows a bot that shares a guild with a user to open a DM with that user. If the deployment prefers an explicit minimal permission, `Send Messages` is sufficient, but channel permissions are not what authorizes a DM. The bot must be a member of the guild identified by the existing `DiscordGuildId`; otherwise DM creation may fail with `403`.

### 4.2 Notification delivery model

**Recommendation: durable MariaDB queue with an in-process background worker, written best-effort after the decision commits.**

| Model | Assessment |
|---|---|
| Immediate delivery in the request path | Rejected. It couples inventory approval latency and transaction duration to Discord, makes an external outage a request failure, and gives no durable retry. |
| In-memory queue / goroutine | Rejected. Restart, container replacement or panic loses the notification. There is no audit of what was attempted. |
| Durable queue with an in-process worker (recommended) | The intent is written immediately after the business event commits, in its own transaction. Delivery is retried independently. Neither a Discord outage nor a queue-write failure affects the request. |
| External job system | Rejected for Phase 1. It adds a broker, deployment unit and operational runbook disproportionate to one guild's volume. MariaDB already provides row locking and durability. |

The queue is deliberately **not** a transactional outbox in the strict sense, and the design no longer calls it one. The decision commits first; the intent is then inserted in its own short transaction and only then processed. That gives up atomicity between decision and intent in exchange for a decision path that cannot be blocked by notification persistence. The worker is woken by an in-process channel for low latency and also polls on a fixed interval so a missed wake-up or restart cannot strand a row.

### 4.3 Data storage recommendation

**Recommendation: the queue lives in MariaDB; identity stays in SQLite.**

| Store | What belongs there | Why |
|---|---|---|
| **MariaDB `DiscordNotification`** | Notification intent, rendered message snapshot, recipient account ID, `EventAt`, status, attempts, next attempt, bounded error code, Discord message ID, correlation ID. | Written immediately after the `InventoryRequest` decision commits; same store, same backup, same row-level locking; durable across restarts. The process is single-instance by design; `SKIP LOCKED` is retained only as a cheap guard against an accidental second claim. |
| SQLite `Users.Discord*` | The authoritative current identity. | Already exists, already unique, already administered. No duplicate identity table. Read at delivery time. |
| Existing `Audit` | Immutable event history. | Audit is append-only and has no mutable status. It cannot act as a work queue. |
| Existing `InventoryRequest` | Request state and snapshots. | Correct source for the message text at decision time, but it has no delivery state and must not be overloaded with one. |

SQLite is a valid queue store in isolation, but wrong for this workflow. A SQLite queue would need a best-effort insert after the MariaDB commit — which is exactly the model this revision adopts — yet it would put guild-operational state in the identity store, split the backup and restore story across two files, and add a second locking domain beside a store that already assumes a single writer. Its only remaining advantage, keeping the queue next to the identity, is worth nothing here: the queue holds account IDs, not identities.

Storing only `RecipientUserID` in MariaDB also avoids copying Discord identities into the guild store. The identity is resolved from SQLite when the worker is ready to send, so an unlink or relink is observed before any message leaves.

### 4.4 Component diagram

```text
                         +-------------------------------------------+
                         | GuildBank process                         |
                         |                                           |
  Officer browser ------>| API / HTML handlers                       |
                         |   |                                       |
                         |   +--> AdminInventoryService ---------+   |
                         |   |      approve / deny              |   |
                         |   |                                  v   |
                         |   |   1. MariaDB transaction (authoritative)
                         |   |      - InventoryRequest
                         |   |      - InventoryMovement
                         |   |      - Audit REQUEST_COMPLETED/DENIED
                         |   |      COMMIT
                         |   |                                  |
                         |   +--> NotificationService <---------+
                         |   |   2. best-effort enqueue (own short transaction)
                         |   |      - DiscordNotification
                         |   |      - Audit NOTIFICATION_QUEUED
                         |   |      failure: bounded log + best-effort
                         |   |      NOTIFICATION_ENQUEUE_FAILED audit;
                         |   |      never an error to the caller
                         |          manual enqueue / reads / retry
                         |          |
                         |          v
                         |     DiscordNotificationWorker (1 goroutine)
                         |          | claim one due row (SKIP LOCKED guard)
                         |          | read user + Discord identity (SQLite)
                         |          | send via HTTPS (outside tx)
                         |          +--> platform/discord BotClient
                         |          |       POST /users/@me/channels
                         |          |       POST /channels/{id}/messages
                         |          v
                         |     MariaDB status + Audit
                         +-------------------------------------------+
                                           |
                                           | outbound HTTPS 443
                                           v
                                  discord.com/api/v10
```

No inbound Discord connection exists. The browser never talks to Discord for notification delivery.

### 4.5 Request decision flow

```text
Officer POST /admin/requests/{id}/approve
  |
  v
AdminInventoryService.ApproveRequest
  BEGIN MariaDB                                   <- authoritative
    lock InventoryRequest
    lock GuildBankItems
    write ISSUE movement
    complete InventoryRequest
    INSERT Audit REQUEST_COMPLETED
  COMMIT
  |
  +--> if notificationsReady() and RequesterUserID is present:   <- best effort
         render message from request snapshots + issued quantity + officer note
         BEGIN MariaDB (separate, short)
           INSERT DiscordNotification (Pending, EventAt=request.DecidedAt,
                                       CreatedAt=now,
                                       dedupe key request:{id}:approved)
           INSERT Audit NOTIFICATION_QUEUED
         COMMIT
         on success: non-blocking worker wake-up
         on failure: bounded log + best-effort
                     Audit NOTIFICATION_ENQUEUE_FAILED
                     (no rollback, no error to the caller)
  |
  v
HTTP 303 to the request detail page
```

Denial is the same shape without the inventory movement:

```text
Officer POST /admin/requests/{id}/deny
  BEGIN MariaDB                                   <- authoritative
    lock InventoryRequest
    set Denied + DecisionNote
    INSERT Audit REQUEST_DENIED
  COMMIT
  |
  +--> if notificationsReady() and member:        <- best effort
         render denial message
         BEGIN MariaDB (separate, short)
           INSERT DiscordNotification (Pending, EventAt=request.DecidedAt,
                                       CreatedAt=now, dedupe key request:{id}:denied)
           INSERT Audit NOTIFICATION_QUEUED
         COMMIT
         on success: non-blocking worker wake-up
         on failure: bounded log + best-effort NOTIFICATION_ENQUEUE_FAILED audit
```

**Discord is never contacted while a database transaction is open.** Every possible failure has exactly one home, and none of them is the officer's decision.

| Event | Outcome | Effect on the decision |
|---|---|---|
| Notification insert succeeds | Queue row `Pending` plus its `NOTIFICATION_QUEUED` audit commit together in the short enqueue transaction; the worker is woken. | None. The decision was already committed. |
| Notification insert fails (revoked grant, missing table, constraint change, disk full, deadlock) | No queue row and no `NOTIFICATION_QUEUED`. The enqueue transaction rolls back as a unit; a bounded error is logged with the correlation ID and a best-effort `NOTIFICATION_ENQUEUE_FAILED` audit is attempted in its own transaction. | None. No rollback, no error returned, response unchanged. |
| Decision audit insert succeeds | `REQUEST_COMPLETED` / `REQUEST_DENIED` is durable with the decision. | The normal path. |
| Decision audit insert fails | The decision transaction rolls back: inventory movement, request state and audit are all undone. | The decision does not happen. This is the pre-existing audit guarantee and it is unchanged. |
| Discord delivery fails | The worker retries, pauses, expires or fails the row per §6.3 and §6.4. | None. |
| Feature disabled, or the full ready predicate is false | No insert is attempted. | None; the decision path is exactly as today. |

A duplicate `DedupeKey` is not a failure: it means the intent already exists after a retried handler or a replayed form, so the enqueue reports success and writes no second audit row.

Two rules follow, and neither is negotiable. **The business commit is the decision plus its own audit row.** **The notification intent is a best-effort write that can be lost, and losing it is never a reason to refuse an approval, a denial or an issuance.**

### 4.6 Manual message flow

```text
Officer opens GET /admin/users/{id}
  -> Discord Status section reads SQLite identity, queue status (best effort)

Officer submits POST /admin/users/{id}/discord/message
  -> CSRF + session + Officer group
  -> NotificationService.SendManual
       require notificationsReady()
       re-read target user from SQLite
       require actor.CanManageUsers()
       require actor.CanManageRole(target.Role())
       require target linked
       validate nonce 16..64 URL-safe characters
       validate message 1..1500 characters
       enforce 5 manual messages per actor per rolling hour
       DedupeKey = manual:{actorID}:{targetID}:{nonce}
       BEGIN MariaDB
         INSERT DiscordNotification (MANUAL_MESSAGE, Pending,
                                     EventAt=now, CreatedAt=now)
         INSERT Audit NOTIFICATION_QUEUED (method=manual, messageLength)
       COMMIT
         duplicate DedupeKey + identical message -> "already queued", no second audit
         duplicate DedupeKey + different message -> 409 form_expired, no insert
         insert failure -> bounded form error; nothing was queued;
                           best-effort NOTIFICATION_ENQUEUE_FAILED audit
  -> non-blocking worker wake-up (success only)
  -> 303 /admin/users/{id}?notice=discord-message-queued
     (or ?notice=discord-message-already-queued)

Worker -> same delivery path
```

The nonce is generated server-side when the form is rendered (128 random bits, base64url) and submitted as a hidden field. It is not a security token; its only job is to make one rendered form idempotent. A double-click, a browser retry after a lost response, and a resubmitted page all carry the same nonce and therefore the same `DedupeKey`, so the unique index admits one row. Reusing a nonce with different text is rejected rather than silently sending the earlier text.

The manual action does not wait for Discord and does not report “sent”. It reports **queued**, because that is the only fact the transaction proves. The account page then shows the row's current status.

**The manual path is the deliberate exception to the best-effort rule.** For a request decision the notification is a side effect of a business action; for a manual message it *is* the operation. If the queue insert fails there, the officer's POST fails with a bounded form error and nothing is committed, because there is no business action to protect and reporting “queued” for a message that was never queued would be a lie. The form nonce makes the retry idempotent, and the attempt is recorded by a best-effort `NOTIFICATION_ENQUEUE_FAILED` audit. The asymmetry is intentional: availability matters where a decision is blocked, honesty matters where the message is the whole request.

### 4.7 Worker state machine

```text
                 +-------------------------------+
                 |                               |
                 v                               |
  [Pending] --claim--> [Sending] --success--> [Sent]
     |  ^                  |
     |  |                  +--transient--> [Pending] (NextAttemptAt)
     |  |                  |
     |  |                  +--permanent--> [Failed]
     |  |                  |
     |  |                  +--precondition--> [Skipped]
      |  |                  |
      |  |                  +--401--> [Pending] (worker paused, attempt not counted)
     |  |
     |  +--manual requeue (Failed only, before ExpiresAt)----------------+
     |
     +--expires_at reached--> [Expired]

  Any Sending row at startup -> Pending (process restart recovery)
```

| State | Meaning | Terminal |
|---|---|---|
| `Pending` | Intent is durable and eligible to be claimed when `NextAttemptAt` is due. Also used while a transient SQLite read failure is backing off. | No |
| `Sending` | The single worker is attempting delivery. There is no lease and no owner field; a process restart resets every `Sending` row. | No |
| `Sent` | Discord returned a message ID. | Yes |
| `Failed` | A terminal delivery/configuration error exhausted or disqualified the row; an officer may requeue it before `ExpiresAt`. | Yes (until requeued) |
| `Skipped` | A local precondition made delivery wrong or impossible: unlinked, relinked after the event, disabled, or deleted. Not requeueable. | Yes |
| `Expired` | The 24-hour freshness window elapsed before delivery. | Yes |

## 5. Data model recommendations

### 5.1 Proposed MariaDB table

The next additive guild-store migration (`0010_discord_notification.sql` in this design only) creates one table. No existing table is altered. The application user needs `SELECT`, `INSERT`, `UPDATE` and `DELETE` on this table; `DELETE` is used only by the bounded retention purge.

```sql
CREATE TABLE IF NOT EXISTS DiscordNotification (
    NotificationID     BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
    NotificationType   VARCHAR(32) NOT NULL,
    RecipientUserID    BIGINT NOT NULL,
    SubjectType        VARCHAR(32) NOT NULL,
    SubjectID          VARCHAR(64) NOT NULL,
    DedupeKey          VARCHAR(128) NOT NULL,
    MessageText        TEXT NOT NULL,
    Status             ENUM('Pending','Sending','Sent','Failed','Skipped','Expired')
                       NOT NULL DEFAULT 'Pending',
    AttemptCount       INT UNSIGNED NOT NULL DEFAULT 0,
    NextAttemptAt      DATETIME(6) NOT NULL,
    ExpiresAt          DATETIME(6) NOT NULL,
    LastAttemptAt      DATETIME(6) NULL,
    LastErrorCode      VARCHAR(64) NULL,
    LastHTTPStatus     SMALLINT UNSIGNED NULL,
    SentAt             DATETIME(6) NULL,
    DiscordUserID      VARCHAR(25) NULL,
    DiscordChannelID   VARCHAR(25) NULL,
    DiscordMessageID   VARCHAR(25) NULL,
    CorrelationID      CHAR(36) NULL,
    CreatedByUserID    INT NULL,
    CreatedByName      VARCHAR(64) NOT NULL,
    EventAt            DATETIME(6) NOT NULL,
    CreatedAt          DATETIME(6) NOT NULL,
    PRIMARY KEY (NotificationID),
    UNIQUE KEY uq_notification_dedupe (DedupeKey),
    KEY ix_notification_due (Status, NextAttemptAt, NotificationID),
    KEY ix_notification_recipient (RecipientUserID, CreatedAt),
    KEY ix_notification_subject (SubjectType, SubjectID, CreatedAt),
    KEY ix_notification_status_created (Status, CreatedAt),
    CONSTRAINT ck_notification_type CHECK (NotificationType IN
        ('REQUEST_APPROVED','REQUEST_DENIED','MANUAL_MESSAGE')),
    CONSTRAINT ck_notification_subject CHECK (SubjectType IN
        ('InventoryRequest','Users')),
    CONSTRAINT ck_notification_message CHECK
        (CHAR_LENGTH(MessageText) BETWEEN 1 AND 2000),
    CONSTRAINT ck_notification_attempts CHECK (AttemptCount >= 0),
    CONSTRAINT ck_notification_sent CHECK (
        Status <> 'Sent' OR (SentAt IS NOT NULL AND DiscordMessageID IS NOT NULL))
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;
```

**Field rationale**

| Field | Purpose |
|---|---|
| `NotificationType` | Closed application allowlist. `REQUEST_APPROVED`, `REQUEST_DENIED`, `MANUAL_MESSAGE`. A future type is a deliberate code and constraint change, not an accidental string. |
| `RecipientUserID` | SQLite `Users.UserID` snapshot. **No cross-store FK.** SQLite `AUTOINCREMENT` does not reuse IDs, so a deleted account's old ID cannot silently point at a new account. |
| `SubjectType` / `SubjectID` | `InventoryRequest` + request ID for decisions, `Users` + target account ID for manual messages. Drives the request/account status panels. |
| `DedupeKey` | Unique. Prevents a retried API call, a replayed approval or a double-submitted form from creating a second intent. `request:{requestID}:approved`, `request:{requestID}:denied`, or `manual:{actorUserID}:{targetUserID}:{nonce}`. |
| `MessageText` | The final message rendered at enqueue time. Retries send the same content even if the item, account name or note later changes. It is not the officer's draft; it is the exact content approved for delivery. |
| `Status` | Mutable delivery state. Audit remains the immutable history. |
| `AttemptCount` | Number of counted Discord delivery attempts, capped by the retry ladder. `401` configuration pauses, pre-send skips and transient SQLite lookup failures do not increment it. |
| `NextAttemptAt` | Eligibility time for the worker. Set to the enqueue time at insert; changed only by retry, identity-backoff or requeue. |
| `ExpiresAt` | Freshness deadline (recommended 24 hours). A notification that could not be delivered within the window becomes `Expired` rather than arriving stale. |
| `EventAt` | The authoritative business event time, in UTC. For request notifications it is the request's `DecidedAt`, copied from the decision that has already committed; for manual messages it is the submission time. It is the anchor for `DiscordLinkedAt <= EventAt`. Requeue never changes it. |
| `LastErrorCode` / `LastHTTPStatus` | Bounded diagnostics only. Never provider text, response bodies, tokens or message content. |
| `SentAt`, `DiscordUserID`, `DiscordChannelID`, `DiscordMessageID` | Delivery evidence. `DiscordUserID` is the identity actually used, not a routing source. |
| `CreatedAt` | Enqueue time, in UTC. It is not the event-time anchor and is not used for the link rule. |
| `CorrelationID` | Reuses the request's correlation ID for decisions, or the HTTP request/correlation ID of the manual action, so the audit viewer groups the whole flow. |
| `CreatedByUserID` / `CreatedByName` | The decision officer for request notifications; the sending officer for manual messages; `0`/`system` for a system-generated future type. |

`NotificationType` and `SubjectType` use `VARCHAR` plus a `CHECK` rather than `ENUM`. The audit table already uses free-form `EventType`, and future notification types should not require rebuilding an enum used by a live queue. The check still rejects accidental values at write time.

`SubjectID` is a polymorphic reference, so it has no physical foreign key. Request rows are retained, and the service validates the subject when it renders status or authorization. `RecipientUserID` has no foreign key because it belongs to SQLite; the service re-reads it at delivery and fails closed if it is missing.

### 5.2 Why there is no separate attempts table in Phase 1

One row plus `AttemptCount`, `LastAttemptAt`, `LastErrorCode` and `LastHTTPStatus` is sufficient for a guild-scale queue and for the two status panels. Detailed per-attempt history would add a second table and a write per retry. If delivery diagnostics become a phase of their own, an append-only `DiscordNotificationAttempt` table can be added additively without changing this table's identity or the audit contract.

### 5.3 Settings and configuration

All values use the existing typed `Settings` allowlist. They are stored in SQLite, return redacted through `/api/v1/settings`, and take effect without a restart because the worker reads them each cycle.

The three new keys are added to `SettingDefinitions` and seeded by an additive SQLite migration, `0007_discord_notification_settings.sql`, following the `0006_opendkp_roster.sql` pattern. The settings page renders definitions even without a stored row, but seeding makes the defaults explicit and gives the worker a stable value to read. `DiscordGuildId` is already a definition and may already have a stored value.

| Key | Type | Default | Validation / meaning |
|---|---|---|---|
| `DiscordNotificationsEnabled` | boolean | `false` | Master switch. Off means no enqueue, no worker claims, no manual form. |
| `DiscordBotClientId` | string | *(empty)* | 15–25 digit Discord application ID for the bot application. Used for the invite URL and diagnostics. |
| `DiscordBotToken` | secret | *(empty)* | Bot token, 1–200 bytes. Blank on update keeps the existing value, following `DiscordClientSecret` and `MariaDbPassword`. Never returned. |
| `DiscordGuildId` | string | *(existing definition)* | Reused. The definition remains optional for OAuth, but a non-empty value is **required by the notification ready predicate** because the bot must share a guild with the recipient. |

`DiscordEnabled` (OAuth linking/sign-in) stays independent. Notifications can be enabled for already-linked accounts while OAuth is disabled, and OAuth can remain enabled while notifications are off. `PublicBaseUrl` and the OAuth client ID/secret are not required for bot delivery.

**Ready predicate**

```text
notificationsReady() =
     DiscordNotificationsEnabled
  && DiscordBotClientId != ""
  && DiscordBotToken != ""
  && DiscordGuildId != ""
```

This single predicate is the only definition of “ready”. It gates enqueue, worker claims, the manual form and the settings status display, so the four decisions can never disagree. When it is false, the settings page shows “not configured”, the manual form is hidden, and request decisions commit normally **without** queue rows. A partially configured feature must never make approvals fail.

Settings are saved per field. An Administrator may enable the switch before filling in the bot client ID or token; the feature is simply not ready and nothing is enqueued until it is. This is deliberate: rejecting a partially filled form would force the operator to complete a cross-field set in one save and would make the stored state harder to reason about. The readiness calculation, not cross-field validation, is the source of truth.

**Retention constant**

Message retention is a compile-time constant, not a setting:

```text
discordNotificationRetention = 90 * 24 * time.Hour
```

It is documented in this section and in the operator notes. Retention is not a per-guild policy, is not something an officer should tune during an incident, and every value of it has the same operational effect. A constant removes a settings key, a migration seed, a validation rule and a settings-page control while keeping the behaviour identical. If an operator ever needs a different window, one constant is a smaller change than a stored value with no migration path out of an invalid one.

**Invite URL**

```text
https://discord.com/oauth2/authorize?client_id=<DiscordBotClientId>
```

That is the same link Discord's Developer Portal **Installation** page provides, and it is deliberately all GuildBank sends: no `scope=`, no `permissions=`, and no `guild_id` prefill. The scopes and permissions the consent screen asks for are whatever the portal configures for this application, which is the only place an administrator should have to look. Appending either parameter would silently override the portal and let the two drift apart — an administrator who adds `applications.commands` or a permission in the portal would get a different result from GuildBank's link, with nothing on either screen saying so.

The portal's defaults must therefore leave **Guild Install** enabled. An application configured for user install only refuses this link with Discord's invalid-scopes error; enabling Guild Install is the fix. A bot installed with no guild permission still works: DM creation is authorized by the shared guild, not by a channel permission.

The operator selects the configured guild on Discord's consent screen. If the bot later leaves the guild, DM creation may fail with `403`; that is a terminal per-message failure with a clear operator remedy (re-invite and retry).

### 5.4 Migration and rollout shape

| Property | Recommendation |
|---|---|
| SQLite migration | Additive `0007_discord_notification_settings.sql` seeds `DiscordNotificationsEnabled`, `DiscordBotClientId`, `DiscordBotToken`. `DiscordGuildId` is already defined. No retention setting is added. |
| MariaDB migration | Additive `0010_discord_notification.sql`, creating only `DiscordNotification`. No existing table or row is touched. |
| Existing data | No backfill. Notifications start with the first decision after the feature is enabled. |
| Feature default | Off. The migrations alone change no behaviour. |
| Existing grants | Add table-level `SELECT, INSERT, UPDATE, DELETE` on `DiscordNotification` for the runtime user. No new database-level privilege. |
| Rollback | Disable the switch and leave both migrations in place. Dropping the table would delete delivery history; it is not required to roll back behaviour. |
| Backup | Included automatically in the existing MariaDB guild-store dump; SQLite settings are already in `/config/guildbank.db`. |

### 5.5 Message content storage

Message content is rendered **before** the queue insert and stored once:

- request snapshots (item name, quantity, note) are already immutable on `InventoryRequest`;
- the short-issue quantity is the approval's issued amount;
- the message body is validated and bounded before the insert;
- retries never re-render, so a later item rename or note edit cannot change what is sent;
- terminal rows older than `discordNotificationRetention` are deleted, while the audit metadata remains.

The rendered text exists only in process memory until the insert commits. If the insert fails, the text is discarded with it: nothing re-renders or re-sends it later, because there is no retry path for an intent that was never stored.

Storing the rendered body is also what makes the operation auditable: the exact text approved for delivery can be inspected by an administrator with database access, without reconstructing historical settings or inventory names.

## 6. Reliability and retry strategy

### 6.1 Enqueue guarantee

The guarantee is stated exactly: **a decision that commits has exactly one notification attempt, and that attempt may fail without affecting the decision.** The design does not guarantee that a committed decision has a queue row.

- The decision transaction contains the inventory movement, the request state and the `REQUEST_COMPLETED` / `REQUEST_DENIED` audit row. It commits first and is the authoritative record. `EventAt` is copied from the request's `DecidedAt` at that point.
- After that commit, and before the handler returns, the service attempts one enqueue in a **separate short transaction**: the `DiscordNotification` row plus its `NOTIFICATION_QUEUED` audit row. `CreatedAt` is the enqueue time, so it is always at or after `EventAt`. The unique `DedupeKey` makes duplicate insertion impossible.
- The enqueue cannot return an error to the decision path. It reports success or a bounded failure reason to its own caller for logging and, on the manual path only, for the form response.
- If the enqueue transaction fails, nothing is written — no queue row and no `NOTIFICATION_QUEUED` — and a best-effort `NOTIFICATION_ENQUEUE_FAILED` audit is attempted in its own transaction. If that insert also fails, the failure exists only in the process log.
- There is no retry, backfill or reconciliation for a failed enqueue. The intent is gone; the decision is not.
- No Discord network call occurs in either transaction. The worker wake-up is a non-blocking channel send after a successful enqueue; a missed wake-up is harmless because the polling loop re-scans.
- A duplicate `DedupeKey` is an idempotent success, not a failure. The helper writes `NOTIFICATION_QUEUED` only when it actually inserted the row, so a replay or double-submit cannot duplicate the audit event.
- When `notificationsReady()` is false, no insert is attempted and the decision path is exactly as today. A settings read failure before the decision is logged and treated as “notifications unavailable”; it never fails the approval.
- Manual messages invert the priority: there the queue insert is the operation, so its failure is returned to the officer as a bounded form error (§4.6).

### 6.2 Claim and crash recovery

There is exactly one worker goroutine in exactly one GuildBank process. The claim is therefore simple: take one row, mark it `Sending`, commit, send.

```sql
SELECT NotificationID
FROM DiscordNotification
WHERE Status = 'Pending'
  AND NextAttemptAt <= ?
  AND ExpiresAt > ?
ORDER BY NextAttemptAt, NotificationID
LIMIT 1
FOR UPDATE SKIP LOCKED;

UPDATE DiscordNotification
   SET Status = 'Sending'
 WHERE NotificationID = ?;
```

The update commits **before** any HTTP call. Sending outside the transaction is mandatory: a slow Discord response must never hold a row lock or a MariaDB connection.

| Rule | Value |
|---|---|
| Batch size | 1 row per poll. A queue of tens of rows drains far faster than a 24-hour window requires. |
| Lease | None. There is no `ClaimedAt`, `ClaimedBy` or stale-lease sweep. |
| Startup recovery | Before the first claim, `UPDATE DiscordNotification SET Status='Pending' WHERE Status='Sending'`. Any `Sending` row can only be left over from a previous process restart. |
| Poll interval | 30 seconds when idle; immediate wake after enqueue. |
| Concurrency | One worker, sequential sends. Stays inside Discord's per-route limits and preserves order per recipient. |
| Shutdown | Stop claiming, allow the in-flight HTTP call up to 5 seconds, then exit. The row is left `Sending` and the next startup resets it to `Pending`. |

**Why `SKIP LOCKED` is retained.** It is not required for the approved single-instance deployment. It is kept because it costs one clause and closes the realistic remaining double-claim path: an operator starting a second copy of the container against the same database by mistake, or a brief overlap during a manual redeploy while the old process is still shutting down. Both produce two workers on one queue, and without `SKIP LOCKED` they can select the same `Pending` row between the `SELECT` and the `UPDATE`. The clause makes that impossible at no maintenance cost. It is a one-line guard, not a multi-instance design; nothing else in this document assumes two workers.

### 6.3 Retry policy

| Attempt | Delay after previous attempt |
|---|---|
| 1 | immediate (`NextAttemptAt` = enqueue time) |
| 2 | 1 minute |
| 3 | 5 minutes |
| 4 | 30 minutes |
| 5 | 2 hours |
| 6 | 6 hours |
| after 6 | `Failed`, `LastErrorCode='retry_exhausted'` |

No jitter. With one worker sending one message at a time there is no thundering herd to spread out, and jitter would only make the schedule harder to explain and to test. `ExpiresAt` stays authoritative: a row whose 24-hour deadline passes before the final attempt becomes `Expired`, not `Failed`.

**Classification**

| Discord outcome | Classification | Action |
|---|---|---|
| `2xx` with a message ID | Success | `Sent`, record IDs, audit `NOTIFICATION_SENT`. |
| Network error, DNS failure, TLS error, timeout | Transient | Increment attempts, `Pending` with backoff. |
| `429 Too Many Requests` | Transient / global | Honour `retry_after` (capped at 15 minutes), pause **all** sends until then, return the row to `Pending` with `NextAttemptAt = now + retry_after`. |
| `500`, `502`, `503`, `504` | Transient | Backoff. |
| `401 Unauthorized` (invalid bot token) | Configuration failure | Pause the worker; return the row to `Pending` with `NextAttemptAt = now`; **do not increment attempts**; surface “bot token rejected”. See §6.4. |
| `403 Forbidden` / error `50007` “Cannot send messages to this user” | Permanent recipient failure | `Failed`, `recipient_unreachable`; no automatic retry. |
| `404 Not Found` for the user or DM channel | Permanent recipient failure | `Failed`, `recipient_unreachable`. |
| `400 Bad Request` / malformed payload | Permanent code failure | `Failed`, `invalid_request`; alert because this is a bug, not a user problem. |
| Local precondition: missing user, disabled, unlinked, relinked after event | Not a Discord failure | `Skipped` with a bounded reason; no retry. See §6.8. |
| Local SQLite unavailable / read failure | Transient identity failure | Return to `Pending` with backoff; **do not increment attempts**. See §6.8. |

An officer may requeue a `Failed` row from the request or account panel. Requeue sets `Status='Pending'`, `AttemptCount=0`, `NextAttemptAt=now`, clears the error fields and audits `NOTIFICATION_REQUEUED`. It does not change `MessageText`, `EventAt`, `CreatedAt`, `ExpiresAt` or the recipient snapshot, and it is refused once `ExpiresAt` has passed. Requeue must never extend the freshness window: extending it would deliver a message whose anchor time no longer matches the link check. `Skipped` and `Expired` rows are not requeueable; an officer who wants to communicate after those outcomes sends a new manual message.

### 6.4 Worker pause, 401 recovery, expiry and purge

**401 pause and recovery**

A `401` means the bot token is invalid, revoked or belongs to a different application. It is not a per-message failure and it must not burn the retry budget of every queued row.

```text
1. The worker sends, receives 401.
2. It writes the row back to Pending with NextAttemptAt = now, AttemptCount unchanged.
3. It sets an in-memory pause with reason `bot_unauthorized` and records the paused-at time.
4. While paused, the worker claims nothing. Rows stay Pending and their ExpiresAt keeps running.
5. The worker re-tests the token every 60 seconds with GET /users/@me,
   using the currently stored DiscordBotToken.
6. As soon as that call returns 2xx, the pause clears, a normal poll runs immediately,
   and the row that tripped the pause is claimed first because NextAttemptAt is already due.
7. If an Administrator changes any bot setting, the settings save signals the worker, which
   performs the same check immediately instead of waiting up to 60 seconds.
```

The pause is process-local state and is deliberately not persisted. A restart clears it and the first poll simply re-tests the token; an invalid token pauses again on the first send. The settings page derives “Paused: bot token rejected” from this in-memory state, so it is accurate for the running process and never a stale database flag.

While paused, the settings page still allows the token to be replaced, and the account page shows the pause reason and disables the manual form. Replacing the token is the entire recovery procedure; no restart and no manual requeue are required.

**Expiry**

- Every row gets `ExpiresAt = CreatedAt + 24 hours`.
- On each poll, `Pending` rows whose `ExpiresAt <= now` become `Expired` with `LastErrorCode='expired'` and audit `NOTIFICATION_SKIPPED` (`reason=expired`). This is a local transition and never calls Discord. It runs even when the master switch is off or the worker is paused, so rows cannot sit forever.
- A late approval DM is worse than no DM because the member may already have collected the item; a stale manual message can also be misleading.

**Purge**

- At startup and every 24 hours, delete terminal rows (`Sent`, `Failed`, `Skipped`, `Expired`) whose `CreatedAt` is older than `discordNotificationRetention` (90 days).
- `Pending` and `Sending` rows are never purged. They are live work, however old.
- The purge is bounded (`LIMIT 500` per statement, repeated until fewer than 500 rows are deleted) so it cannot hold a long lock.
- Audit rows are never purged by this job.

### 6.5 Duplicate delivery

Discord's `POST /channels/{channel.id}/messages` has no client-supplied idempotency key. GuildBank therefore promises **at-least-once**, not exactly-once.

The duplicate window is small but real:

```text
worker sends message -> Discord accepts -> process crashes before SentAt is written
  -> restart resets Sending to Pending -> message is sent again
```

Mitigations, in order:

1. Mark `Sent` immediately after the message ID is returned.
2. One worker, one in-flight message, so two sends of the same row cannot run concurrently.
3. `DedupeKey` so the queue cannot contain two intents for the same request decision or the same rendered manual form.
4. Never automatically retry a row that is already `Sent`.

The residual duplicate is documented in the operator guide. It is preferable to silent loss and is not correctable without Discord-side idempotency.

### 6.6 Discord bot client contract

The bot client belongs in `internal/platform/discord` (or a sibling `bot.go`) and is bounded like the existing OAuth client.

| Property | Recommendation |
|---|---|
| Base URL | `https://discord.com/api/v10` |
| Authentication | `Authorization: Bot <token>` |
| Timeout | 10 seconds per HTTP request. |
| Retries | **None inside the client.** The worker owns retry policy. |
| Response cap | 1 MiB decode limit; 512-byte error excerpt for logs only. |
| Required calls | `POST /users/@me/channels` with `{"recipient_id":"<snowflake>"}`, then `POST /channels/{channel.id}/messages` with `{"content":"...","allowed_mentions":{"parse":[]}}`. |
| Diagnostic calls | `GET /users/@me` (token validity, bot identity) and `GET /guilds/{guildId}` (bot is a member of the configured guild). Used by Settings and by the 401 pause re-check. Neither sends a message. |
| Persisted fields | Channel ID and message ID only. Never the token, raw response or full error body. |
| Error mapping | HTTP status plus a small enum (`unauthorized`, `recipient_unreachable`, `rate_limited`, `transient`, `invalid_request`). Provider text is logged as a bounded excerpt at debug level only, never stored. |

`allowed_mentions.parse=[]` prevents item names, character names or officer text from pinging `@everyone`, roles or users. No embeds, attachments, components or markdown links are needed.

### 6.7 Observability

Structured `slog` lines, one per meaningful transition:

```text
discord notification queued   notification_id=42 type=REQUEST_APPROVED subject=InventoryRequest/123 recipient_user_id=7 correlation_id=...
discord notification sent     notification_id=42 attempt=1 discord_message_id=...
discord notification retry    notification_id=42 attempt=2 next_attempt_at=... error_code=transient
discord notification failed   notification_id=42 attempt=6 error_code=recipient_unreachable http_status=403
discord notification skipped  notification_id=42 reason=discord_not_linked
discord notification deferred notification_id=42 reason=identity_store_unavailable
discord notification enqueue failed correlation_id=... subject=InventoryRequest/123 reason=queue_insert_failed
discord worker paused         reason=bot_unauthorized
discord worker resumed        paused_for=4m12s
```

Never log `MessageText`, the bot token, the OAuth client secret, or a raw Discord response body. The account and request pages render only the bounded status and error code.

A small in-memory diagnostic snapshot is enough for Phase 1: last poll, last successful send, pending count, failed count, paused reason. It is exposed on the Administrator Settings page. It is **not** added to `/readyz`; Discord availability is not application readiness.

### 6.8 Recipient eligibility and Discord account handling

The queue stores the account ID, not a Discord address. This is deliberate: a Discord ID copied at decision time can become the wrong person's ID after an unlink and relink. The worker resolves the recipient from SQLite immediately before sending.

**Eligibility algorithm**

```text
1. Load Users row by RecipientUserID from SQLite.
   error opening/reading the database       -> defer, retry (transient)
   row missing                              -> Skipped: recipient_missing
   user disabled or pending                 -> Skipped: recipient_disabled_or_pending

2. Load the Discord identity for the user from SQLite.
   read error                               -> defer, retry (transient)
   no DiscordUserID                         -> Skipped: discord_not_linked
   DiscordLinkedAt is NULL                  -> Skipped: link_time_unknown
   DiscordLinkedAt > Notification.EventAt   -> Skipped: linked_after_event

3. Use the current DiscordUserID. Never use a posted or cached ID.
4. Send.
```

**Transient vs terminal lookup outcomes — this distinction is mandatory**

| Outcome | Class | Row effect | Attempt counted |
|---|---|---|---|
| User row not found | Terminal precondition | `Skipped`, `recipient_missing` | No |
| User disabled or pending | Terminal precondition | `Skipped`, `recipient_disabled_or_pending` | No |
| No Discord identity / unlinked | Terminal precondition | `Skipped`, `discord_not_linked` | No |
| Identity exists but `DiscordLinkedAt` is NULL | Terminal precondition | `Skipped`, `link_time_unknown` | No |
| Link later than `EventAt` | Terminal precondition | `Skipped`, `linked_after_event` | No |
| SQLite file unavailable / locked beyond the timeout | Transient | `Pending`, `NextAttemptAt = now + 2 minutes` | **No** |
| SQLite read error (I/O, corruption, unexpected query error) | Transient | `Pending`, `NextAttemptAt = now + 2 minutes` | **No** |
| Query error indicating a schema/migration mismatch | Transient | `Pending`, same backoff, logged at error level | **No** |

The rule behind the table: **only a positive, readable answer from SQLite may terminate a row.** If the store cannot answer, the worker does not know whether the member is linked, so it must not decide. A transient identity failure therefore leaves the row `Pending`, consumes no attempt and writes no `Skipped`. The row can still expire after 24 hours, which is correct: an identity store unreadable for a day is an outage the operator must fix, and a day-old DM should not arrive afterwards. A momentary SQLite lock must never silently drop a member's approval notification.

The 2-minute identity backoff is separate from the Discord retry ladder, so a long SQLite outage does not exhaust `AttemptCount`.

**Why `EventAt` and not `CreatedAt`**

`EventAt` is the request's `DecidedAt` for approvals and denials, taken from the decision that just committed. For a manual message it is the submission time. It is the moment the business event described by the message actually happened.

`CreatedAt` is when the queue row was written. Because the enqueue is now a separate transaction that runs after the decision commits, the two always differ; the gap is milliseconds in the normal path and larger when:

- a decision is retried at the HTTP or database level and the queue row lands later than the decision commit;
- an operator or a future backfill inserts a queue row for a decision that already happened;
- any future replay or delayed-enqueue path is added.

Checking `CreatedAt` in those cases would let a member who linked Discord *after* their request was decided receive an approval DM for a decision made before they had any Discord link. Checking `EventAt` states the intended rule exactly: **you receive a notification only if you were linked at the moment the thing happened.**

The rule therefore means:

- a member who links Discord **after** an approval does not receive the old approval message;
- a member who unlinks before delivery receives nothing;
- a member who unlinks and relinks to a different Discord account after the event receives nothing, because the new link timestamp is later;
- a member who relinks the same Discord account also receives nothing, a conservative but safe outcome;
- a requeued `Failed` row is still checked against the original `EventAt`, so requeue cannot deliver a message the member was never eligible for.

**Situation table**

| Situation | Behaviour |
|---|---|
| **User has no Discord link** | No message. The intent becomes `Skipped` / `discord_not_linked` when the worker reaches it. The request/account page says “Not sent: Discord not linked.” |
| **User links after the request decision** | `Skipped` / `linked_after_event`. No retroactive DM. |
| **User unlinks before the notification sends** | The identity lookup returns no link; `Skipped` / `discord_not_linked`. The in-app request state remains authoritative. |
| **User unlinks and relinks another Discord account before send** | `DiscordLinkedAt` is later than `Notification.EventAt`; `Skipped` / `linked_after_event`. This prevents delivery to a different person. |
| **Account is disabled or pending approval** | `Skipped` / `recipient_disabled_or_pending`; disabling remains an access-control action. |
| **Account is deleted** | `Skipped` / `recipient_missing`. SQLite `AUTOINCREMENT` prevents ID reuse. |
| **Discord account no longer exists** | Discord returns `403`/`404`; `Failed` / `recipient_unreachable`. The account remains linked locally until an officer or owner unlinks it. |
| **User blocks the bot or closes DMs** | Discord returns `403`/`50007`; `Failed` / `recipient_unreachable`. No retry storm. |
| **Bot is not in the configured guild** | DM creation may return `403`; `Failed` / `recipient_unreachable`. Operator re-invites the bot and requeues. |
| **Recipient leaves the guild** | The bot may no longer share a guild with the user; `403` becomes `Failed` / `recipient_unreachable`. No automatic retry. |
| **Bot token is invalid or revoked** | `401` pauses the worker without consuming attempts; rows stay `Pending`. Settings shows “bot token rejected”. |
| **Bot loses connectivity / Discord is down** | Transient retry with backoff until expiry. Requests and approvals are unaffected. |
| **Notifications are disabled after queueing** | The worker does not claim rows. They remain `Pending` until re-enabled or `Expired`. |
| **Bot configuration becomes incomplete after queueing** | Same as disabled: no claims until configuration is ready; expiry prevents stale delivery. |
| **Public request** | No queue row at all. There is no `RequesterUserID` to bind to. `ContactDiscord` is a display/contact field and must never be treated as a snowflake. |
| **Discord username changes** | Irrelevant. Routing uses `DiscordUserID`; the stored display name is only presentation. |
| **User is re-enabled before delivery** | If the link still predates the event and the row has not expired, delivery may proceed. The worker evaluates current state at send time. |

The worker writes `DiscordUserID`, `DiscordChannelID` and `DiscordMessageID` only after a successful send. These are evidence, not routing inputs. A skipped or failed row records only the reason, never the identity it did not use.

**Residual cross-store race.** The worker reads SQLite immediately before the Discord call, but no distributed lock spans SQLite and Discord. An unlink or relink that commits after that read and before Discord accepts the message can still produce a DM to the identity just read. The window is one bounded HTTP call (10 seconds at most). Closing it completely would require holding a SQLite write lock across an external call or recalling a sent DM; neither is acceptable. The event-time link rule prevents the common “unlinked earlier” and “linked later” cases; this narrow race is documented rather than hidden.

### 6.9 Message rendering

Request messages are rendered once, from immutable request snapshots, after the decision transaction has committed and before the response is written. No database read of the item or account is required at send time.

**Approval**

```text
Your request for:

<Item Name>

Character:
<Request Character>

Quantity:
<Issued Quantity>

has been approved and sent to your parcel.

Officer Note:
<Officer Note>
```

For a short issue, the quantity line is `3 of 5`, matching the existing request-detail language. The officer note block is omitted when the approval note is empty. The approval's `DecisionNote` is used, not the requester's original note. The character block uses the request's stored character snapshot, so a member with several characters can tell which request this is; an empty snapshot omits the block.

**Denial**

```text
Your request for:

<Item Name>

Character:
<Request Character>

Quantity:
<Requested Quantity>

has been denied.

Officer Note:
<Denial Reason>
```

The denial reason is mandatory in the existing workflow, so the officer note block is always present. It is labelled “Officer Note” to match the requested template even though the domain field is `DecisionNote` / `Reason`.

**Manual officer message**

```text
Message from <Guild Name>:

<Officer Message>
```

The prefix identifies the source. The officer's body is trimmed, must be 1–1500 characters, may contain line breaks, and is otherwise sent as written. The full assembled message must remain under Discord's 2000-character content limit; the design keeps 500 characters of headroom for the prefix and future template changes.

**Hard rules**

| Rule | Reason |
|---|---|
| Reject empty or whitespace-only content. | Discord rejects an empty message. |
| Bound request templates by construction; bound manual content at 1500 characters. | Prevents a 400 from a valid-looking form. |
| Normalize CRLF to LF; reject other control characters in manual text. | Keeps the DM readable and prevents invisible control content. |
| Never include the requester's private note in an approval/denial DM. | The requested template includes only the officer note. |
| Send item names and notes as plain content with `allowed_mentions.parse=[]`. | Prevents mass mentions and accidental pings. |
| Never truncate silently. | A truncated officer note can change meaning; reject and show a field error instead. |

No item links, buttons or embeds are included in Phase 1. The DM tells the member the outcome; the GuildBank request page remains the authoritative place to act.

## 7. Security considerations

### 7.1 Credential separation

| Credential | Purpose | Storage | Exposure |
|---|---|---|---|
| Discord OAuth client ID/secret | Linking, sign-in, self-registration | SQLite `Settings` | Client secret is a secret setting, redacted from API and logs. |
| Discord bot application ID | Invite URL and diagnostics | SQLite `Settings` | Public identifier; safe to display. |
| Discord bot token | Send DMs | SQLite `Settings`, secret | Never returned, never logged, never included in an error message. Rotatable without restart. |

The bot application is separate from the OAuth application. This ensures:

- a leaked OAuth client secret cannot send DMs;
- a leaked bot token cannot sign users in or link identities;
- either credential can be rotated independently;
- the bot can be removed from the guild without breaking login.

The existing `/config` volume permission boundary is the same mitigation used for `MariaDbPassword` and `DiscordClientSecret`. There is no SQLite-native secret encryption, and the design does not pretend otherwise.

### 7.2 Authorization

| Action | Required authority | Enforcement |
|---|---|---|
| Receive an approval/denial DM | The decision officer already has request authority; the recipient is fixed by `RequesterUserID`. | No recipient input from the browser. |
| Send a manual DM | `actor.CanManageUsers()` **and** `actor.CanManageRole(target.Role())` | Service re-reads the target; the UI hides the form as convenience only. |
| View account notification status | Same authority as the account detail page | Officer group plus rank ceiling. |
| View request notification status / retry request notification | Same authority as the request detail page | Officer group; retry is CSRF-protected. |
| Configure bot token / enable notifications | Administrator | Existing `/admin/settings` route group. |
| Retry a failed manual message | Account-detail authority | Same rank ceiling; CSRF. |
| Retry a failed request notification | Request-detail authority | CSRF; no account escalation. |

No notification action accepts a Discord user ID, channel ID, webhook URL or a token from the browser. The only token input is the Administrator-only bot-token field on the settings form.

### 7.3 Input and output safety

- Manual message text is trimmed, length-bounded by runes, checked for control characters (line feed allowed), and rejected rather than truncated.
- Item names and officer notes come from existing validated fields with their own 128/255 bounds.
- `allowed_mentions.parse=[]` stops `@everyone`, role and user mentions.
- No markdown links, embeds, attachments or components are constructed from user input.
- Notification status HTML is rendered through the existing templates and auto-escaping. Error codes are a closed enum, not provider text.
- Phase 1 exposes no notification JSON response. The server-rendered panels show only status, type, attempts, timestamps and a closed-enum error code; they never render `MessageText` for request notifications, and manual-message content is not re-displayed after submission.
- Logs never include message bodies. A manual message's length is the only content-derived value that may appear in logs, and only as metadata.

### 7.4 Abuse controls

A manual DM is an outbound communication on behalf of the guild. Authorization alone is not sufficient if an account is compromised.

| Control | Recommendation |
|---|---|
| CSRF | Required on the form and retry routes, using the existing double-submit token. |
| Rate limit | In-process limiter keyed by actor user ID: **5 manual messages per rolling hour**. Return `429` with `Retry-After`; this matches the existing login-limiter pattern. |
| Content bound | 1500 characters. |
| No arbitrary recipients | Account ID only; no Discord ID field. |
| Rank ceiling | An Officer cannot message an Administrator through this feature. |
| Audit | Every manual queue and requeue is audited with the actor and target. |
| No bulk send | One account per request. No multi-select. |

The single limiter is process-local, matching the existing single-instance design and the login limiter's shape. A future multi-instance deployment would need a shared limiter; that is an explicit limitation, not a hidden guarantee. A separate per-recipient counter is deliberately not added: the actor limit, the rank ceiling, the audit trail and the absence of bulk send already bound the worst case, and a second counter would add a second failure mode and a second number to tune during an incident.

### 7.5 Privacy and retention

- DM content is stored in `MessageText` only until the retention purge (the `discordNotificationRetention` constant, 90 days).
- Audit records metadata and message length, not the body itself. That is enough to reconstruct what happened and to support an abuse investigation without duplicating private text into an append-only table that has a different, longer retention.
- Discord identities remain in SQLite and are not copied into MariaDB.
- The queue stores a `RecipientUserID`; a database reader can correlate it to the identity store, but the guild store alone does not contain Discord IDs except after a successful send (`DiscordUserID` evidence).
- Members have no Phase 1 opt-out. Discord's own DM/privacy settings are the effective control; a blocked DM becomes a terminal failure and no workaround is attempted.
- Audit retention follows the existing append-only policy. The notification queue has its own purge because it is operational state, not audit.
- A message whose enqueue failed was never stored anywhere: it exists only in the officer's browser form and in process memory, so there is nothing to retain or purge. The `NOTIFICATION_ENQUEUE_FAILED` audit entry records that the attempt happened, not what it said.

### 7.6 Threat notes

| Threat | Mitigation |
|---|---|
| Stolen officer session sends abusive DMs | CSRF, rank ceiling, rate limits, audit with actor, no bulk send. |
| Stolen bot token sends messages | Separate app, least privilege, secret redaction, rotation; token cannot authenticate users. |
| Malicious item name mentions `@everyone` | `allowed_mentions.parse=[]`; content is plain text. |
| User unlinks to avoid a notification | Delivery re-checks the current link and event-time timestamp; unlink wins. |
| Relink to another person's Discord account | New `DiscordLinkedAt` is later than `Notification.EventAt`; row is skipped. |
| Officer targets an out-of-rank account | Service re-reads the target and applies `CanManageRole`. |
| Provider error leaks secrets into logs | Bounded status/error code; raw body limited and never persisted. |
| Retry storm during outage | Bounded retry ladder, 24-hour expiry, one worker, 429 global pause. |
| Duplicate sends | Dedupe key and immediate `Sent` recording; residual crash window documented. |

## 8. Administrative UX design

### 8.1 Principles

1. **Stay on the screen that owns the context.** Manual messages belong to an account; request decisions belong to a request. Officers should not have to translate an account into a Discord ID or hunt through a separate console.
2. **Use existing server-rendered forms.** No modal framework, no JavaScript-only action, no rich-text editor. An optional `<details>` disclosure is native HTML and works without a script.
3. **Label the action, not just the icon.** An envelope glyph may accompany the text but is never the only affordance.
4. **Report what is true.** The form queues; it does not claim delivery. “Queued” and “Sent” are distinct states.
5. **Fail closed visually and in the service.** A hidden control is convenience; every action re-checks authorization, rank and link state.
6. **Do not duplicate the audit viewer.** Phase 1 embeds the small status a screen needs; the full immutable history remains `/admin/audit`.

### 8.2 Account detail page (`/admin/users/:id`)

The existing Discord Status section already shows linked status, username, snowflake, link date and the unlink action. It is the correct home because the action depends entirely on that identity.

```text
Discord Status
────────────────────────────────────────────────────────────
Status: Linked
Discord Username: alice
Discord User ID: 123456789012345678
Linked: 2026-11-20 18:04 UTC

[ Send Discord message ]        [ Unlink Discord Account ]
  (native <details>, collapsed by default)
  ┌────────────────────────────────────────────────────────┐
  │ Message                                                │
  │ ┌────────────────────────────────────────────────────┐ │
  │ │                                                    │ │
  │ └────────────────────────────────────────────────────┘ │
  │ 0 / 1500 characters                                    │
  │ Queued messages are delivered by the GuildBank bot.    │
  │ [ Queue message ]                                      │
  └────────────────────────────────────────────────────────┘

Recent Discord notifications
When        Type             Status    Detail
2026-11-30  MANUAL_MESSAGE   Sent      —
2026-11-29  REQUEST_APPROVED Sent      —
2026-11-28  REQUEST_DENIED   Skipped   Discord not linked
```

| Element | Rule |
|---|---|
| Placement | Immediately inside the existing `Discord Status` section, after the identity details and before/alongside the unlink action. |
| Visibility | Only when `Discord.Readable && Discord.Linked && Discord.CanMessage`. `CanMessage` mirrors `CanManageUsers` + rank ceiling + notifications ready. |
| When notifications are not configured | Replace the form with a short muted line: “Discord notifications are not configured. An Administrator can enable them in Settings.” Keep unlink available. |
| When the worker is paused | Show the bounded pause reason (for example “bot token rejected”) and disable the form. Existing queued rows remain `Pending` until the configuration is fixed or they expire. |
| When the target is out of reach | No form; the existing out-of-reach warning already explains the rank ceiling. |
| When the account is passwordless | The message form is still allowed; the passwordless restriction applies to **unlink**, not messaging. |
| Fields | One `<textarea name="message" maxlength="1500" required>`, CSRF token, hidden nothing else. |
| Submit label | “Queue message”, not “Send”, so the async contract is honest. |
| Notice | `?notice=discord-message-queued` renders: “The message was queued for Discord delivery. Its status is shown below.” |
| Enqueue failure | A manual message whose queue insert fails re-renders the form with the message text preserved and a bounded error: “The message could not be queued. Nothing was sent.” No success notice is shown, because nothing was queued. |
| Recent history | Last 5 rows for this account, newest first. Status, type, event time, bounded error code/reason. No message body. |
| Manual failure retry | A “Retry” form appears only for `Failed` rows and only while the actor still has authority. |
| Empty state | “No Discord notifications have been queued for this account.” |

The recent-history read is **best effort**. If MariaDB is unavailable, the account page still renders the identity and account controls and shows “Notification status is temporarily unavailable.” Account administration must not depend on the guild store any more than it already does.

### 8.3 Request detail page (`/admin/requests/:id`)

Add a section after the request facts and before the decision forms, or after the decision block for terminal requests:

```text
Discord notification
────────────────────────────────────────────────────────────
Status: Failed
Type: REQUEST_APPROVED
Event: 2026-11-30 18:04 UTC
Attempts: 6 of 6
Last error: recipient_unreachable (HTTP 403)
[ Retry delivery ]

(or)

Status: Skipped
Reason: Discord not linked at the time of this decision.
```

| Element | Rule |
|---|---|
| Membership | Request notifications are visible to the same Officers who can view the request. |
| Public request | Show “No Discord notification: public request has no linked account.” No retry. |
| Pending request | No row exists yet. Show “A Discord notification will be queued when this request is decided” when the member has a link and notifications are ready; otherwise show the reason it will not be sent. |
| Notifications not created, no failure recorded | Show “No Discord notification was created for this decision.” The feature may have been disabled, unconfigured, or the request may be public; the page states which facts it can prove rather than guessing. |
| Enqueue failed | If the audit history already loaded for this request contains a `NOTIFICATION_ENQUEUE_FAILED` entry, show “A Discord notification could not be queued for this decision. The decision itself is unaffected.” No retry action, because there is no stored row to retry; an officer who needs to reach the member sends a manual message from the account page. |
| No link at decision | The row exists and is `Skipped`; the page explains that the member had no link at the event time. |
| Failed | Show bounded error code and HTTP status, plus a CSRF-protected retry form. |
| Sent | Show delivery time; no “resend” action. |
| Multiple rows | Phase 1 creates at most one decision notification per request. If a future feature adds more, render the newest and link to the full history. |
| Query cost | One indexed read on `(SubjectType, SubjectID, CreatedAt)`. |

The request page already loads audit history. Notification status is a separate queue read so it can show live delivery state without parsing audit JSON. The same loaded audit history is what lets the page distinguish “no notification was ever intended” from “a notification was intended but could not be queued”: the latter is proven by the `NOTIFICATION_ENQUEUE_FAILED` entry, not guessed from a missing row. No recovery screen, no journal and no reconciliation job is added — the panel states the fact and points the officer at a manual message if the member must be told.

### 8.4 Settings page (`/admin/settings`)

Add a “Discord notifications” subsection after the existing Discord settings. The generic settings form already renders definitions in order; implementation can either keep the keys in that form or add a dedicated block. The dedicated block is preferred for clarity.

```text
Discord notifications
────────────────────────────────────────────────────────────
Enabled: [Disabled ▼]
Bot application ID: [________________]
Bot token: [Not configured — leave blank to keep]
Guild ID: [________________]  (existing DiscordGuildId)

Status: Ready / Not configured / Paused: bot token rejected
Queue: 0 pending · 0 retrying · 0 failed
Last successful delivery: 2026-11-30 18:04 UTC
[ Check bot ]   (read-only GET /users/@me and GET /guilds/{guildId})
```

| Control | Behaviour |
|---|---|
| Master switch | Saved per field like every other setting. Enabling with incomplete settings is allowed; the feature is simply not ready and nothing is enqueued until the full ready predicate is true. |
| Bot token | Secret input; blank means keep. Never displayed. |
| Guild ID | Reuses the existing field and its validation. Notifications require it. |
| Status | Derived server-side from the ready predicate, worker pause state and queue counts. Never trusts a query parameter. |
| Check bot | Validates the token and the guild membership: `GET /users/@me` proves the token works and returns the bot identity, `GET /guilds/{guildId}` proves the bot is a member of the configured guild. Both are read-only and send no message. Failures return a bounded code (`bot_unauthorized`, `guild_not_found`, `guild_forbidden`, `transient`). |
| Test message | Future phase. A test DM to the signed-in administrator is a testing tool, not a Phase 1 requirement. |

The settings page must not make `/readyz` fail. Queue counts and last-error state are informational and best effort: a guild-store read failure shows “unavailable” without failing the settings form.

### 8.5 Routes and service surface

| Method | Path | Purpose | Authority |
|---|---|---|---|
| `POST` | `/admin/users/:id/discord/message` | HTML form adapter: queue a manual DM. | Officer group; `CanManageUsers` + `CanManageRole(target)`; CSRF. |
| `POST` | `/admin/notifications/:id/retry` | HTML retry for a failed notification. | Officer group; the subject's screen authority; CSRF. |
| `PUT`/`POST` | `/api/v1/settings` | Add the new settings to the existing allowlist. | Administrator only, unchanged. |

That is the whole Phase 1 surface: **two HTML form actions and the existing settings route.** There is no notification JSON API, no list endpoint and no detail endpoint.

| Endpoint deliberately not added | Why |
|---|---|
| `POST /api/v1/users/:id/discord/messages` (JSON twin of the form) | Nothing in Phase 1 consumes it. The feature is entirely server-rendered and has no JavaScript client, so a JSON twin would double the request-model, error-mapping and authorization test surface to serve a caller that does not exist. Adding it later is additive. |
| `GET /api/v1/users/:id/discord/notifications` | The account page renders the recent rows server-side from the service. A JSON read would expose the same data to a caller with no need for it and create a second contract to keep in step. |
| `POST /api/v1/admin/notifications/:id/retry` (JSON twin) | Same reasoning as the manual twin. The retry form is the only caller. |
| `GET /api/v1/admin/notifications` and `GET /api/v1/admin/notifications/:id` | The request and account pages already own notification status. A global list adds filters, pagination and a navigation surface for a guild-scale queue that a page visit can already answer. It belongs to the diagnostics phase (§8.6). |

No new public route exists. No notification action accepts a Discord user ID, channel ID, webhook URL or token from the browser. The only token input is the Administrator-only bot-token field on the settings form. The only addressable recipient is a GuildBank account ID whose current Discord link is read server-side.

The service surface should be narrow:

| Operation | Contract |
|---|---|
| Send manual | Re-read the target, require `CanManageUsers` + `CanManageRole`, require a current link, validate nonce and 1–1500 characters, apply the actor limiter, insert queue + audit, wake the worker, return the queued summary. |
| Recent for account | Return the newest N rows for the account detail panel, without message bodies. Server-rendered only; no JSON route exists. |
| Latest for request | Return the decision notification for the request detail panel. Server-rendered only. |
| Retry | Re-read the row and subject, authorize the actor, allow `Failed` only, reset retry state, audit, wake the worker. |
| Enqueue for request | Run after the decision commits, render the message from the request snapshots, insert idempotently in its own short transaction, audit only on an actual insert, and return a bounded failure reason for the caller's log. Never return an error to the decision path. |

The request-side enqueue is a service call made after the decision commit, inside the same service method that performed the decision. It is not a second HTTP round trip and not a second store, and it reuses the same MariaDB pool. It deliberately does **not** share the decision's transaction handle, because sharing it is exactly what made the decision abortable; it opens and commits its own short transaction and swallows its own failure. The worker is started by `platform/app` with the existing run context, and it stops on context cancellation before the server's ten-second shutdown completes.

### 8.6 Notification operations page (recommended follow-up, not Phase 1)

A dedicated `/admin/notifications` list would show all rows with filters for status, type, recipient, request ID, date and error code, plus bulk retry and queue metrics. It is intentionally **not** Phase 1 because:

- the request detail page already owns request-notification status;
- the account detail page already owns manual-message status;
- a global list adds another navigation surface and pagination contract;
- the audit viewer already supports event and correlation filtering.

If the implementation discovers that failed rows are hard to find across requests, a minimal read-only list is the first follow-up. Bulk retry, dead-letter export and diagnostics belong to the later delivery-diagnostics phase.

## 9. Audit history recommendations

### 9.1 Recommended events

| Event | When | `TableName` / `RecordID` | Actor | Key `NewValues` |
|---|---|---|---|---|
| `NOTIFICATION_QUEUED` | At enqueue, in the short transaction that writes the queue row (after the decision has committed). | Request events: `InventoryRequest` / request ID. Manual events: `Users` / target user ID. | Decision officer for requests; sending officer for manual. | `notificationId`, `notificationType`, `recipientUserId`, `subjectType`, `subjectId`, `method` (`request`/`manual`), `eventAt`, `messageLength`, `requestId` where applicable. |
| `NOTIFICATION_SENT` | Discord returns a message ID, recorded with the queue update. | Same subject as the queued event. | `system` (`UserID=0`, `UserName='system'`). | `notificationId`, `notificationType`, `discordUserId`, `discordMessageId`, `attempts`. |
| `NOTIFICATION_FAILED` | Terminal failure is recorded. | Same subject. | `system`. | `notificationId`, `notificationType`, `errorCode`, `httpStatus`, `attempts`. |
| `NOTIFICATION_SKIPPED` | A local precondition prevents delivery or the row expires. | Same subject. | `system`. | `notificationId`, `notificationType`, `reason`, `attempts`. |
| `NOTIFICATION_REQUEUED` | An officer requeues a `Failed` row. | Same subject. | The officer. | `notificationId`, `notificationType`, `previousStatus`, `previousErrorCode`, `attemptsReset=true`. |
| `NOTIFICATION_ENQUEUE_FAILED` | The notification intent could not be persisted. Best effort, written in its own transaction after the decision committed. | Same subject as the decision or the manual action. | The officer who performed the action. | `notificationType`, `subjectType`, `subjectId`, `requestId` where applicable, `reason` (bounded code, for example `queue_insert_failed`). No `notificationId`, because no row exists. No message content and no length. |

`NOTIFICATION_QUEUED` and the existing `REQUEST_COMPLETED` / `REQUEST_DENIED` share the request's `CorrelationID`. That lets an administrator select the whole lifecycle in `/admin/audit?correlationId=…`: request creation, decision, notification queueing, delivery and failure.

### 9.2 What not to store

| Do not store | Reason |
|---|---|
| Full `MessageText` | Duplicates private/officer text in an append-only store with different retention. The queue holds it for the shorter operational window. |
| Bot token, OAuth token or authorization header | Credential leakage. |
| Raw Discord error body | Can contain identifiers and provider text; not needed for diagnosis beyond a bounded code/status. |
| Discord channel ID on failure | Not useful without a message; the sent event records it only on success if the implementation chooses. |
| Officer's draft before submission | The audit starts at queueing; unsent drafts are browser state. |
| The rendered body of a failed enqueue | It never reached the queue; copying it into audit would duplicate private text for a message that was never sent, and would make the audit row the only copy of content the design otherwise refuses to store. |

For manual messages, `messageLength` is the only content-derived value in the audit row. A body hash would add a second content-derived value for no investigative benefit that the length, the actor, the target and the timestamp do not already provide: once the queue row is purged, a hash of a body nobody retains proves only that some body of that hash existed, which is not a fact the guild can act on. Length plus actor plus target plus time is the usable evidence, and it avoids the temptation to treat the hash as a body fingerprint that could later be matched against candidate text.

### 9.3 Audit scope and visibility

Notification events belong in `OfficerAuditEventTypes`, because:

- request decisions are Officer work;
- manual DMs are explicitly Officer work in this design;
- the account and request pages that show status are Officer-accessible.

`AdminAuditEventTypes` is derived by appending the officer list to the user-administration list, so adding the six events to the officer list makes them visible to Administrators without changing the derivation. This is a deliberate change to the closed allowlist and must be accompanied by the exact-list tests.

**Privacy caveat.** Making notification events Officer-visible means an Officer can see that another Officer queued a manual DM to a given account, including its target and timestamp. That is consistent with the feature's purpose (shared guild administration) but must be an explicit owner decision. The message body remains hidden; only its length appears. If the owner prefers manual-message metadata to be Administrator-only, the events must be split into request-notification and manual-notification scopes, which adds a second allowlist and a more complex audit viewer. The simpler recommended model is one Officer-visible `NOTIFICATION_*` family.

### 9.4 Audit transaction rules

- The decision's own audit row (`REQUEST_COMPLETED` / `REQUEST_DENIED`) is inserted in the decision transaction. If that insert fails, the decision rolls back. The existing request/audit contract is unchanged and is not weakened by this revision.
- `NOTIFICATION_QUEUED` is inserted in the same short transaction as the queue row, after the decision has committed. If that transaction fails, both are absent and no decision is affected; the enqueue is reported as failed (§4.5).
- `NOTIFICATION_ENQUEUE_FAILED` is inserted in its own transaction as a best effort. If that insert also fails, the failure is logged only. This event never participates in a business transaction and has no power to roll one back.
- `NOTIFICATION_SENT`, `NOTIFICATION_FAILED`, `NOTIFICATION_SKIPPED` and `NOTIFICATION_REQUEUED` are inserted in the same short MariaDB transaction as the corresponding queue status update. The audit and state never disagree after commit.
- Retries that remain `Pending` do not create audit rows. They produce structured logs only; otherwise a 24-hour outage would flood the audit table.
- Automatic `Expired` transitions produce one `NOTIFICATION_SKIPPED` with `reason=expired`.
- The audit row's `SourceIP` is the officer's source IP for queued/manual/requeue/enqueue-failed events. For worker events it is empty; the worker has no client address.
- The audit actor for delivery is `system`, not the original officer. The queued event already records the human decision-maker, and attributing an automated send to that officer would be misleading.

### 9.5 Audit examples

Queued approval:

```json
{
  "notificationId": 42,
  "notificationType": "REQUEST_APPROVED",
  "recipientUserId": 7,
  "subjectType": "InventoryRequest",
  "subjectId": "123",
  "method": "request",
  "requestId": 123
}
```

Delivered:

```json
{
  "notificationId": 42,
  "notificationType": "REQUEST_APPROVED",
  "discordUserId": "123456789012345678",
  "discordMessageId": "1300000000000000000",
  "attempts": 1
}
```

Failed:

```json
{
  "notificationId": 42,
  "notificationType": "REQUEST_APPROVED",
  "errorCode": "recipient_unreachable",
  "httpStatus": 403,
  "attempts": 6
}
```

Skipped:

```json
{
  "notificationId": 42,
  "notificationType": "REQUEST_APPROVED",
  "reason": "discord_not_linked",
  "attempts": 0
}
```

Manual queue:

```json
{
  "notificationId": 43,
  "notificationType": "MANUAL_MESSAGE",
  "recipientUserId": 7,
  "subjectType": "Users",
  "subjectId": "7",
  "method": "manual",
  "eventAt": "2026-11-30T18:04:11Z",
  "messageLength": 184
}
```

Enqueue failed (no `notificationId`, because no row was written):

```json
{
  "notificationType": "REQUEST_APPROVED",
  "subjectType": "InventoryRequest",
  "subjectId": "123",
  "requestId": 123,
  "reason": "queue_insert_failed"
}
```

## 10. Phased roadmap

### Phase 1 — the only implementation scope in this design

| Workstream | Deliverable |
|---|---|
| Configuration | `DiscordNotificationsEnabled`, `DiscordBotClientId`, `DiscordBotToken`; reuse `DiscordGuildId`; retention is a code constant, not a setting; settings UI and per-field validation. |
| Bot client | Bounded REST client for create-DM and send-message; read-only bot check using `GET /users/@me` and `GET /guilds/{guildId}`. |
| Data | Additive `DiscordNotification` migration, indexes, constraints, queue store. |
| Decision integration | Commit the decision, then attempt the approval/denial notification in its own post-commit transaction; render templates from snapshots; failures are logged and audited but never returned to the request path; public requests excluded. |
| Worker | In-process claim loop (no lease, `SKIP LOCKED` guard), eligibility re-check, expiry, retry classification, one worker, graceful shutdown. |
| Manual DM | Account-detail disclosure/form only (no JSON adapter), rank ceiling, form nonce, 5-per-hour actor limiter, audit; queue-not-send UX. |
| Status UX | Request-detail notification panel and retry; account-detail recent rows and retry. |
| Audit | Six event types in the Officer scope; exact allowlist tests. |
| Security | Secret redaction, mention suppression, CSRF, bounded text, no arbitrary IDs. |
| Tests | Service, repository, API, authorization-matrix, template and fake-bot tests; no live Discord required. |
| Docs | README/Settings setup, bot invite steps, deployment/backup note, operator troubleshooting. |

**Phase 1 acceptance:** an Officer can approve or deny a member request without any Discord dependency and without any notification-database dependency; a linked member receives the correct DM when Discord is healthy; an unlinked or relinked member is skipped; an Officer can queue a manual DM to an accessible linked account; failures are visible, bounded and retryable; every transition that reached durable storage is in audit, and a notification intent that could not be stored is logged and audited where possible without changing the officer's outcome.

### Phase 2 — channel notifications

Use Discord **webhooks** for officer-channel announcements rather than the bot where possible. A webhook URL is a secret, no bot invite is needed, and no DM consent applies. Candidate events: new pending request, request escalated after N hours, low stock, import completed, failed notification digest. Channel delivery should reuse the same queue and audit taxonomy, with a different recipient type. This is not Phase 1.

### Phase 3 — additional notification types and preferences

- Notify a member when a request is created but not yet decided? (Probably not; noise.)
- Notify when a new request arrives for officers (channel, not DM).
- Notify on account approval or password reset? Sensitive; needs separate design.
- Per-user category preferences and opt-out.
- Quiet hours and digest mode.
- Notification templates per guild.

This phase needs a user-facing preference table and a consent decision. It must not be smuggled into Phase 1's fixed templates.

### Phase 4 — testing and delivery diagnostics

- “Send test DM” to the signed-in administrator.
- Template preview and dry run.
- `/admin/notifications` list with filters, pagination, queue depth, last error, bulk requeue.
- Per-attempt history table if the one-row diagnostic is insufficient.
- Dead-letter export.
- Bot connectivity/status check without sending.
- Metrics and alert hooks.

### Phase 5 — operational hardening

- Shared rate limiting for multiple instances.
- A dedicated notification-queue worker process if the work ever outgrows the in-process goroutine.
- Retention policy made configurable beyond the fixed code constant.
- Delivery SLA reporting and failure-rate alarms.
- Discord application verification if the bot is ever used across many guilds (not this deployment).

---

## 11. Deployment considerations

### 11.1 Unraid and Docker

| Concern | Recommendation |
|---|---|
| Containers | **No new container.** The existing `guildbank` image runs the worker. |
| Ports | No new inbound port, no webhook, no gateway connection. |
| Outbound | HTTPS 443 to `discord.com` (already required for OAuth). DNS and certificate trust are already present. |
| Volume | `/config` unchanged. The bot token lives in SQLite beside the OAuth secret. |
| Resource use | One goroutine, one poll every 30 seconds, sequential HTTPS calls. Negligible compared with inventory reads. |
| Health | `/healthz` unchanged. `/readyz` unchanged; Discord is not a readiness dependency. |
| Shutdown | The existing 10-second server shutdown also cancels the worker. A queued row remains durable. |
| Migration | Additive SQLite settings seed plus the `DiscordNotification` table. First start after upgrade applies both under their existing runners; no data backfill. |
| Backup | MariaDB dump already contains the queue and audit. SQLite contains identities and settings. Restore both as a pair; the queue references user IDs, not copied identities. |
| Restore consequence | A restored queue may deliver notifications that were queued before the backup. Expiry and operator review limit this. If that is unacceptable, purge `Pending` rows after a restore. |
| Read-only rootfs | Unaffected: no files are written outside MariaDB and `/config`. |
| Reverse proxy | Unaffected. No new route needs public exposure; `/admin/users` is already protected. |

### 11.2 Discord setup steps

1. Create a **separate Discord application** for the bot (recommended) or, with owner approval, reuse the OAuth application.
2. Add a bot user and copy the bot token.
3. Copy the application ID.
4. On the application's **Installation** page, confirm Guild Install is enabled with the scopes and permissions you want, then invite the bot to the guild with the link that page provides — the same link `/admin/settings` shows.
5. In GuildBank Settings, set `DiscordBotClientId`, `DiscordBotToken`, confirm `DiscordGuildId`, then enable `DiscordNotificationsEnabled`.
6. Optionally use **Check bot** to validate the token.
7. Approve a test request or queue a manual message to a willing linked officer account.

No redirect URI is added for the bot. The bot never receives OAuth callbacks.

### 11.3 Configuration precedence

The bot credentials are **Settings-only**, not environment variables. This follows the existing Discord OAuth model and avoids duplicating secrets in Unraid templates, Compose files and process environments. An operator who wants fully unattended provisioning can pre-seed the SQLite `Settings` rows before first start, but that is an operational procedure, not a new configuration surface.

### 11.4 Migration ordering

```text
startup
  -> SQLite migrations through 0006 (existing)
  -> 0007_discord_notification_settings (new, additive seed)
  -> MariaDB supervisor connects
  -> MariaDB migrations through 0009 (existing)
  -> 0010_discord_notification (new, additive)
  -> Initialize repairs (unchanged)
  -> services and worker constructed
  -> HTTP server and worker start
```

If the migration fails, the existing supervisor treats it as fatal after the configured attempts. The operator follows the existing partial-migration recovery procedure. No notification work begins before the store is ready.

### 11.5 Operational troubleshooting

| Symptom | Likely cause | Remedy |
|---|---|---|
| Manual form hidden | Notifications disabled or bot config incomplete | Complete Settings; check readiness. |
| `401` / worker paused | Invalid or rotated bot token | Paste a fresh token; no rows were lost. |
| `403 recipient_unreachable` | User blocked the bot, closed DMs, or bot left the guild | Re-invite bot; ask user to allow DMs; requeue if appropriate. |
| Rows stay `Pending` | Worker paused, database unavailable, or feature disabled | Check Settings status and logs. |
| Rows become `Skipped: discord_not_linked` | User had no link at event time or unlinked before delivery | Expected; use in-app state or a manual message only if the user relinks. |
| Duplicate DM after a restart | Crash between Discord acceptance and `SentAt` | Documented at-least-once behaviour. |
| Queue grows unexpectedly | Discord outage, invalid token, or rate limiting | Check last error and queue counts; resolve provider/config issue. |
| Requests completed but no notification row | The post-commit enqueue failed (revoked grant, schema drift, deadlock, disk) | Check the error log and the `NOTIFICATION_ENQUEUE_FAILED` audit entry; the decision stands. Nothing is retried automatically; send a manual message if the member must be told. |

## 12. Future expansion considerations

The Phase 1 schema and service boundaries should anticipate these changes without implementing them:

| Future capability | Extension point | Constraint to preserve |
|---|---|---|
| Channel announcements | Add a recipient/channel abstraction; store webhook target as a secret setting or a separate `DiscordChannelDestination`. | A webhook must not be accepted from a request body; only an Administrator configures it. |
| New notification types | Extend the `NotificationType` allowlist and audit taxonomy; keep `SubjectType`/`SubjectID`. | A new type must not require changing the queue's identity or claiming logic. |
| Per-user preferences | Add a SQLite preference table keyed by `UserID` and category. | Preferences are checked at enqueue **and** delivery; a user opt-out must win over a stale queue row. |
| Templates | Add a `TemplateKey`/version column, not a mutable global template. | Already-queued messages keep their rendered text. |
| Retry/backoff policy | Move constants into Settings only if operators need to tune them. | A policy change must not cause duplicate `Sent` rows. |
| Multi-instance | `SKIP LOCKED` already prevents a double claim; a real multi-instance design still needs a shared rate limiter and a single considered owner of the queue. | SQLite identities still require a single writer/shared config; horizontal scaling is not automatically safe. |
| Diagnostics | Add `DiscordNotificationAttempt` and `/admin/notifications`. | Audit stays append-only; diagnostic tables may be purged. |
| Delivery receipts/read state | Discord does not provide read receipts for bot DMs. Do not promise them. | A sent message ID is the strongest evidence available. |
| Slash commands/interactions | Requires a public endpoint, signature verification, gateway or interaction handling. | Explicitly out of scope; do not let a notification feature grow into an interaction bot. |

The most important future-proofing decision is already made: the queue stores a **GuildBank account ID plus a generic subject**, not a Discord ID or a request-specific foreign key. That allows channel targets, other notification types and preference checks without rebuilding the queue.

---

## 13. Open questions and risks

### 13.1 Open questions for the owner

| ID | Question | Recommendation | Why it matters |
|---|---|---|---|
| OQ-1 | Separate Discord bot application, or reuse the OAuth application? | Separate. | Credential isolation and least privilege. Reuse is acceptable only with explicit risk acceptance. |
| OQ-2 | Is `DiscordGuildId` mandatory for notifications? | Yes. | The bot must share a guild with the recipient; without it, DM failure is likely and not diagnosable. |
| OQ-3 | Should a request decision be blocked if the notification row cannot be inserted? | **No** — changed in Revision 3; Revision 2 answered Yes. | Issuance is the primary operation and must not depend on notification persistence. The decision stays atomic with its own audit row; the intent is best effort, and its loss is logged and audited where possible. |
| OQ-4 | 24-hour expiry for approval/denial and manual messages? | Yes for Phase 1. | Prevents stale “approved” DMs after an outage. A per-type expiry can follow. |
| OQ-5 | Should Officers see manual-message metadata for other Officers? | Yes, with no body. | Matches shared administration and the existing audit scope. Split scopes if the owner prefers Administrator-only. |
| OQ-6 | Are 1500 characters enough for manual messages? | Yes for Phase 1. | Well under Discord's 2000-character limit and leaves template headroom. |
| OQ-7 | Should public requests get a DM using `ContactDiscord`? | No. | The field is an unverified handle, not a snowflake; sending to it would be unsafe and unrequested. |
| OQ-8 | Should a short issue say “3 of 5” or only the issued quantity? | “3 of 5”. | Matches the request UI and avoids implying the full request was issued. |
| OQ-9 | Should there be a “Send test DM” button in Phase 1? | Optional; `Check bot` is enough. | A test send is useful but belongs to the testing-tools phase; it also needs a consenting recipient. |
| OQ-10 | What is the retention period for queued message bodies? | 90 days, as a code constant. | Balances abuse investigation with privacy. Audit metadata persists. Making it a setting was considered and rejected: it would add a key, a seed, a validation rule and a control for a value nobody should tune during an incident. |

### 13.2 Risks

| Risk | Likelihood | Impact | Mitigation |
|---|---|---|---|
| A user blocks the bot or closes DMs | Medium | No delivery; officer confusion | Clear `recipient_unreachable` status; in-app request state remains authoritative. |
| Bot not invited to the guild | Medium during setup | All DMs fail | Settings readiness, `Check bot`, setup checklist, clear error. |
| Bot token leaked | Low | Unauthorized DMs from the bot | Separate app, secret storage, redaction, rotation, audit, rate limits. |
| Duplicate DM after crash | Low | Minor annoyance | At-least-once documented; immediate `Sent` write; no auto-retry of `Sent`. |
| Stale notification after long outage | Medium | Confusing DM | 24-hour expiry; no late approval announcements. |
| Officer abuses manual DMs | Low | Harassment/reputation | Rank ceiling, rate limits, audit, no bulk send, content bound. |
| Cross-store timing issue (link vs queue) | Low | Wrong or missed recipient | Event-time `DiscordLinkedAt <= Notification.EventAt` rule; current identity at send. |
| Unlink races the send after identity read | Low | A just-unlinked user may still receive one DM | Bounded 10-second HTTP window; documented, not claimed impossible. |
| MariaDB outage | Medium | Notification queue unavailable; requests also unavailable | Existing store supervisor and readiness. This is unchanged: a total MariaDB outage blocks decisions exactly as it does today, because the decision itself lives there. |
| SQLite outage | Low | Identity cannot be read; worker defers rows | Rows stay `Pending` with a 2-minute backoff and consume no attempt; the worker never treats an unreadable store as “unlinked”. |
| Notification intent lost because the queue insert failed | Low | One member receives no DM for a decision that happened | Decision unaffected by design. Bounded log line, `NOTIFICATION_ENQUEUE_FAILED` audit where writable, request detail page states it, and an officer may send a manual message. There is no automatic backfill, and that is a deliberate simplification rather than an oversight. |
| Discord API change | Low | Delivery failure | Bounded client isolates API shape; versioned `/api/v10`; tests with fake HTTP. |
| Audit noise from retries | Medium | Large audit table | Audit only terminal outcomes; retries are logs. |
| Message content in database backups | Medium | Privacy exposure | Retention purge, secret/backup access controls, no body in audit. |
| In-process limiter not shared | Low today | Weak limit after future scaling | Documented; shared limiter in the multi-instance phase. |
| Notification table grows without bound | Low | Storage/query cost | 90-day purge of terminal rows; index on status/created. |

### 13.3 Explicitly unresolved until implementation

- The exact Discord error-code mapping for DM failures should be verified against a real bot and documented with the observed status/error pairs. The design's mapping is intentionally conservative.
- `Check bot` now covers both facts it needs: `GET /users/@me` proves the token and `GET /guilds/{guildId}` proves guild membership. What remains unconfirmed is the exact status Discord returns for a bot that is in the guild but cannot open a DM with a given user; that observation only affects the wording of an already-terminal `recipient_unreachable` outcome.
- The 5-per-actor-per-hour manual limit should be confirmed against the guild's real volume. Phase 1 volumes are tiny; the value is deliberately conservative and is the only throttling constant.

---

## 14. Implementation acceptance and test plan (for a later change)

This section defines what “done” should mean when the design is implemented. It does not authorize implementation.

### 14.1 Acceptance criteria

| # | Criterion |
|---|---|
| AC-1 | With `DiscordNotificationsEnabled=false`, no notification row is created, no worker HTTP call is made, and every existing request/account flow behaves exactly as before. |
| AC-2 | A member request approval with a successful enqueue creates exactly one `REQUEST_APPROVED` row with the correct rendered item, request character name, issued quantity and optional officer note. |
| AC-3 | A short approval renders `3 of 5` and the actual issued quantity, never the requested quantity alone. |
| AC-4 | A member request denial with a successful enqueue creates exactly one `REQUEST_DENIED` row with the requested quantity and the mandatory denial reason. |
| AC-5 | A public request creates no notification row and shows the public-request explanation on the detail page. |
| AC-6 | The decision, its inventory movement and its `REQUEST_COMPLETED` / `REQUEST_DENIED` audit commit or roll back together. |
| AC-7 | The worker never calls Discord while a MariaDB transaction is open. |
| AC-8 | A linked member with a healthy bot receives the DM; the row records `Sent`, the Discord user ID and the message ID. |
| AC-9 | A member with no link is `Skipped` / `discord_not_linked` and receives no DM. |
| AC-10 | A member who unlinks before delivery is skipped. |
| AC-11 | A member who links or relinks after `Notification.EventAt` is skipped, even if currently linked. |
| AC-12 | A disabled, pending or deleted account is skipped with a bounded reason. |
| AC-13 | Transient failures retry with the documented backoff up to exactly 6 attempts; a terminal recipient failure stops without a retry storm. |
| AC-14 | A `401` pauses the worker without exhausting retry attempts; fixing the token resumes delivery. |
| AC-15 | A row that cannot be delivered within 24 hours becomes `Expired` and is audited once. |
| AC-16 | A failed row can be requeued by an authorized officer; the action is audit `NOTIFICATION_REQUEUED`. |
| AC-17 | Manual messages are available only on a linked, in-reach account and only when notifications are configured. |
| AC-18 | Manual send without CSRF fails; manual send by a non-Officer fails; target above the actor's rank fails. |
| AC-19 | Manual message content is bounded, control-character checked and never rendered unescaped. |
| AC-20 | No route accepts a Discord user ID, channel ID or webhook URL. |
| AC-21 | Audit queued/sent/failed/skipped/requeued/enqueue-failed events are visible in the correct scope; message bodies are absent. |
| AC-22 | Account and request pages render status without failing when the notification queue is unavailable. |
| AC-23 | The bot token is never returned by `/api/v1/settings`, never logged and never stored in audit. |
| AC-24 | The MariaDB migration is additive, idempotent under the existing runner, and does not alter existing tables. |
| AC-25 | The worker stops on shutdown and a restart resumes pending rows without redelivering `Sent` rows. |
| AC-26 | Re-submitting the same manual-message form (same nonce) produces one queued row and one audit event, and the second submit shows the original result rather than an error. |
| AC-27 | A seventh manual message by the same Officer within a rolling hour is refused with a bounded notice; no queue row and no audit event is created. |
| AC-28 | The running router exposes no notification JSON route: no list, no detail, no JSON manual-send and no JSON retry. Server-rendered panels are the only readers. |
| AC-29 | An unreadable SQLite identity store leaves the row `Pending`, consumes no attempt and schedules a 2-minute retry; it is never recorded as `discord_not_linked`. |
| AC-30 | With the notification insert forced to fail, an approval still returns `303`, the request is `Completed`, stock is issued and the response body is identical to the success path. The failure is logged, and when the audit table accepts the write a `NOTIFICATION_ENQUEUE_FAILED` entry exists with the request's correlation ID. |
| AC-31 | With the notification insert forced to fail, a denial still returns `303` and the request is `Denied`; a failed manual message returns a bounded form error and writes no queue row. |
| AC-32 | A forced failure of the `REQUEST_COMPLETED` / `REQUEST_DENIED` audit insert still rolls the decision back; AC-30 does not weaken the existing audit guarantee. |

### 14.2 Test plan

| Layer | Tests |
|---|---|
| Domain/service | Render approval/denial/manual text; optional note; short issue; 1500/2000 bounds; control characters; dedupe keys; error-code mapping; eligibility matrix. |
| Transaction | Approval with enqueue success; forced enqueue failure leaves the decision committed and the response unchanged; forced decision-audit failure still rolls the decision back; denial likewise; manual enqueue failure returns a form error; `NOTIFICATION_ENQUEUE_FAILED` written when only the notification insert fails; public request skips enqueue; disabled feature skips enqueue. |
| Worker | Claim with due/not-due rows; `SKIP LOCKED` behavior; success; 429 pause; 401 pause without attempt burn; 5xx backoff to exactly 6 attempts; 403 terminal; SQLite read error defers without burning an attempt; expiry; requeue; graceful stop. |
| Repository | Migration manifest; table/indexes/constraints; unique dedupe on the manual nonce; due-page query; subject lookup; recipient lookup; retention purge; no `SELECT *`. |
| API | HTML manual send; CSRF; role matrix; rank ceiling; malformed/oversized message; nonce replay; 5/hour actor limiter; notice redirect; retry ownership; server-rendered status panel; absence of notification JSON routes. |
| Templates | Escaping of item/name/error text; form hidden when not linked/ready; out-of-reach warning; empty state; public request explanation; no message body in history. |
| Audit | Exact event allowlist (six events); correlation with request events; actor `system` for delivery; `NOTIFICATION_ENQUEUE_FAILED` carries no body, no length and no `notificationId`; no body; officer scope; administrator scope. |
| Integration | Live MariaDB migration; fake Discord HTTP server for create-DM/send; optional manual staging test against a private Discord guild and consenting account. |
| Regression | Discord link/unlink, passwordless lockout, request approval/denial, audit viewer, settings secret redaction and `/readyz` remain unchanged. |

Unit tests must never call the real Discord API. The bot client is an interface; the platform client is tested with `httptest`. A real-guild test is an opt-in staging exercise, because it needs a bot token and a consenting Discord user.

### 14.3 Suggested implementation boundary

| Area | Expected change when implemented |
|---|---|
| Domain | Notification model, types, statuses, validation and message rendering. |
| Service | `discord_notification.go`: enqueue helpers, manual send, retry, worker, eligibility and audit payloads. One small post-commit integration point in `admin_request.go`: a best-effort enqueue call after the decision commits, plus the `NOTIFICATION_ENQUEUE_FAILED` audit payload. |
| Repository | `internal/repository/mariadb/notifications.go`, additive `0010_discord_notification.sql`, and SQLite `0007_discord_notification_settings.sql`; SQLite read-only use of existing identity methods. |
| Platform | `internal/platform/discord/bot.go` (bounded REST client) and `platform/app` worker construction. |
| API | Form handlers for manual send and retry in `users.go` or a small `admin_notifications.go`; server-side read helpers feeding the account and request panels; settings validation. No notification JSON handler and no status DTO. |
| Web | Discord Status section and notification history in `admin_user_detail.html`; notification panel in `admin_request_detail.html`; settings block; CSS only if the existing classes are insufficient. |
| Audit | Six event names added to `OfficerAuditEventTypes`; exact-list tests updated deliberately. |
| Docs | README Discord bot setup, ProjectStatus entry, DatabaseDesign table entry, deployment/backup note, operator troubleshooting. |

### 14.4 Non-negotiable invariants for the implementer

1. Discord is never contacted inside a MariaDB transaction or a SQLite write.
2. The queue stores an account ID, never a browser-supplied Discord ID.
3. The current identity is re-read from SQLite at delivery; the event-time link rule is enforced against `Notification.EventAt`, never against the queue insertion time.
4. `Sent` is written immediately after Discord returns a message ID; it is never retried.
5. The decision and its own audit row are the business commit. A notification persistence failure and a Discord delivery failure are both non-fatal: the first is logged and audited where possible, the second is retried by the worker. Neither may block, reverse or turn into an error for an approval, a denial or an issuance. Only a MariaDB failure that prevents the decision transaction itself blocks a decision, exactly as it does today without this feature.
6. `/readyz` never fails because Discord is unavailable.
7. Message bodies never enter audit, logs or API responses; audit records the length, not the text and not a digest of it.
8. CSRF, rank ceiling, the manual-message nonce, the 5-per-hour actor limit and the closed audit allowlist are not weakened for convenience.
9. The feature is off by default and its migration is additive.
10. At-least-once delivery is documented; exactly-once is not claimed.
11. Phase 1 exposes no notification JSON API. Adding one later is additive; adding one now adds a contract with no caller.
12. A notification intent that was never stored is never invented later. No backfill, no reconciliation sweep, no dead-letter queue and no recovery screen exists, by design. The enqueue failure is logged, audited where possible, and visible on the request page.

### 14.5 Final recommendation

**Adopt the integrated, REST-only Discord bot worker with a MariaDB notification queue and SQLite identity re-validation.**

It is the best fit for GuildBank because it:

- preserves the existing single-container Unraid deployment;
- keeps approval, denial and issuance independent of both Discord availability and notification-persistence availability;
- reuses the existing identity, request, audit, settings and authorization models;
- requires one additive table and a small bounded HTTP client rather than a new service;
- gives officers the manual-message action exactly where they already administer an account;
- leaves a clean path to channel notifications, preferences and diagnostics without restructuring Phase 1.

Two trade-offs must be accepted explicitly and are documented rather than hidden. The first is **at-least-once delivery**: a crash after Discord accepts a message but before GuildBank records the message ID can produce a duplicate DM. The alternative — suppressing retries after an ambiguous failure — risks silent loss, which is worse for an approval notification. The second is **best-effort enqueue**: a notification intent that cannot be written is lost, and nothing later reconstructs it. The alternative — aborting the decision so the intent can never be lost — makes inventory issuance depend on the notification subsystem, which is the wrong failure for a guild bank. A recorded approval with no DM is recoverable by an officer; an approval that cannot be performed is not.

---

*End of design. No implementation is included or authorized by this document.*
