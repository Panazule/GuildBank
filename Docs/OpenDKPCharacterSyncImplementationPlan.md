# OpenDKP Character Roster Sync — Phase 1 Implementation Plan

**Status:** implemented 2026-11-29. The Phase 1 migration, client, service,
settings, profile suggestions, Administrator diagnostics/refresh and the
additional Officer/Administrator character list are present with tests. This
document remains the implementation plan; the delivered result, extensions and
limitations are recorded in §11.

**Approved inputs:** the design document as written, plus the owner's answers to its seven
open questions (`OQ-1`…`OQ-7`, design §16). Those answers are recorded in §1.2; the frozen
behavioural decisions `D-ODK-1`…`D-ODK-12` (design §15) are carried through unchanged.

**Scope:** Phase 1 ("P1 — v1" in design §11.4) only — the additive SQLite cache, the OpenDKP
client, the roster service, the `<datalist>` on `/account/profile`, and the read-only status
block plus manual **Refresh** on `/admin/settings`.

**Non-goals:** the Phase 2 JSON endpoint and type-ahead asset; the Phase 3 reconciliation
report and daily ticker; suggestions on the public request form; any change to
`UserCharacters`, `CharacterService`, name validation, authentication, `/readyz`, the audit
trail or the MariaDB guild store; any storage of the OpenDKP `User` handle; any enforcement
of roster membership.

---

## 1. Scope and constraints

### 1.1 What Phase 1 changes, in one table

| Layer | Change | Reversible by |
|---|---|---|
| SQLite schema | one additive migration creating `OpenDkpRoster` and `OpenDkpRosterSync` | dropping two cache tables (optional) |
| `internal/platform/opendkp` | new bounded HTTP client (no new dependency) | deleting the package |
| `internal/service` | new `RosterService` + three setting definitions | deleting the service and definitions |
| `internal/repository/sqlite` | four new methods on `Store` + one migration | deleting the methods |
| `internal/api` | one new `Deps` field, one new settings-page route, two view-model additions | reverting the release |
| `internal/web/templates` | one attribute and one conditional block on the profile page; one status block on the settings page | reverting the release |
| Members | nothing, unless an Administrator enables the feature | leave `OpenDkpEnabled = false` |

The feature ships **off**. With `OpenDkpEnabled = false` (the migrated default) there is no
network call, no roster query, no extra HTML and no new log line: the deployment is
observably identical to today. That property is a release gate, not a nicety (§7.2, §10.1).

### 1.2 Approved owner decisions (OQ-1…OQ-7)

| OQ | Question (design §16) | Approved answer | Where this plan depends on it |
|---|---|---|---|
| OQ-1 | Store `Class`/`Level` although v1 does not show them? | **Yes.** Store `ClassName`, `Level`, `RankLabel` as nullable, display-only columns | §2.1 (columns), §4.1 (`RosterEntry`) |
| OQ-2 | Exclude all accounts' claimed names, or only the member's own? | **All accounts' names.** `NOT EXISTS (SELECT 1 FROM UserCharacters …)` with no `UserID` predicate | §2.3, §7.1 (repository test) |
| OQ-3 | Is bulk disclosure of the roster to signed-in members acceptable? | **Yes for signed-in members; not for public visitors** | §5.1 (profile only), §1.3 |
| OQ-4 | Should the public request form also offer suggestions? | **No.** Deferred to Phase 2 with its own decision | §1.3, §8 (risk R-6) |
| OQ-5 | Is a 5,000-name datalist cap the right switch point to Phase 2? | **Yes**, with the real roster size measured after the first sync | §3.7, §6.2 (status shows the count) |
| OQ-6 | One roster URL setting, or base URL plus guild slug? | **One URL setting** (`OpenDkpRosterUrl`) | §6.1 |
| OQ-7 | Is a scheduled daily refresh wanted despite the lazy design? | **No in v1.** No ticker, no goroutine at startup | §3.5, §4.4 |

Two consequences worth stating plainly, because they are the ones a reviewer will check:

- OQ-2 makes the dropdown disclose which names are already claimed, in bulk, to any signed-in
  member. That is the approved trade (design §6.5): the same fact is already available one
  name at a time through the existing `409`, and the audience is the guild.
- OQ-7 means an idle installation makes **zero** OpenDKP requests and a busy one makes at
  most one per TTL. The only thing lost is a warm cache for the first reader after expiry.

### 1.3 Things the implementation must not do

These are design §2.3 and §11.5 expressed as review checks. A change that violates any of
them is not Phase 1:

1. No write to `UserCharacters` from any roster code path, and no read of the roster on any
   write path (`Add`, `Remove`, `RemoveForUser`).
2. No roster lookup in an authorization decision, a route guard, a role mapping or a
   notification target.
3. No audit row (`CHARACTER_ADDED` / `CHARACTER_REMOVED` stay the only character events) and
   no `AuditOutbox` or MariaDB write of any kind.
4. No `/readyz` check, no health-service change, no new environment variable, no new port.
5. No member-visible error, banner, badge or "OpenDKP is down" text; a failed lookup renders
   the page exactly as today.
6. No suggestions on `/request/new` or any public page (OQ-4): `request_form.html` is not
   touched.
7. No `User` field in the struct, the database, the logs or the page, and no raw provider
   body in any log line or view model.
8. No JavaScript, no new static asset, no CSP change: `<datalist>` only.
9. No blocking network call on a request path, including the manual refresh (bounded client
   timeout, bounded context, §3.8).
10. No new Go module dependency: `net/http`, `encoding/json`, `sync`, `context` only.

### 1.4 Assumptions this plan makes about the environment

| Assumption | Evidence in the repository | If it is wrong |
|---|---|---|
| Migrations run before the listener binds | `platform/app/app.go` calls `appStore.Migrate` before `NewRouter`; `repository/sqlite/migrate.go` is forward-only and atomic per file | low risk: the migration still runs first |
| The expected schema version is the embedded file count | `latestSchemaVersion` in `repository/sqlite/phase1_test.go` counts the globbed files | no version constant to edit for `0006`; if this changes, one constant moves |
| Migration files are split on `;` after `--` comments are stripped | `splitStatements` in `migrate.go` | a semicolon inside a literal would break a file; §2.1 contains none |
| `SettingDefinition.Default` is never materialised | `api.views.settingViews` and `formValues` read stored rows only | the seeded rows in §2.2 would be redundant, not harmful |
| Services may not import a repository package | `api/importguard_test.go`; services take interfaces (`CharacterStore`, `SettingsStore`) | the roster service defines its own store interface, as this plan does |
| The process uses one SQLite connection | `Store.Open` calls `db.SetMaxOpenConns(1)` | a refresh write would not block page reads; it does, hence §3.6 |
| Go is new enough for `context.WithoutCancel` | `go.mod` declares `go 1.27.3` | fall back to `context.Background()` for the detached refresh context |

---

## 2. Schema and migration

One additive SQLite migration. No MariaDB migration, no `ALTER TABLE`, no table rebuild and
no data movement: nobody is signed out and no existing row changes.

### 2.1 `internal/repository/sqlite/migrations/0006_opendkp_roster.sql`

New file. It creates the two cache tables, seeds the one-row sync table and seeds the three
settings rows (§2.2).

```sql
-- 0006_opendkp_roster.sql
-- OpenDKP character roster cache (Phase 1). Two additive tables in SQLite, next to
-- UserCharacters: the roster the profile page offers as a suggestion, and the
-- one-row diagnostics row the settings page reads.
--
-- A cache, not a record. Nothing here is authoritative, nothing here is joined to
-- Users for an authorization decision, and the whole of it can be rebuilt by one
-- refresh. The OpenDKP User handle is deliberately not stored.

CREATE TABLE OpenDkpRoster (
    CharacterName      TEXT    NOT NULL COLLATE NOCASE PRIMARY KEY,
    OpenDkpCharacterId INTEGER NULL,
    ClassName          TEXT    NULL,
    Level              INTEGER NULL,
    RankLabel          TEXT    NULL
);

CREATE TABLE OpenDkpRosterSync (
    SingletonId    INTEGER PRIMARY KEY CHECK (SingletonId = 1),
    LastAttemptAt  TEXT    NULL,
    LastSuccessAt  TEXT    NULL,
    CharacterCount INTEGER NOT NULL DEFAULT 0,
    SkippedCount   INTEGER NOT NULL DEFAULT 0,
    DuplicateCount INTEGER NOT NULL DEFAULT 0,
    LastErrorCode  TEXT    NULL,
    LastErrorAt    TEXT    NULL,
    SourceUrl      TEXT    NULL,
    ETag           TEXT    NULL
);

INSERT INTO OpenDkpRosterSync (SingletonId) VALUES (1);
```

Design notes the implementer must not "improve" away:

- **`COLLATE NOCASE` on the primary-key column** is what makes `Geezeer` and `geezeer` one
  row and gives `ORDER BY CharacterName` a case-insensitive index. It mirrors
  `ux_user_characters_name` in `migrations/0003_user_profiles.sql`. Do not add a surrogate
  key, an `AUTOINCREMENT` or a second unique index.
- **`Level` has no `CHECK`** (design §9.1): EverQuest keeps raising the cap, and a constraint
  on a display-only column would eventually reject valid provider data. The client normalises
  implausible values to `NULL` (§3.4).
- **`OpenDkpRosterSync` is one row** (`CHECK (SingletonId = 1)`) rather than key/value rows:
  the settings page reads every field together and a refresh writes them together.
- **The seed row** means `RosterSyncStatus` never has to handle `sql.ErrNoRows`; a fresh
  install reports "never refreshed" (both timestamps `NULL`, counts `0`).
- **No index on `ClassName`, `Level` or `RankLabel`** (design §9.2). A few thousand rows do
  not need one and v1 does not group by them.
- **Timestamps are `TEXT` in `time.RFC3339Nano`**, written with `formatTime` and read with
  `parseTime` from `repository/sqlite/users.go`, like every other table.

Version bookkeeping: `migrate.go` sorts `migrations/*.sql` and sets `PRAGMA user_version` to
the file's index, so this file becomes version `6` automatically and `latestSchemaVersion` in
`phase1_test.go` picks it up with no edit. Do not hand-edit a version constant.

### 2.2 Settings rows (same migration, three `INSERT`s)

The design says settings need no migration because they are an allowlist, not a schema
object. That is true of the *definitions*; it is not true of the *rows*. `settingViews` and
`formValues` in `internal/api/views.go` read stored rows only — `SettingDefinition.Default` is
documentation and is never materialised — so without seeded rows the new fields would render
as empty boxes and the default roster URL would be invisible to the operator. Seeding them in
`0006` keeps one migration, keeps `0001`'s seeding style, and makes the default URL the value
the browser shows:

```sql
INSERT INTO Settings (SettingKey, SettingValue, SettingType, IsSecret, ModAt, ModBy) VALUES
    ('OpenDkpEnabled',            'false',                                               'boolean', 0, '2026-01-01T00:00:00Z', 'system'),
    ('OpenDkpRosterUrl',          'https://api.opendkp.com/clients/aeternus/characters', 'url',     0, '2026-01-01T00:00:00Z', 'system'),
    ('OpenDkpRosterRefreshHours', '24',                                                  'integer', 0, '2026-01-01T00:00:00Z', 'system');
```

`url` and `boolean` and `integer` are all in the `SettingType` CHECK constraint of
`0001_phase1.sql`, so no schema relaxation is needed.

The three settings stay in `service.SettingDefinitions` as the source of labels, order and
validation (§6.1). A fork with a different guild edits one URL on the settings page; the string
`aeternus` exists nowhere in Go code.

Nothing else is seeded and `SetupComplete` is not touched: setup state is telemetry (`D-02`)
and is not part of this feature.

### 2.3 Read query shape

v1 renders the whole list, so there is no search predicate. The only non-obvious statement is
the claim exclusion required by OQ-2:

```sql
SELECT r.CharacterName
FROM OpenDkpRoster r
WHERE NOT EXISTS (SELECT 1 FROM UserCharacters uc
                  WHERE uc.CharacterName = r.CharacterName)
ORDER BY r.CharacterName COLLATE NOCASE
LIMIT ?;
```

Both sides are `NOCASE`, so the comparison is case-insensitive without a `LOWER()` call and
`ux_user_characters_name` serves the subquery. The limit is the datalist cap (§3.7); the
`ORDER BY` makes a capped list deterministic, so two renders of the same cache agree.

### 2.4 Migration test

`internal/repository/sqlite/migration_0006_test.go` (new), following the shape of
`migration_0005_test.go`: open a temporary store, apply the earlier migrations by hand, insert
a user plus two `UserCharacters` rows, then run `store.Migrate` and assert:

1. the returned version equals `latestSchemaVersion(t)`;
2. both tables exist in `sqlite_master`, `OpenDkpRosterSync` has exactly one row and
   `OpenDkpRoster` is empty;
3. the three settings rows exist with `false`, the Aeternus URL and `24`;
4. the pre-existing rows survived — the same two character rows, the same user, the same
   session count — proving nothing cascaded;
5. inserting `Geezeer` then `geezeer` fails on the second row (NOCASE primary key), and a
   second `OpenDkpRosterSync` row is refused by the `CHECK`;
6. `Level` accepts a large value (`250`), proving no cap was invented.

`internal/repository/sqlite/phase1_test.go` needs no edit: it derives the version and asserts
only the tables it cares about.

---

## 3. Synchronisation

### 3.1 Package and constructor

New package `internal/platform/opendkp`, laid out like `internal/platform/discord`:

```go
// internal/platform/opendkp/client.go
package opendkp

type Client struct {
    http    *http.Client
    version string
    now     func() time.Time // test seam, as in the services
}

// NewClient mirrors discord.NewClient: a nil *http.Client falls back to a
// package-level client with the same bounded timeout, and version feeds the
// User-Agent.
func NewClient(httpClient *http.Client, version string) *Client
```

Mirroring `discord/client.go` is not cosmetic: that file already solved the
"third-party JSON over HTTPS, never trust the body" problem in this codebase, and a second,
different pattern would be a second thing to review. Concretely, copy these habits — a
package-level `defaultHTTPClient` with `Timeout: 10 * time.Second`, a `nil` receiver
fallback, `io.LimitReader` on the body, `http.NewRequestWithContext`, error bodies truncated
to 512 bytes, and a single exported method that returns typed errors rather than `error`
strings a caller has to parse.

The only exported method:

```go
type Result struct {
    Entries    []domain.RosterEntry // valid, normalised, possibly case-duplicates
    Skipped    int                  // records rejected by the name rule
    NotModified bool                // 304: caller must not write the roster
    ETag       string               // "" when the provider sends none
    SourceURL  string               // the URL actually requested, for OpenDkpRosterSync
}

func (c *Client) FetchRoster(ctx context.Context, url, etag string) (Result, error)
```

`FetchRoster` returns `error` only as `*ClientError{Code, Status, RetryAfter, Excerpt}`
(§3.3). It performs **exactly one** GET and never retries; retry policy belongs to the service
(§3.5). It never returns a partial `Result` alongside an error.

### 3.2 Request contract

| Element | Value | Why |
|---|---|---|
| Method / URL | `GET` on the configured `OpenDkpRosterUrl`, unmodified | the operator owns the URL; no path building in code |
| `Accept` | `application/json` | makes a WAF challenge visibly non-JSON |
| `User-Agent` | `GuildBank/<version>`, where `<version>` is the build version already passed to `app.Options` | identifiable, and matches what the Discord client sends |
| Conditional header | `If-None-Match: <stored ETag>` when the sync row has one | a `304` is a free refresh |
| Timeout | 10 s, from the client's `http.Client.Timeout`, not a fresh context deadline | one place to change, same as Discord |
| Body limit | `io.LimitReader(body, 8<<20)` plus a byte counter that detects overflow | an endless response cannot exhaust memory |
| Record limit | 20,000 records, counted while decoding | bounds the write transaction |
| Credentials | none | the endpoint is public; no secret is stored, logged or sent |
| Redirects | default `http.Client` policy | HTTPS→HTTPS redirects are fine; the URL is operator-controlled |

When the body exceeds 8 MiB the client stops reading and returns `too_large`; it must not
decode a truncated buffer.

### 3.3 Error codes and the typed error

`internal/domain/opendkp.go` owns the vocabulary so the service, the repository and the views
share one set of strings:

```go
const (
    RosterErrorDisabled      = "disabled"
    RosterErrorUnreachable   = "unreachable"
    RosterErrorTimeout       = "timeout"
    RosterErrorNotFound      = "http_404"
    RosterErrorRateLimited   = "http_429"
    RosterErrorServer        = "http_5xx"
    RosterErrorClient        = "http_4xx"
    RosterErrorInvalidJSON   = "invalid_json"
    RosterErrorTooLarge      = "too_large"
    RosterErrorEmptyRoster   = "empty_roster"
    RosterErrorShapeMismatch = "shape_mismatch"
    RosterErrorStore         = "store_error"
    RosterErrorSkippedCap    = "datalist_capped"
)
```

Mapping rules (all from design §5.2, plus two codes this plan adds):

| Condition | Code |
|---|---|
| `errors.Is(err, context.DeadlineExceeded)` or a client timeout | `timeout` |
| any other `http.Client.Do` error (DNS, refused, TLS) | `unreachable` |
| `404`, `410` | `http_404` |
| `429` | `http_429` (honour `Retry-After` up to the backoff cap) |
| `503` and any other `5xx` | `http_5xx` |
| other non-2xx | `http_4xx` |
| `json.Decode` failure, or a body that is not a JSON object/array of records | `invalid_json` |
| body > 8 MiB or > 20,000 records | `too_large` |
| decoded array empty | `empty_roster` |
| shape check (§3.4) fails | `shape_mismatch` |
| `Settings` read or SQLite failure during refresh | `store_error` — **added by this plan**, because "the database is busy" is not `unreachable` and must not be reported as a provider fault |
| roster names exceed the datalist cap | `datalist_capped` — **added by this plan**, so the admin block can explain why no list appears (design §6.6, §13.2 "above 5,000 names … diagnostics say why") |

`ClientError.Excerpt` holds at most 512 bytes of the response body for a **DEBUG** log line
only. It is never written to `OpenDkpRosterSync`, never rendered, and never passed to a view
model (design §5.4 rule 5). This is plan decision **PD-3**.

### 3.4 Parsing, normalisation and the shape check

Decoding is deliberately forgiving about *shape* and strict about *meaning* (design §5.4).

The provider publishes no contract, so the record type decodes into a struct of five unexported
fields and matches keys **case-insensitively** (`Name`, `name`, `NAME`; `CharacterId`,
`character_id`, `characterid`), ignoring every other key. That is plan decision **PD-4**:
without it, a camelCase→snake_case change upstream would produce 100% `shape_mismatch` rather
than a working refresh, which is the drift the shape check exists to survive.

Normalisation, applied per record **before** the shape counters:

| Field | Rule | Result |
|---|---|---|
| `name` | `domain.NormalizeCharacterName`, then `domain.ValidateCharacterName` (3–15 letters) | invalid → record skipped, `Skipped++`; the stored value is the **normalised** name so the datalist matches `ux_user_characters_name` |
| `characterID` | `<= 0` → `nil` | nullable `OpenDkpCharacterId` |
| `class` | `strings.TrimSpace`, `""` → `nil`, truncated to 64 bytes | nullable `ClassName` |
| `level` | `< 1` or `> 1000` → `nil` | nullable `Level`; no game-cap assumption (§2.1) |
| `rank` | `strings.TrimSpace`, `""` → `nil`, truncated to 32 bytes | nullable `RankLabel` |
| `user` and anything else | dropped at ingest | never reaches SQLite, logs or the page (design §2.2, `D-ODK-3`) |

The shape check then runs in this order and aborts the whole payload (cache untouched) rather
than applying part of it:

1. If no record has a non-empty name key at all → `shape_mismatch` (the field moved).
2. If more than 10% of records have a missing or empty name → `shape_mismatch`.
3. If zero records survived the name rule → `shape_mismatch` (the name now means something
   else), **unless** the array was empty, which is `empty_roster` (§3.3).
4. If **more than 25%** of records were rejected by the name rule → `shape_mismatch`.
   **Plan decision PD-5:** the ratio test applies only when the payload has **20 or more
   records**. Below that a guild with one oddly-named alt would otherwise fail the refresh
   forever; rule 3 still rejects a payload that is entirely unusable.

`Result.Skipped` is the count from the name rule and becomes `OpenDkpRosterSync.SkippedCount`.
Duplicates are **not** removed here: the first row wins in the swap (`INSERT OR IGNORE`) and the
difference between attempted and inserted rows becomes `DuplicateCount` (§3.6). That keeps the
client free of database semantics and makes the duplicate count honest.

### 3.5 Refresh decision: TTL, backoff, single flight

State lives in `RosterService` only, in memory, where the design says it belongs (§5.5) — a
restart is a legitimate reason to try again:

```go
type RosterService struct {
    settings *SettingsService
    store    RosterStore
    client   *opendkp.Client
    log      *slog.Logger
    base     context.Context // process-scoped, from app.Run
    now      func() time.Time
    mu         sync.Mutex
    refreshing bool
    failures   int       // 0..3, drives the backoff
    retryAfter time.Time // zero = no backoff
    lastManual time.Time
}
```

`MaybeRefresh(ctx)` — called from the profile read path, never awaited:

1. Read settings via `s.settings.Values(ctx)`; if `OpenDkpEnabled` is not `"true"`, or
   `OpenDkpRosterUrl` is blank, or the URL does not parse as `https`, return immediately.
   Nothing is fetched and nothing is written; `Status` reports `disabled`.
2. Parse `OpenDkpRosterRefreshHours`; on any failure use 24. This read happens on **every**
   decision, so changing the setting needs no restart (design §10.4).
3. Under the mutex: if `refreshing`, return (single flight); if
   `!s.retryAfter.IsZero() && now.Before(s.retryAfter)`, return (backoff).
4. `state, err := s.store.RosterSyncStatus(ctx)`; if `err == nil` and `state.LastSuccessAt` is
   set and `now.Sub(*state.LastSuccessAt) < ttl`, return — fresh, so no fetch and no write.
5. Set `refreshing = true`, start `go s.refresh()` and return. The goroutine clears the flag
   with a `defer`, so a panic in the swap cannot wedge the feature permanently.

`refresh` performs exactly one `FetchRoster` and then either the swap (§3.6) or the failure
upsert:

| Outcome | Effect on memory state | Effect on the cache |
|---|---|---|
| `200`, shape check passed | `failures = 0`, `retryAfter` cleared | replaced in one transaction |
| `304 Not Modified` | success: `failures = 0` | untouched; timestamps and `ETag` updated |
| any error code | `failures++`, `retryAfter = now + backoff(failures)`; a `429`/`503` with `Retry-After` may push it **later**, never earlier | untouched; `LastAttemptAt`, `LastErrorCode`, `LastErrorAt` upserted |

Backoff: 5 min → 15 min → 60 min (cap), no jitter (one instance per database, so a stampede is
not a real risk here), and `Retry-After` is honoured up to the same 60 min cap.

`Refresh(ctx, actor string)` — the Administrator button:

- **rate limit:** if `now.Sub(lastManual) < 60*time.Second`, return `ErrRefreshThrottled`;
- **single flight:** if `refreshing`, return `ErrRefreshBusy`; the handler maps both to the same
  notice, because from the operator's point of view the answer is the same ("a refresh is
  already running, or one just ran — try again in a minute");
- otherwise run the same `refresh` path **synchronously**, so the redirect can report the
  outcome, bypassing both the TTL and the backoff;
- clear `failures` and `retryAfter` on success (**PD-6**) — otherwise an operator who has just
  proved that a fixed URL works would still leave the automatic path quiet for an hour;
- one INFO log with the actor name; no audit row and no MariaDB write (design §7.3).

No ticker, no startup fetch, no goroutine before the listener binds (`D-ODK-12`, OQ-7).

### 3.6 The swap transaction

All parsing, normalising, filtering and shape checking happens **before** the transaction
opens, so the write is one short burst that cannot interleave network time with the SQLite
writer lock (design §10.3):

```go
tx, err := s.db.BeginTx(ctx, nil)   // deferred BEGIN; the store is single-connection
defer tx.Rollback()                 // no-op after Commit
tx.ExecContext(ctx, `DELETE FROM OpenDkpRoster`)

stmt, err := tx.PrepareContext(ctx,
    `INSERT OR IGNORE INTO OpenDkpRoster
        (CharacterName, OpenDkpCharacterId, ClassName, Level, RankLabel)
     VALUES (?, ?, ?, ?, ?)`)
inserted := 0
for _, e := range entries {
    res, err := stmt.ExecContext(ctx, e.Name, e.OpenDkpCharacterID, e.ClassName, e.Level, e.RankLabel)
    n, _ := res.RowsAffected()
    inserted += int(n)              // 0 for a case-duplicate
}
duplicate := len(entries) - inserted
```

then the single-row upsert, which must set every field of a successful sync in one statement:

```sql
INSERT INTO OpenDkpRosterSync
    (SingletonId, LastAttemptAt, LastSuccessAt, CharacterCount, SkippedCount,
     DuplicateCount, LastErrorCode, LastErrorAt, SourceUrl, ETag)
VALUES (1, ?, ?, ?, ?, ?, NULL, NULL, ?, ?)
ON CONFLICT (SingletonId) DO UPDATE SET
    LastAttemptAt  = excluded.LastAttemptAt,
    LastSuccessAt  = excluded.LastSuccessAt,
    CharacterCount = excluded.CharacterCount,
    SkippedCount   = excluded.SkippedCount,
    DuplicateCount = excluded.DuplicateCount,
    LastErrorCode  = NULL,
    LastErrorAt    = NULL,
    SourceUrl      = excluded.SourceUrl,
    ETag           = excluded.ETag;
```

Rules that matter more than the SQL:

- **One transaction.** A failure between `DELETE` and `Commit` leaves the previous snapshot
  intact — the property the "accidental wipe" risk (design §13.1) depends on, and the one the
  repository test asserts by forcing a rollback.
- **`CharacterCount` is `inserted`**, not `len(entries)`: the settings block must show what a
  member can actually be offered, and a case-duplicate is not offerable twice.
- **`SourceUrl` is the URL that produced the snapshot**, so a later settings edit cannot
  misattribute the cache (design §9.1).
- **The failure path never deletes.** It is a separate one-row upsert of `LastAttemptAt`,
  `LastErrorCode` and `LastErrorAt`; `CharacterCount`, `ETag` and `LastSuccessAt` keep their old
  values, which is what makes "stale but serving" visible.
- **A `304` writes only `LastAttemptAt`/`LastSuccessAt`** — no delete, no insert, no count
  change (design §13.2).
- **Shrink warning:** if the previous `CharacterCount >= 10` and `inserted < previous/2`, the
  swap is applied and a WARN is logged with both counts (design §5.3). Applied because guild
  pruning is real; logged because the operator should see it.

**Contention note specific to this codebase:** `Store.Open` calls `db.SetMaxOpenConns(1)`, so
the swap holds *the* connection for its duration and a concurrent profile read waits on it.
That is why the loop above is one prepared statement inside one transaction with no `SELECT`s
between inserts, and why the design's "parse first" rule is a hard requirement rather than an
optimisation. At 5,000 rows the write is tens of milliseconds, once per TTL. Do not add a
per-row `SELECT` or a `COUNT(*)` inside the loop; `RowsAffected` already gives the numbers.

### 3.7 The datalist cap and the exclusion

`RosterDatalistCap = 5000` in `internal/service/opendkp.go` (OQ-5). `Suggestions` asks the store
for `cap+1` rows: if it gets `cap+1` back it returns `nil` (no `<datalist>`, page identical to
today) and `Status` sets `DatalistCapped` so the settings block can say "roster exceeds the
5,000-name suggestion cap; Phase 2 is required". `domain.RosterErrorSkippedCap` exists only as
that view label — it is never persisted as `LastErrorCode`, because nothing failed. The page
must not silently truncate: a partial list would look like a complete roster.

The exclusion is part of the same query (§2.3) with no `UserID` predicate, per OQ-2. Because
`Suggestions` is per-request and cheap, the plan keeps the design's intent but drops the now
unused user id — **PD-1**: `Suggestions(ctx context.Context, limit int) ([]string, error)`
instead of `Suggestions(ctx, userID, limit)`. Under OQ-2 the parameter would be dead weight and
a future reviewer would reasonably ask whether filtering by user was intended. If OQ-2 is ever
reversed, the user id comes back in the same commit as the predicate.

`Suggestions` returns `(nil, nil)` on **every** failure: disabled, blank URL, store error,
`context` cancellation. The handler has no error branch at all, which is what keeps the page
byte-identical when the feature is off (design §11.2).

### 3.8 Context, lifetime and shutdown

- The read uses the **request** context. The refresh goroutine must not inherit it, or a member
  closing a tab could cancel a write mid-transaction (design §11.2).
- `NewRosterService` therefore takes the process context `app.Run` already has (the same one
  `http.Server` and the session-purge ticker use) and stores it as `base`. Refreshes use
  `context.WithTimeout(s.base, 30*time.Second)`: long enough for a 10 s GET plus a 5,000-row
  insert, short enough to bound a hung body, and cancelled on shutdown so an attempt cannot
  outlive the process. A cancelled swap rolls back and the old snapshot survives.
- The API test harness passes `context.Background()`; no test depends on a shutdown path.
- `Refresh` (manual) uses the same detached context, not the request context, for the same
  reason: a browser navigating away must not abort a write that is already running.

### 3.9 Logging

| Event | Level | Fields |
|---|---|---|
| refresh succeeded | INFO | `characters`, `skipped`, `duplicates`, `duration_ms`, `source_host` |
| refresh failed | WARN | `code`, `status`, `duration_ms`, `source_host` |
| manual refresh requested | INFO | `actor` |
| shrink applied | WARN | `previous`, `current` |
| response excerpt (≤512 B) | DEBUG | `excerpt` |

`source_host` is `URL.Host` only — never the full URL, never a query string, never a body,
never a character name. `request_id` is not available in the refresher goroutine, so it is not
logged; `actor` replaces it for manual refreshes.

---

## 4. Services and wiring

### 4.1 `internal/domain/opendkp.go` (new)

```go
// RosterEntry is one cached roster row. ClassName, Level and RankLabel are
// display-only (OQ-1) and nullable; User is deliberately absent (D-ODK-3).
type RosterEntry struct {
    Name               string
    OpenDkpCharacterID *int64
    ClassName          *string
    Level              *int
    RankLabel          *string
}

// RosterSyncState is the single diagnostics row.
type RosterSyncState struct {
    LastAttemptAt  *time.Time
    LastSuccessAt  *time.Time
    CharacterCount int
    SkippedCount   int
    DuplicateCount int
    LastErrorCode  string
    LastErrorAt    *time.Time
    SourceURL      string
    ETag           string
}
```

Plus the error-code constants of §3.3. Pointer fields rather than `sql.Null*` because
`domain` imports no `database/sql` today and should not start now; the repository translates.
`Level` is `*int` although SQLite stores an INTEGER — the conversion stays inside the
repository, and no template prints a level in v1.

### 4.2 `internal/service/opendkp.go` (new)

```go
// RosterStore is the narrow persistence surface, declared here so api and web
// never see a repository type (importguard_test.go enforces that).
type RosterStore interface {
    ListRosterNames(ctx context.Context, limit int) ([]string, error) // PD-1: no user id
    ReplaceRoster(ctx context.Context, entries []domain.RosterEntry, sync domain.RosterSyncState) error
    RosterSyncStatus(ctx context.Context) (domain.RosterSyncState, error)
    MarkRosterAttempt(ctx context.Context, at time.Time, code, sourceURL string) error
}

// RosterFetcher is the client seam; *opendkp.Client satisfies it, tests fake it.
type RosterFetcher interface {
    FetchRoster(ctx context.Context, url, etag string) (opendkp.Result, error)
}
```

| Method | Signature | Notes |
|---|---|---|
| `Suggestions` | `(ctx context.Context, limit int) ([]string, error)` | never surfaces an error to the handler: `nil, nil` on any failure; reads, then calls `MaybeRefresh` |
| `Status` | `(ctx context.Context) (RosterStatus, error)` | settings + sync row + derived flags; admin page only, so a real error is allowed here |
| `MaybeRefresh` | `(ctx context.Context)` | never blocks; all guards of §3.5 |
| `Refresh` | `(ctx context.Context, actor string) error` | synchronous; `ErrRefreshThrottled` / `ErrRefreshBusy` / a coded error for the notice |
| `Enabled` | `(ctx context.Context) bool` | convenience for the profile handler; `false` on any error |

```go
type RosterStatus struct {
    Enabled        bool
    Configured     bool      // URL parses as https
    SourceURL      string    // scheme + host + path, for the admin block
    RefreshHours   int
    LastAttempt    *time.Time
    LastSuccess    *time.Time
    CharacterCount int
    SkippedCount   int
    DuplicateCount int
    LastErrorCode  string    // "" when the last attempt succeeded
    LastErrorAt    *time.Time
    DatalistCapped bool      // CharacterCount > RosterDatalistCap
    Refreshing     bool      // snapshot of the in-flight flag
}

func NewRosterService(base context.Context, settings *SettingsService, store RosterStore,
    client RosterFetcher, log *slog.Logger) *RosterService
```

Two behaviours worth pinning down because they are easy to get wrong:

- `Status` is the **only** place that composes settings with the cache, and it must read the
  timestamps from the database: a restart must not appear to have synced.
- `Suggestions` reads the cache **before** calling `MaybeRefresh`, so the page renders the
  snapshot it already has and never waits for a new one (stale-while-revalidate). Refreshing
  first would make the first visit after expiry slower for no gain.
- **Every method must be nil-tolerant (PD-7).** `NewRouter` in this codebase already defaults
  missing services by calling its constructor with `nil` dependencies
  (`NewDiscordService(nil, nil, nil, nil, nil, …)`), so `service.NewRosterService(nil, nil, nil,
  nil, nil)` must behave exactly like a disabled feature rather than panic: `Suggestions`
  returns `nil, nil`, `Status` returns `{Enabled: false}`, `MaybeRefresh` returns, `Refresh`
  returns an error the handler turns into the failed notice. The same guard makes
  `phase1_api_test.go`'s `newHarness` compile and pass without setting the new field.

### 4.3 `internal/repository/sqlite/opendkp_characters.go` (new)

A new file rather than an addition to `characters.go`, so the existing file's two
responsibilities (`UserCharacters` and its uniqueness/audit invariants) stay untouched and
easy to review.

```go
func (s *Store) ListRosterNames(ctx context.Context, limit int) ([]string, error)
func (s *Store) ReplaceRoster(ctx context.Context, entries []domain.RosterEntry, sync domain.RosterSyncState) error
func (s *Store) RosterSyncStatus(ctx context.Context) (domain.RosterSyncState, error)
func (s *Store) MarkRosterAttempt(ctx context.Context, at time.Time, code, sourceURL string) error
```

- `ListRosterNames` runs the §2.3 query with `LIMIT ?`; a `limit <= 0` is clamped to the cap plus
  one so a caller cannot accidentally ask for the whole table.
- `ReplaceRoster` is the §3.6 transaction and returns an error on any failure, which the service
  records as `store_error`. A rollback must leave `OpenDkpRoster` byte-for-byte unchanged.
- `RosterSyncStatus` scans the singleton row with `parseTime` for the four nullable timestamps
  and `NULL`-tolerant scans for the error code and URL (the seed row has neither).
- `MarkRosterAttempt` is the failure/`304` upsert and never touches `CharacterCount`. The `304`
  case passes `code = ""`, and the statement writes `LastErrorCode = NULL` — that is how "the
  last attempt succeeded without new data" is represented without a second boolean column.
- Timestamps are written with `formatTime` (`time.RFC3339Nano`, UTC), matching every other table.

### 4.4 Wiring

`internal/api/router.go` gains one field on `Deps`, following the existing shape — the struct
holds concrete `*service.X` pointers, not interfaces:

```go
type Deps struct {
    …
    Roster *service.RosterService // new
}
```

and the same default block the other services already have:

```go
if deps.Roster == nil {
    deps.Roster = service.NewRosterService(nil, nil, nil, nil, deps.Logger)
}
```

so `newHarness` in `phase1_api_test.go` keeps compiling unchanged, and a mis-wired deployment
degrades to "no suggestions" rather than a nil-pointer panic on `/account/profile` (PD-7).

`profileHandler` gains the field alongside its existing two:

```go
profileHandler := &profileHandler{characters: deps.Characters, discord: deps.Discord,
    roster: deps.Roster, views: viewSet, logger: deps.Logger}
```

`settingsHandler` gains the same field for its status block and refresh action (§6.2, §6.3):

```go
settingsHandler := &settingsHandler{settings: deps.Settings, roster: deps.Roster,
    views: viewSet, logger: deps.Logger}
```

(Only `roster:` is new; the literal is otherwise router.go:130 unchanged.)

`internal/platform/app/app.go`, beside the Discord client construction:

```go
opendkpClient := opendkp.NewClient(nil, opts.Version)
roster := service.NewRosterService(ctx, settingsService, appStore, opendkpClient, logger)
```

plus `Roster: roster` in the `api.Deps` literal. No goroutine, no `Hooks`, no shutdown wiring —
nothing runs until a request arrives (OQ-7).

`internal/service/settings.go`: three definitions appended after `SelfRegistrationEnabled`
(§6.1), with their validators added to the existing `validateSettingValue` switch.

**Files that must not change:** `internal/service/character.go`,
`internal/service/characters.go`, `internal/repository/sqlite/characters.go`,
`internal/api/admin_requests.go`, `internal/api/request*.go`, `internal/web/static/*`,
`internal/api/middleware_auth.go`, `internal/service/health.go`.

---

## 5. Profile page

### 5.1 The only visible change

`account_profile.html` changes in **one place**: the name input of the existing add-character form
(currently lines 43–54). The real markup, which the plan preserves exactly, is a bare input nested
in a `<label>` with no `id`:

```html
      <label>
        Character name
        <input name="characterName" value="" maxlength="15" autocomplete="off" required{{if .OpenDkpSuggestions}} list="opendkp-roster"{{end}}>
        {{if .OpenDkpSuggestions}}
        <datalist id="opendkp-roster">
          {{range .OpenDkpSuggestions}}<option value="{{.}}"></option>{{end}}
        </datalist>
        {{end}}
        <span class="help">3–15 letters, exactly as it appears in game</span>
      </label>
```

Nothing else in the template moves. Three consequences the reviewer should check explicitly:

1. **Suggestions only, never enforcement.** No `pattern`, no `readonly`, no server-side rejection
   of a name that is not in the roster: a member whose character is missing from OpenDKP can
   still register it (design §1.2, OQ-1 consequence 1). The `required` and `maxlength` are the
   existing ones, unchanged.
2. **No new JS or CSS.** `<datalist>` is native; the CSP and the lack of a build step stay as
   they are. A browser that ignores `<datalist>` gets today's plain input, and the attribute is
   simply ignored.
3. **Off is byte-identical.** With the feature disabled, a failed refresh or an empty cache,
   `OpenDkpSuggestions` is nil, both `{{if}}` blocks vanish and the rendered page equals the
   pre-change output. The regression test asserts exactly that (§7.2).

Because the input lives inside the `<label>`, the `list` attribute must not introduce an `id` on
the input: an `id` would change the implicit label association the page relies on, which is a
behaviour change this phase does not want to risk.

### 5.2 Threading the values

`profilePageData` in `internal/api/views.go` (the struct at the `characterView` /
`MaxCharacters` declarations) gains one field, additive and defaulted:

```go
// OpenDkpSuggestions is the roster offered to the name input. Empty means the
// input renders exactly as before (design §11.2).
OpenDkpSuggestions []string
```

`internal/api/profile.go` gains one field and one helper call:

```go
type profileHandler struct {
    characters *service.CharacterService
    discord    *service.DiscordService
    roster     *service.RosterService // new
    …
}

func (h *profileHandler) suggestions(ctx context.Context) []string {
    names, _ := h.roster.Suggestions(ctx, service.RosterDatalistCap)
    return names
}
```

`Suggestions` is called from **both** places that build `profilePageData`:

1. the GET handler (the `Characters:` / `MaxCharacters:` literal around line 68), and
2. `renderFormError` (the second literal around line 264), which re-renders the page after a
   rejected submission.

Missing the second one is the obvious bug in this change: a validation error would silently
remove the suggestion list until the next full page load, and the test in §7.2 covers it.

The handler must not branch on an error, because `Suggestions` never returns one. It must not
call `Enabled` first either — that would be a second settings read per request for no
information gain, and `Suggestions` already returns nothing when disabled.

One member-visible consequence to accept deliberately: the form still posts back
`value=""`, so a rejected submission does not retain the typed name today and will not start
doing so here. The datalist is not a form-state feature.

---

## 6. Administration

### 6.1 Three setting definitions

Appended to `SettingDefinitions` in `internal/service/settings.go` immediately after
`SelfRegistrationEnabled`, in the existing literal style:

```go
{Key: "OpenDkpEnabled", Label: "OpenDKP character suggestions", Type: domain.SettingBoolean,
    Default: "false", Help: "true or false; offers the cached OpenDKP roster as datalist suggestions on the profile page. Never restricts what a member may register."},
{Key: "OpenDkpRosterUrl", Label: "OpenDKP roster URL", Type: domain.SettingURL, Default: "",
    Help: "HTTPS URL returning the OpenDKP roster as JSON. Leave blank to keep suggestions off."},
{Key: "OpenDkpRosterRefreshHours", Label: "OpenDKP roster refresh interval (hours)", Type: domain.SettingInteger,
    Default: "24", Help: "1–168 hours; the roster is refreshed in the background after a profile page is viewed once the interval has elapsed."},
```

Validators, added to the `validateSettingValue` switch (the `default:` branch rejects unknown
keys, so a missing validator would make the setting uneditable):

```go
case "OpenDkpEnabled":
    if _, err := strconv.ParseBool(strings.TrimSpace(value)); err != nil {
        return "must be true or false"
    }
case "OpenDkpRosterUrl":
    if value == "" {
        return ""
    }
    if !validOpenDkpRosterURL(value) {
        return "must be an https URL without credentials, e.g. https://opendkp.example.com/api/roster"
    }
case "OpenDkpRosterRefreshHours":
    n, err := strconv.Atoi(strings.TrimSpace(value))
    if err != nil || n < 1 || n > 168 {
        return "must be a whole number from 1 to 168 hours"
    }
```

with one small helper beside `validPublicBaseURL`:

```go
// validOpenDkpRosterURL accepts an absolute https URL with a host and no
// embedded credentials or fragment. The path is the operator's business: the
// endpoint is whatever their OpenDKP deployment exposes.
func validOpenDkpRosterURL(value string) bool {
    u, err := url.Parse(strings.TrimSpace(value))
    if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.Fragment != "" {
        return false
    }
    return true
}
```

Three deliberate restrictions, each tied to a decision already made:

- **No default URL.** `Default: ""` keeps the feature off on every existing installation, which
  is OQ-7's "no behaviour change until an operator opts in". A guessed URL would produce a
  permanent `unreachable` warning on pages nobody asked to change.
- **HTTPS only.** The roster is fetched from inside the guild's network on behalf of the server;
  plain HTTP would be a downgrade and a redirection risk. `TestSettingValidation` already
  follows this pattern for `PublicBaseUrl`.
- **1–168 hours.** A zero or negative interval would refresh on every profile view; more than a
  week makes the datalist look broken. 24 is the design's default (§10.4).

The settings are ordinary rows: written through `/api/v1/settings`, audited by the existing
settings audit path, secret-free. `settings.html` does **not** dispatch on
`SettingDefinition.Type` — its `{{if}}` chain compares `.Key` names — so without a template
edit the three values would render as plain text inputs and, worse, the boolean would render as
a free-text field where "yes" is rejected at save time. The template must therefore carry two
additions to that chain, in the existing style (§6.2).

### 6.2 `settings.html` and the roster status block

Two additions to the existing chain in `settings.html`. Put `OpenDkpEnabled` into the arm that
already exists at line 30, which groups the booleans with `or`:

```html
{{else if or (eq .Key "DiscordEnabled") (eq .Key "SelfRegistrationEnabled") (eq .Key "OpenDkpEnabled")}}
```

and add one numeric arm after the `EQResourceBaseUrl` arm (line 29), next to the other bounded
integers:

```html
{{else if eq .Key "OpenDkpRosterRefreshHours"}}
  <input name="{{.Key}}" value="{{index $.Form .Key}}" type="number" min="1" max="168">
```

`OpenDkpRosterUrl` needs no arm: the `else` branch's text input submits a URL and the service
validates it. (Adding `type="url"` would be nicer, but it would also make the browser reject a
blank value that the service explicitly allows.)

After the closing `</form>` and before `</main>`, one read-only diagnostics block — no inputs,
nothing that can be submitted with the settings form:

```html
<h2>OpenDKP roster</h2>
{{if not .Roster.Enabled}}
  <p class="muted">Character suggestions are disabled.</p>
{{else if not .Roster.Configured}}
  <p class="muted">No roster URL is configured.</p>
{{else}}
  <p class="muted">Source: {{.Roster.SourceURL}} · refresh every {{.Roster.RefreshHours}} hours</p>
  <p>Names cached: {{.Roster.CharacterCount}}{{if .Roster.SkippedCount}} · skipped: {{.Roster.SkippedCount}}{{end}}{{if .Roster.DuplicateCount}} · duplicates: {{.Roster.DuplicateCount}}{{end}}</p>
  <p class="muted">Last attempt: {{.Roster.LastAttemptText}} · last success: {{.Roster.LastSuccessText}}</p>
  {{if .Roster.LastErrorCode}}<div class="alert alert-error" role="alert">Last error: {{.Roster.LastErrorCode}}</div>{{end}}
  {{if .Roster.DatalistCapped}}<div class="alert alert-error" role="alert">The roster exceeds {{.Roster.Cap}} names, so no suggestions are shown. Phase 2 is required.</div>{{end}}
  <form method="post" action="/admin/settings/opendkp/refresh">
    <input type="hidden" name="csrf_token" value="{{$.CSRF}}">
    <button type="submit">Refresh now</button>
  </form>
{{end}}
```

Presentation rules the implementation must keep:

- The block shows the **normalised error code only** — never the response body, never the
  excerpt (PD-3). `LastAttemptText`/`LastSuccessText` are `"never"` when the timestamp is nil,
  so the first run reads "Last attempt: never · last success: never" instead of a blank.
- `Cap` is `service.RosterDatalistCap`, passed into the view so the number has one source.
- Nothing is hidden when the feature is enabled but failing: a stale `CharacterCount` next to a
  red error is the whole point of the block.

The view additions are one struct on `settingsPageData` plus a converter:

```go
// views.go
type settingsPageData struct {
    pageData
    Settings []settingView
    Form     map[string]string
    Roster   rosterStatusView // new; zero value renders the "disabled" line
}

type rosterStatusView struct {
    Enabled, Configured, DatalistCapped bool
    SourceURL                           string
    RefreshHours, CharacterCount        int
    SkippedCount, DuplicateCount, Cap   int
    LastAttemptText, LastSuccessText    string
    LastErrorCode                       string
}
```

`settingsHandler` gains `roster *service.RosterService`, calls `Status` once in `page` and once
in the validation re-render, and maps the result. `Status` returning an error is **not** fatal
for the page: log it and render the zero view, because diagnostics must never be able to break
the page an administrator uses to fix them.

### 6.3 The manual refresh route

```go
admin.POST("/admin/settings/opendkp/refresh", settingsHandler.refreshRoster)
```

- Registered on the existing `admin` group (router.go:314–316), so it inherits `RequireAuth`,
  `RequirePasswordChanged`, `RequireRole(domain.RoleAdmin)` and `csrf.middleware()` — the same
  chain that guards `admin.POST("/admin/users/:id/characters/:characterID/delete", …)`, which is
  the closest existing precedent for a POST-and-redirect form action. No new middleware, no new
  group.
- The handler takes the actor name from the existing `adminActor(c)` helper (users.go), calls
  `Refresh(c.Request.Context(), actor)` and
  redirects with `303`. The notice is carried by query parameter and rendered by the existing
  `Notice` mechanism: `page` already maps `c.Query("saved") == "1"` to "Settings saved."
  (settings.go:38–41), so it gains a sibling `switch c.Query("opendkp")` with three cases — no new
  template state, no second rendering path:
  - `refreshed` → "OpenDKP roster refreshed."
  - `failed` → "OpenDKP roster refresh failed. See the roster status below for the code."
  - `busy` → "A refresh is already running or just ran. Try again in a minute."
- It is a POST with a CSRF token because it changes state; a GET would be prefetchable by a
  browser and would let a link refresh the roster (the same reasoning the codebase applies to
  every other mutating admin action).
- It writes **nothing** to the audit log or MariaDB: the refresh is a cache operation, not a
  guild-data change (design §7.3). The INFO log with `actor` is the record.
- Selecting the notice happens by query parameter only; the handler never re-renders the page
  itself, which keeps it to a handful of lines and one exit per outcome.

---

## 7. Testing

All new tests are table-driven Go tests in the existing packages, run with `go test ./...` — no
new framework, no build tags, no external services. `httptest` plays the OpenDKP provider, which
is the only new test dependency and is standard library.

### 7.1 Migration and repository (`internal/repository/sqlite`)

`migration_0006_test.go`, modelled on `migration_0004_test.go`: apply `0001`…`0005`, insert a
user with a character, then run `Migrate` and assert

- `latestSchemaVersion(t)` matches, so `schema_migrations` advanced;
- the existing character rows are untouched (the migration is additive);
- `OpenDkpRoster` is empty and `OpenDkpRosterSync` has exactly one row with `SingletonId = 1`,
  `CharacterCount = 0`, `LastErrorCode IS NULL`;
- a second `Migrate` is a no-op.

`opendkp_characters_test.go`:

| Test | Asserts |
|---|---|
| `TestReplaceRosterSwapsSnapshot` | a second `ReplaceRoster` leaves only the second set; counts, `ETag` and `SourceUrl` match the second call |
| `TestReplaceRosterRollsBack` | a swap whose second entry repeats the first name exactly (constructed directly, bypassing the service's dedupe) hits the primary key mid-transaction and leaves the previous snapshot **and** the previous sync row unchanged |
| `TestRosterCaseDuplicatesCollapse` | `["Aragorn","ARAGORN","aragorn"]` yields one row and `DuplicateCount = 2` |
| `TestListRosterNamesRespectsLimit` | `limit = 2` returns 2 ordered names; `limit <= 0` is clamped, not unlimited |
| `TestListRosterNamesExcludesRegistered` | a name present in `UserCharacters` is not returned, and a user with no characters excludes nothing |
| `TestMarkRosterAttemptKeepsCounts` | after a failure upsert, `CharacterCount` and `ETag` are unchanged while `LastErrorCode`/`LastErrorAt` are set; passing `code = ""` clears both and moves `LastSuccessAt` |
| `TestRosterRowsSurviveUserLifecycle` | deleting a user does not touch `OpenDkpRoster` (no FK from the cache to `UserCharacters`) |

Two tables, fifteen columns and one singleton CHECK are enough surface that the swap test is
worth writing once, carefully, instead of three times in the service tests.

### 7.2 Profile page regression (`internal/api`)

`profile_test.go` gains the tests that protect the "off is invisible" promise. The harness already
renders the page and reads the body as a string, so the assertions stay substring based:

| Test | Setup | Asserts |
|---|---|---|
| `TestProfileDatalistRendered` | roster fake returning `Aragorn`, `Bilbo`; enabled | body contains `id="opendkp-roster"`, both `<option value="…">` and `list="opendkp-roster"` on the input |
| `TestProfileWithoutRosterUnchanged` | `Deps.Roster` left nil (constructor default) | body contains **no** `opendkp-roster`, the input tag is byte-identical to the golden string, page still `200` |
| `TestProfileSuggestionsSurviveValidationError` | POST a name that fails validation | the re-rendered page still contains `opendkp-roster` (the §5.2 bug the plan calls out) |
| `TestProfileRosterFailureIsSilent` | roster store returns an error | page `200`, no datalist, no error text, no panic |

The golden-string form is deliberate: comparing against the literal `<input name="characterName"
value="" maxlength="15" autocomplete="off" required>` catches an accidental attribute change that
a structural assertion would miss.

### 7.3 Client and service (`internal/platform/opendkp`, `internal/service`)

`client_test.go`, one `httptest` handler per case: `200` with a valid array (fields parsed,
unknown keys dropped), `304`, `404`, `429` with `Retry-After`, `500`, `200` with HTML, `200` with
`{}`, `200` with `[]`, a 21,000-record body, a 9 MiB body, a payload with the name key renamed
(100% missing → `shape_mismatch`), and a payload mixing `Name`/`name` (PD-4). Each asserts the
typed `Code` and, for `200`, the normalised entries.

`opendkp_test.go` (service), with a fake store, a fake fetcher and an injected `now`:

| Test | Asserts |
|---|---|
| `TestRefreshRespectsTTL` | fresh `LastSuccessAt` → fetcher not called |
| `TestRefreshBacksOffAfterFailures` | three failures → one fetch per window; an attempt inside 60 min is skipped |
| `TestRefreshSingleFlight` | two concurrent `MaybeRefresh` calls with a blocked fetcher produce exactly one fetch |
| `TestRefreshDisabledWritesNothing` | `OpenDkpEnabled=false` or blank URL → no fetch, no store write |
| `TestRefresh304KeepsCounts` | `304` → `ReplaceRoster` not called, `MarkRosterAttempt("")` called |
| `TestRefreshRecordsCodedError` | `unreachable` reaches `MarkRosterAttempt` and the cache is untouched |
| `TestShrinkWarns` | previous 100, new 40 → applied, WARN captured by a `slog` handler writing to a buffer |
| `TestSuggestionsCapsAtCap` | store returning `cap+1` names → `nil` and `Status.DatalistCapped` |
| `TestSuggestionsNilSafe` | `NewRosterService(nil, nil, nil, nil, nil)` returns `nil, nil` (PD-7) |
| `TestManualRefreshThrottled` | a second `Refresh` within 60 s returns `ErrRefreshThrottled` |
| `TestManualRefreshClearsBackoff` | failure, successful manual refresh, then an automatic decision inside the backoff window → fetches (PD-6) |

### 7.4 Administration (`internal/api`)

- `settings_test.go`: the three definitions exist, are ordered after `SelfRegistrationEnabled`,
  are not `Hidden`, and `validateSettingValue` accepts `true`/`false`, blank and `https://…`, and
  `1`/`168`, while rejecting `yes`, `http://…`, `https://user:pw@…`, `0` and `169`.
- the settings page test: the enabled-but-failing state renders the code and the stale count; a
  `nil` roster renders "disabled" and the page still saves; the refresh button appears only when
  enabled and configured.
- `TestRefreshRouteRequiresAdminAndCSRF`: as an Officer → `403`; as an Admin without a token →
  `403`; as an Admin with a token → `303` to `/admin/settings?opendkp=refreshed` and exactly one
  fetcher call.

### 7.5 What is deliberately not tested

- No test asserts a real OpenDKP response: the endpoint publishes no contract, and a fixture
  would encode today's guess as if it were a specification. The shape check *is* the contract.
- No browser test for `<datalist>`: it is a native control whose rendering is not the
  application's to verify; the HTML assertion in §7.2 is the boundary.
- No test starts a refresher from `app.Run`: there is nothing to start (OQ-7).

---

## 8. Risks and mitigations

| ID | Risk | Likelihood / impact | Mitigation in this plan |
|---|---|---|---|
| R-1 | Provider changes shape and the cache silently empties | medium / high | the shape check (§3.4) refuses the payload and keeps the last good snapshot; `shape_mismatch` is visible on the settings page |
| R-2 | A swap is interrupted and the roster disappears | low / high | one transaction with the `DELETE` inside it (§3.6); rollback test in §7.1; `CharacterCount = 0` only ever comes from a successful `empty_roster` refusal, never from a partial write |
| R-3 | Roster names leak to someone they should not | low / high | suggestions render only on `/account/profile`, behind `RequireAuth` and `RequirePasswordChanged`; the service is **not** wired into `request_form.html` (OQ-3, OQ-4 → R-6); `user` is dropped at ingest; no API endpoint exposes names |
| R-4 | A slow or hostile provider stalls profile pages | low / medium | the read never waits on the network (§3.5); 10 s client timeout; 8 MiB / 20,000-record limits; single-flight |
| R-5 | The swap blocks reads on the single SQLite connection | medium / low | parse-before-write, prepared statement loop, no `SELECT` inside the transaction; measured at 5,000 rows in tens of milliseconds (§3.6) |
| **R-6** | **Public requesters start seeing roster suggestions** because `Suggestions` is easy to call from another handler | medium / medium | **OQ-4 is deferred to Phase 2, so this phase makes no public-page change at all.** The plan's guard is structural: `RosterService` is only reachable from `profileHandler` and `settingsHandler`; `requestHandler` does not gain the field, and §4.4's "files that must not change" list includes `internal/api/request*.go`. A reviewer can verify the deferral by grepping for `Suggestions(` and finding exactly two call sites |
| R-7 | Operators enable the feature, see nothing, and file a bug | medium / medium | the settings block states disabled / unconfigured / failing / capped explicitly (§6.2); the datalist is absent rather than empty |
| R-8 | A changed URL keeps serving the old snapshot's attribution, or the old cache looks current | low / low | `SourceUrl` is stored with the snapshot; the settings block prints it next to the counts (§6.2); changing the URL does not clear the cache, but the next refresh replaces it and the mismatch is visible until then |
| R-9 | Someone "improves" the feature by enforcing the roster on registration | low / high | OQ-1 is restated as a must-not-do invariant (§1.3) and asserted by `TestProfileSuggestionsSurviveValidationError` plus the absence of any service call in `CharacterService` |

Risk R-6 is deliberately written in the "deferral" form: the plan does not claim the public form
is safe to extend, only that it is untouched. Phase 2 must take an explicit decision about that
audience before any code moves.

---

## 9. Files expected to change

| File | Change | Size |
|---|---|---|
| `internal/repository/sqlite/migrations/0006_opendkp_roster.sql` | new: two tables, one index, seed row (§2.1) | ~45 lines |
| `internal/domain/opendkp.go` | new: `RosterEntry`, `RosterSyncState`, error codes (§3.3, §4.1) | ~60 lines |
| `internal/platform/opendkp/client.go` | new: HTTP client, decoding, shape check (§3.1–§3.4) | ~300 lines |
| `internal/service/opendkp.go` | new: `RosterService`, `RosterStore`, `RosterFetcher`, cap (§4.2) | ~350 lines |
| `internal/repository/sqlite/opendkp_characters.go` | new: four store methods, the swap transaction (§4.3) | ~180 lines |
| `internal/service/settings.go` | three definitions, three validator arms, one URL helper (§6.1) | ~30 lines |
| `internal/api/router.go` | one `Deps` field, one default block, one handler field, one route (§4.4, §6.3) | ~8 lines |
| `internal/api/profile.go` | one struct field, one helper, two call sites (§5.2) | ~12 lines |
| `internal/api/views.go` | `profilePageData` + `settingsPageData` fields, `rosterStatusView`, converter (§6.2) | ~40 lines |
| `internal/api/settings.go` | one struct field, `Status` call in `page`/render, `refreshRoster` handler, notice mapping (§6.2, §6.3) | ~60 lines |
| `internal/platform/app/app.go` | construct client and service, pass into `Deps` (§4.4) | ~3 lines |
| `internal/web/templates/account_profile.html` | `list` attribute, `datalist` block (§5.1) | ~6 lines |
| `internal/web/templates/settings.html` | boolean arm extended, numeric arm added, roster status block, refresh form (§6.2) | ~25 lines |
| tests | §7: one migration test, one repository test file, one client test, one service test, additions to `profile_test.go` and the settings tests | ~900 lines |

**Not changed** (the plan asserts this and §1.3 makes it reviewable): `go.mod` (no new
dependency), `internal/service/character.go`, `internal/service/characters.go`,
`internal/repository/sqlite/characters.go`, `internal/api/admin_requests.go`,
`internal/api/request*.go`, `internal/api/middleware_auth.go`, `internal/service/health.go`,
`internal/web/static/*`, `migrations/0001`–`0005`, and every MariaDB-facing file.

---

## 10. Go / No-Go

### 10.1 Definition of done

Phase 1 is complete when, and only when, all of the following hold:

1. `go build ./...`, `go vet ./...` and `go test ./...` pass with no new dependency in `go.mod`.
2. An existing database migrates to `0006` and a fresh database starts at `0006`, both verified
   by `go test ./internal/repository/sqlite`.
3. With all three settings at their defaults, `/account/profile` is **byte-identical** to the
   pre-change page and no outbound HTTP request is made.
4. With `OpenDkpEnabled=true`, a valid URL and a reachable provider, one profile view populates
   `OpenDkpRoster`, and a second view inside the TTL makes no request.
5. The settings page shows the source, interval, cached count and last attempt/success, and the
   **Refresh now** button works for an Administrator and is `403` for an Officer.
6. Every failure mode in §3.3 leaves the previous snapshot readable, and the settings page
   explains it with the code alone.
7. No file in the §9 "not changed" list appears in the diff.

### 10.2 No-Go conditions

Any one of these stops the build rather than being worked around:

- A shape check or normalisation that cannot be implemented without inventing a roster field or
  a level cap (§2.1's no-cap rule).
- Any need to touch `UserCharacters`, its unique index, or `CharacterService` — that would mean
  OQ-1 has been violated.
- Any need to add a public route, or to reuse `Suggestions` outside the two authenticated
  handlers (R-6).
- Any need for a background ticker, a startup fetch, or a goroutine started before the listener
  (OQ-7).
- Any need for a new Go module, a JS bundle, or a CSS change.

### 10.3 Open questions for implementation, not for this plan

These are the only things the implementer may need to ask about; everything else is decided in
this document or in the design:

| Question | Default if unanswered |
|---|---|
| The exact JSON key casing the guild's OpenDKP instance emits | PD-4 makes this moot for the common cases; a screenshot of one response may still be requested |
| Whether the guild's instance needs authentication (reverse proxy, token) | Phase 1 sends no credentials; a 401/403 becomes `http_4xx` and the feature stays visibly broken rather than silently wrong |
| The real roster size at first sync (design OQ-5) | measure it, record it in the Phase 2 ticket; the cap already protects the page |

### 10.4 Review checklist

Before the plan is treated as approved, a reviewer should be able to tick each line:

- [ ] §1.2's seven decisions match the owner's answers, and every consequence is reflected in a
      concrete rule later in the document.
- [ ] Every `D-ODK-*`, `OQ-*`, `PD-*` and `R-*` reference resolves to a definition here or in the
      design; no dangling forward reference.
- [ ] The migration is additive, idempotent in effect (seed row included) and has no down
      migration — consistent with `0001`–`0005`.
- [ ] The profile page change is one attribute plus one `<datalist>`, with no JavaScript.
- [ ] The public request form, the public API, and the MariaDB writer are untouched.
- [ ] The three settings cannot be enabled accidentally: blank URL, `false` default.
- [ ] Nothing in the plan depends on the OpenDKP endpoint's contract beyond "JSON records with a
      name".

---

## Appendix A — Decision index

| ID | Decision | Where |
|---|---|---|
| PD-1 | `Suggestions(ctx, limit)` — no user id | §3.7 |
| PD-2 | Claim exclusion is roster-wide, not per-user | §2.3 |
| PD-3 | Response excerpt exists in memory for DEBUG only; never persisted or rendered | §3.3 |
| PD-4 | Case-insensitive JSON key matching | §3.4 |
| PD-5 | The 25% rejection ratio applies only at ≥20 records | §3.4 |
| PD-6 | A successful manual refresh clears the automatic backoff | §3.5 |
| PD-7 | Every `RosterService` method is nil-tolerant | §4.2 |

| OQ | Decision taken (owner) | Where it bites |
|---|---|---|
| OQ-1 | Suggestions only, no enforcement | §1.2, §5.1, R-9 |
| OQ-2 | Global character names, roster-wide exclusion | §2.3, PD-1, PD-2 |
| OQ-3 | Signed-in members only | §8 R-3 |
| OQ-4 | Public form deferred to Phase 2 | §8 R-6 |
| OQ-5 | 5,000-name cap | §3.7, §6.2 |
| OQ-6 | One roster URL setting | §6.1 |
| OQ-7 | No background ticker | §3.5, §4.4 |

**Status:** implemented 2026-11-29. The delivered result and the
character-list extension are recorded in §11; no statement in this plan should be
read as still-pending approval.


---

## 11. Implementation status (2026-11-29)

Phase 1 was implemented as planned, with one delivered additional surface:
the Officer/Administrator OpenDKP Character List. The detailed behavioural
record is `OpenDKPCharacterSyncDesign.md` §19; this section records the delivered
plan deltas and validation.

### 11.1 Delivered as planned

- `internal/repository/sqlite/migrations/0006_opendkp_roster.sql` creates
  `OpenDkpRoster`/`OpenDkpRosterSync`, the singleton seed row and the three
  settings rows. No existing table is altered and no MariaDB migration is added.
- `internal/platform/opendkp` implements the bounded GET, ETag/304 handling,
  normalisation, shape check and bounded error codes. It performs no retry.
- `internal/domain/opendkp.go` and `internal/service/opendkp.go` implement the
  cache models, `Suggestions`, `MaybeRefresh`, `Refresh` and `Status`, with TTL,
  single-flight, backoff, manual throttle and atomic swap.
- `internal/repository/sqlite/opendkp_characters.go` implements claim-excluded
  names, the swap, diagnostics reads and `ListRosterCharacters` for the new page.
- `/account/profile` renders the conditional `<datalist>`; `/admin/settings`
  renders diagnostics and the Administrator refresh action.
- The route-authorization matrix classifies both new routes, and the profile
  datalist is absent byte-for-byte when disabled, empty or failed.

### 11.2 Delivered extensions and deltas

| Item | Delivered behaviour | Reason |
|---|---|---|
| Character List page | `GET /admin/opendkp/characters` in the `officer` group, with search over character/account/Discord, claim and Discord filters, six sorts and summary counts. It joins `OpenDkpRoster` to `UserCharacters`/`Users` but remains read-only and cache-only. | Delivered Officer/Admin visibility extension; see design §19.3. |
| Page refresh | `POST /admin/opendkp/characters/refresh` reuses `refreshRosterOutcome`; the action is available to Officers on this page, while `/admin/settings/opendkp/refresh` remains Administrator-only. | The page is already Officer-visible; configuration remains Administrator-only. |
| Claim message | Duplicate claims now name the attempted character in HTML and JSON without disclosing the owner. | Makes a `409` actionable; no ownership rule change. |
| New store method | `ListRosterCharacters` was added to `RosterStore` and the SQLite store. | Supplies the joined claim/Discord projection for the page; the suggestion query remains unchanged. |
| New service method | `RosterService.Characters` returns the joined projection and never triggers a refresh. | Keeps the page cache-only and usable while suggestions are disabled. |

The files that §1.3 and §9 required to remain untouched (`UserCharacters`, the
character service/store, public request pages, MariaDB writes, readiness and the
audit trail) remain untouched except for the read-only join and the API-layer
claim message.

### 11.3 Validation

`gofmt -l internal` prints nothing; `go build ./...`, `go vet ./...` and
`go test ./... -count=1 -timeout 300s` pass. Tests exercise the migration and its
seed/survival/NOCASE/singleton invariants, client status and shape handling, TTL
and backoff decisions with a fake clock, single-flight and manual throttling,
atomic swap rollback, claim exclusion, joined roster rows, settings persistence,
profile datalist rendering, page authorization/search/filter/sort/summary,
refresh notices/outcomes and the named claim message.

### 11.4 Not delivered (unchanged non-goals)

- Phase 2 JSON type-ahead endpoint, script or ARIA asset.
- Phase 3 reconciliation report, daily ticker or startup refresh.
- Suggestions on the public request form.
- Any OpenDKP write, credential storage, rank-to-role mapping or ownership
  validation.
- Pagination for the roster page; it renders every cached row. The refresh client
  bounds the cache at 20,000, while the 5,000-name limit applies only to profile
  suggestions.

