# OpenDKP Character Roster Sync (Design and Implementation Record)

**Status:** implemented 2026-11-29. Phase 1 (the SQLite roster cache, background/manual refresh, profile suggestions, Administrator settings diagnostics and the additional Officer/Administrator character list) is in the working tree with code, migration, templates and tests. This document remains the behavioural specification; the implementation record and extensions are in §19.
**Scope:** a character-name **suggestion** facility for `/account/profile`, plus the implemented read-only Officer/Administrator roster visibility page. GuildBank periodically caches the OpenDKP Aeternus roster and offers matching names while a member types a character name. Nothing about name ownership, validation or authentication changes.
**Non-goals:** making OpenDKP authoritative, validating that a member *owns* a character, writing anything to OpenDKP, storing OpenDKP credentials, building a general-purpose guild roster API, importing OpenDKP ranks into GuildBank roles, and any notification or Discord-delivery mechanism.
**Builds on:** the SQLite application store, `UserCharacters` and `CharacterService`, the profile page, the `SettingDefinitions` allowlist, the `internal/platform/discord` bounded-HTTP-client precedent, the vendored static-asset model and the route-authorization matrix.

---

## 0. Summary of the recommendation

| Question | Recommendation | Section |
|---|---|---|
| What is stored? | Only what a suggestion needs, plus four display-only fields: `CharacterName`, `OpenDkpCharacterId`, `ClassName`, `Level`, `RankLabel`. The OpenDKP `User` handle is **dropped at ingest** | §2 |
| Where is it stored? | **SQLite**, in two new tables. Never MariaDB | §3 |
| Is `UserCharacters` touched? | No. The cache is a separate read-only table; ownership, uniqueness, the 10-name cap and the audit trail are untouched | §2.3 |
| Sync strategy | **Stale-while-revalidate**: serve the cache instantly, refresh in the background when older than the TTL, plus an Administrator's manual refresh | §4 |
| Cache lifetime | **24 hours**, with stale data served indefinitely while refreshes fail | §4.4 |
| Refresh trigger | Lazy (first read after expiry) with a single-flight guard and exponential backoff. No startup fetch, no new ticker in v1 | §4.5 |
| OpenDKP unavailable | Suggestions silently disappear; the profile page and the character form are byte-identical to today | §5 |
| Empty roster response | Treated as a **failure**, not as "delete everything" | §5.3 |
| UI | `<datalist>` in v1 (zero JavaScript, CSP-safe, inherently allows free text). A same-origin type-ahead script plus JSON endpoint is Phase 2, gated on roster size or metadata display | §6 |
| Claimed names | Excluded from suggestions so members are not offered a name that is guaranteed to `409` | §6.5, §11.3 |
| Administration | Read-only status block plus a CSRF-protected **Refresh** button on the existing Administrator-only settings page. **Implemented extension:** a read-only Officer/Administrator character list page with its own refresh action (§19.3) | §7, §19.3 |
| New settings | `OpenDkpEnabled` (default `false`), `OpenDkpRosterUrl`, `OpenDkpRosterRefreshHours` (default `24`) | §9.4 |
| Schema | One additive SQLite migration, `0006_opendkp_roster.sql`, creating `OpenDkpRoster` and `OpenDkpRosterSync`. No MariaDB migration | §9 |
| Readiness | `/readyz` is **not** extended. An OpenDKP outage must never take GuildBank out of service | §10.2 |
| Complexity | Phase 1 ≈ 2 developer-days; Phase 2 ≈ 1 day; Phase 3 ≈ 0.5–1 day | §14 |

---

## 1. Current state this design builds on

| Concern | Where it lives today | Consequence for this design |
|---|---|---|
| Character list | SQLite `UserCharacters` (`0003_user_profiles.sql`): `CharacterID` PK, `UserID` → `Users` `ON DELETE CASCADE`, `CharacterName`, `CreatedAt`, `CreatedBy`; `ux_user_characters_name` is a **NOCASE** unique index, `ix_user_characters_user` covers the owner | The cache must never write here, and a suggestion is only useful if the name can survive that unique index |
| Name rules | `domain.ValidateCharacterName` — 3–15 ASCII letters, trimmed by `NormalizeCharacterName`; `CharacterMaxPerUser = 10`, enforced **inside** `AddCharacter`'s transaction (`repository/sqlite/characters.go:85-93`) | Roster names the rule rejects (punctuation, 2-letter legacy names, 16+ characters) are filtered at ingest: offering them would only produce a `422` |
| Service | `service.CharacterService` — `List`/`Add`/`Remove`/`RemoveForUser`, auditing `CHARACTER_ADDED`/`CHARACTER_REMOVED` against `TableName = 'UserCharacters'` | No change whatsoever. Suggestions are read-only and produce no audit row |
| Profile UI | `GET /account/profile` → `profilePageData` / `characterView` (`api/views.go:604-640`) rendering `account_profile.html`; the add form posts `characterName` to `/api/v1/me/characters` | One optional field on the page model and one attribute on an existing input |
| Settings | `SettingDefinitions` allowlist (`service/settings.go:50-72`) with types `string`, `integer`, `boolean`, `secret`, `url`, validators in `validateSettingValue`, and a settings page rendered from the definitions | Enabling the feature is a definition plus a validator, not a deployment change |
| External HTTP precedent | `internal/platform/discord`: bounded `http.Client` (`requestTimeout = 10s`), `maxErrorBody = 512`, `io.LimitReader(1<<20)`, `Accept: application/json`, errors reduced to method/path/status plus a bounded excerpt | The new client copies this shape exactly; no new dependency |
| Background work precedent | Hourly session-purge goroutine (`platform/app/app.go:180-195`) bound to a cancellable context derived from the run context | Any scheduled refresh follows the same ownership and shutdown rules |
| Templates and CSP | `Content-Security-Policy: … script-src 'self' …` (`api/middleware_auth.go:203`); assets are embedded from `internal/web/static` (`imports.js`, `admin_inventory.js`, `setup.js`) and pinned by `internal/web/embed_test.go`; no CDN anywhere | A type-ahead must be a same-origin embedded asset. `<datalist>` needs no script at all |
| Route governance | `authorization_matrix_test.go` fails any unclassified route; `authorization_enforcement_test.go` sweeps the matrix against a live router | Every new route must be classified in the same change |
| Readiness | `GET /readyz` aggregates sqlite, setup state and the MariaDB supervisor (`service/health.go`) | Deliberately **not** extended: an optional hint source must not affect service availability |
| Error and notice model | Typed `domain` errors mapped by handlers; HTML flows redirect with fixed notice codes resolved by `profileNotice` | Suggestion lookups have no error surface at all — they degrade to "no suggestions" |

---

## 2. Data ownership (design question 1)

### 2.1 The principle

GuildBank owns character identity. OpenDKP owns nothing GuildBank depends on. The roster is **reference data for a text field**, in the same category as the EQResource base URL: it improves an input, and its absence must change nothing else.

### 2.2 Field-by-field decision

| OpenDKP field | Store? | Used in v1? | Rationale |
|---|---|---|---|
| `Name` | **Yes** (`CharacterName`) | Yes — the entire feature | The only field the feature needs |
| `CharacterId` | Yes (`OpenDkpCharacterId`, nullable) | No | A stable external key for diagnostics and de-duplication if OpenDKP ever returns two rows with the same name. Costs 4–8 bytes |
| `Class` | Yes (`ClassName`, nullable) | No | Cheap to capture during the same atomic swap; enables the Phase 2 badge and §8 displays without a second migration. Never validated against a GuildBank class vocabulary |
| `Level` | Yes (`Level`, nullable, **no CHECK constraint**) | No | Display-only. No constraint because EverQuest keeps raising the cap; a `CHECK` would eventually reject valid data and force a migration for a cosmetic column |
| `Rank` | Yes (`RankLabel`, nullable) | No | Enables Main/Alt display and roster reporting later. Treated as an opaque **string**: GuildBank never parses it into an authorization concept |
| `User` (e.g. `aeternus_ADMIN6`) | **No** | — | It is an OpenDKP account handle. Storing it would turn a name-hint cache into an identity directory and invite future code to authorise or target people through it. It is also the field most likely to change shape, and it has no GuildBank use case |

**Ignored on purpose:** every field not listed above, plus any field OpenDKP adds later. The decoder does not use `DisallowUnknownFields`, so an added field can never break the parse; a **renamed** field is caught by the shape check in §5.4 instead.

### 2.3 Invariants: what the cache may never do

1. **Never authoritative.** Absence from the roster is not evidence of anything. A name that is not in the cache is accepted exactly as today, because OpenDKP lags, forgets and occasionally breaks.
2. **Never a write path.** No code may insert into `UserCharacters` from the roster. A suggestion is a string in the browser's dropdown; the member's form submission is the only write, through `CharacterService.Add`.
3. **Never ownership.** Uniqueness across accounts stays `ux_user_characters_name`. The roster cannot grant, move or release a name.
4. **Never a gate.** No route, form or validation path may consult the cache to decide whether an action is allowed.
5. **Never in the audit trail.** A name hint is not an event. `CHARACTER_ADDED`/`CHARACTER_REMOVED` remain the only character events, and a failed suggestion lookup must not change that.
6. **Never a second account directory.** No join from `Users` to `OpenDkpRoster` may drive authorization, notification targeting or anything that affects entitlements.

### 2.4 Consequence: names only, or metadata?

Storing the three metadata columns costs nothing at swap time and avoids a later migration for §8. The implementation must nevertheless treat them as **display-only strings** and must not surface them in v1, so no partial feature ships by accident. If the owner prefers a minimal schema, a `Name`-only first release is acceptable and the metadata columns can be added later with an additive `ALTER TABLE … ADD COLUMN`; that path costs one extra sync, not a redesign.

---

## 3. Storage location (design question 2)

### 3.1 Recommendation: SQLite, next to `UserCharacters`

| Reason | Detail |
|---|---|
| **Transaction scope** | The suggestion query needs `OpenDkpRoster` **and** `UserCharacters` in one statement to exclude already-claimed names (§6.5). Both are SQLite, so one query answers it. With the cache in MariaDB the exclusion becomes a second round trip or an in-memory filter across two failure domains |
| **Failure isolation** | SQLite is the store the profile page already depends on. Putting the cache in MariaDB would make `/account/profile` degrade whenever the guild store is initialising, reconnecting or unreachable — a new dependency on a page that works today with MariaDB down |
| **Data classification** | The split is stable: SQLite holds accounts, sessions, settings and character names; MariaDB holds guild inventory, its append-only movement ledger, requests and the audit trail. A name-hint cache is application data, not inventory |
| **Migration cost** | SQLite migrations run synchronously before the listener binds, so the table exists before the first request. MariaDB migrations run inside `Initialize`, which retries **while the app is already serving** and is non-transactional (§9.5). A disposable cache has no business entering that risk surface |
| **Disposability** | The cache is re-derivable from a public HTTP endpoint. Losing it in a SQLite restore, or wiping it, costs one refresh |

### 3.2 Rejected: MariaDB guild store

Rejected for four reasons: it couples a profile-form hint to guild-store readiness; it splits the exclusion query across two databases; it adds a migration to the non-transactional, manually recovered MariaDB version stream for data that is not guild data; and it would encourage the *next* feature to treat a snapshot of an external system as guild record.

### 3.3 Rejected: no storage (call OpenDKP per request)

A live call per profile view adds a network dependency and 100–800 ms of latency to a page that must work offline, multiplies provider load by the number of page views, and cannot be cached by the browser because responses are `Cache-Control: no-store`. It is also the only option that makes OpenDKP's availability visible to members as a broken page.

---

## 4. Synchronisation strategy (design question 3)

### 4.1 Options

| Option | Latency added to the page | Provider load | Freshness | Verdict |
|---|---|---|---|---|
| Refresh on **every** page visit | 100–800 ms per view, unbounded when OpenDKP is slow | One call per profile view | Perfect | Rejected: worst availability and load profile for the least valuable freshness |
| Refresh when **stale**, on the request path | Bounded by the client timeout, but still seconds on the first view after expiry | ~1 call/day | ≤ TTL | Rejected as the *blocking* variant; adopted as the **background** variant |
| **Stale-while-revalidate** (serve cache, refresh off-path) | Zero — the page reads SQLite only | ~1 call/day | ≤ TTL + refresh duration | **Recommended** |
| **Scheduled** refresh (daily ticker) | Zero | ~1 call/day regardless of use | ≤ TTL | Good complement; not required in v1 |
| **Manual** refresh | Zero | Bounded by the operator | On demand | Recommended as a diagnostic and recovery control |

### 4.2 Recommended behaviour

```
GET /account/profile
  ├── read cached names (SQLite, indexed, ≤ a few ms) ───────────────▶ render
  └── if cache age > TTL and no refresh in flight and backoff elapsed
        └── go refresh()          (single-flight; committed atomically)
```

Three properties matter:

1. **The page never waits for OpenDKP.** The read path is one SQLite query. Rendering, the character list, add/remove and Discord linking are unaffected even when the refresh goroutine is stuck until its timeout.
2. **A failed refresh is invisible.** The previous snapshot stays in place and keeps serving suggestions; only the diagnostics state changes.
3. **Refreshes do not stampede.** Single-flight per process, plus in-memory backoff after a failure (§5.5).

### 4.3 Why not refresh at startup?

Startup is already a hard gate: the SQLite migration must finish before the listener binds, and the MariaDB supervisor starts alongside it. Adding a network fetch to boot would either delay readiness (unacceptable for a hint) or require the same fire-and-forget goroutine the lazy path already uses. Lazy refresh also means an idle deployment makes **zero** external calls.

### 4.4 Recommended cache lifetime: 24 hours

| Candidate | Calls/month (one instance) | Worst-case staleness | Assessment |
|---|---|---|---|
| 15 minutes | ~2,900 | 15 min | Provider load for data that changes weekly; pointless |
| 1 hour | ~730 | 1 h | Still 30× more load than needed |
| **24 hours** | **~30** | **1 day** | Matches the change rate of a guild roster (new alts, level-ups, rank moves) and tolerates a full day of OpenDKP downtime |
| 7 days | ~4 | 1 week | A member who rolls a new alt waits up to a week for a hint — the exact case the feature exists for |

24 hours is chosen because:

- **The signal is slow.** A roster changes when someone creates, renames, levels or re-ranks a character. A day-old list is still almost entirely correct.
- **The cost of staleness is a hint, not a decision.** A missing suggestion costs keystrokes; a stale *extra* suggestion costs nothing, because the name is ultimately validated by `UserCharacters`, not by the roster.
- **It survives an outage.** With stale-serving, a weekend of OpenDKP downtime is invisible.
- **It is configurable.** `OpenDkpRosterRefreshHours` (1–168, default 24) lets an operator trade load against freshness without a release.

### 4.5 Scheduled refresh: not in v1

The hourly session-purge ticker proves the pattern exists, and a daily ticker would remove the only real cost of the lazy design (the first reader after expiry triggers the refresh). It is deliberately deferred because:

- it consumes a goroutine and a shutdown path for a job whose deadline nobody observes;
- it fetches even when no member opens the profile page;
- the lazy path is already correct, only marginally less warm.

If §8's reporting features arrive, promote it to a daily ticker bound to the run context, started **after** the SQLite store opens and never before the listener binds.

---

## 5. Failure handling (design question 4)

### 5.1 The contract

> **A suggestion is an enhancement. Every failure mode of this feature must be indistinguishable from the feature not existing.**

Concretely: no new error page, no new notice, no banner, no blocking dialog, no change to `/readyz`, no audit entry, and no log line that a member can see. The only place a failure is visible is the Administrator's diagnostics block (§7).

### 5.2 Failure matrix

| Scenario | Detection | Behaviour | Member sees | Diagnostics state |
|---|---|---|---|---|
| DNS failure / connection refused | `http.Client.Do` error | Keep the existing cache; schedule backoff; log at WARN with the error code | Suggestions from the last snapshot, or none | `unreachable` |
| Timeout | `context` deadline or `http.Client.Timeout` (10 s) | As above | As above | `timeout` |
| HTTP 404 / 410 | status ≠ 2xx | As above, and say so loudly — a 404 usually means the roster URL or the guild slug changed | As above | `http_404` |
| HTTP 429 / 503 | status ≠ 2xx, `Retry-After` honoured up to the backoff cap | As above | As above | `http_429` / `http_5xx` |
| Non-JSON body (HTML error page, captive portal, WAF challenge) | `json.Decode` error | Keep the cache; never partially apply | As above | `invalid_json` |
| Body larger than 8 MiB or more than 20,000 records | `io.LimitReader` exhaustion / record counter | Abort before parsing; keep the cache | As above | `too_large` |
| `200` with `[]` | decoded slice length 0 | **Treated as a failure.** The cache is not emptied (§5.3) | Previous snapshot | `empty_roster` |
| Renamed or restructured fields | shape check (§5.4) | Reject the whole payload; keep the cache | Previous snapshot | `shape_mismatch` |
| A few records fail the name rule | per-record filter | Skip those records, keep the rest | Complete list minus invalid names | `ok` (with `SkippedCount` shown) |
| Duplicate names after case folding | unique index on the swap transaction | `INSERT OR IGNORE` semantics: first row wins, duplicates counted | Complete list | `ok` (with `DuplicateCount`) |
| Settings disabled or URL blank | `OpenDkpEnabled = false` | No fetch at all, no query in the page handler | Plain input, no datalist | `disabled` |
| Cache empty and first refresh fails | count = 0 after a failed attempt | Render no datalist; the page is unchanged | Plain input | failure code from above |

### 5.3 Why an empty roster is a failure, not a truth

A `200 []` from a public roster endpoint is far more likely to be an upstream deploy, a renamed client slug or a permissions change than a guild with zero characters. Emptying the cache would delete the feature precisely when members need it, and would do so silently. Therefore:

- an empty result is **rejected** and the previous snapshot continues to serve;
- if the guild genuinely has no characters, the stale list is harmless — it is a hint, and stale names are validated by `UserCharacters` anyway;
- a large but non-empty shrink (new count < 50% of the previous) is **applied** but logged at WARN and flagged in diagnostics, because guild pruning is real and blocking it would leave ghosts; the new count and the delta are recorded in `OpenDkpRosterSync` so an operator can see it happened.

### 5.4 Shape check (API drift)

OpenDKP publishes no versioned contract for this endpoint, so the parser must assume drift:

1. Decode into a slice of a struct with only the five known fields; unknown fields are ignored.
2. Require `Name` to be present and non-empty on **≥ 90%** of records.
3. Require **at least one** record whose name passes `domain.ValidateCharacterName`.
4. If more than **25%** of records are rejected by the name rule, treat the payload as `shape_mismatch` — that ratio means the field moved or changed meaning, not that the guild renamed everyone.
5. Persist only bounded **codes**, never the provider's body or any record content, so a hostile or broken response cannot inject text into the admin page.

### 5.5 Backoff and single-flight

- **Single-flight:** one refresh at a time per process, guarded by a mutex plus an in-flight flag. A second request that finds a refresh running returns immediately.
- **Backoff:** after a failure, the next automatic attempt is not before 5 minutes, then 15, then 60 (cap). Success resets to zero. Backoff lives in memory only: a restart is a legitimate reason to retry immediately, and persisting it would add an unnecessary write path.
- **No retry loop inside one attempt.** One GET per attempt; the next attempt is a new attempt.
- **Manual refresh bypasses backoff** but not single-flight, and is rate-limited (one per 60 s) so a button cannot be used to hammer OpenDKP.

### 5.6 What is deliberately *not* done

- No retry on the request path (would turn a hint into latency).
- No fallback to a second OpenDKP endpoint or a hard-coded roster (hidden dependencies on undocumented endpoints).
- No member-visible "OpenDKP is down" message: it leaks an internal dependency and cannot be acted on by the reader.
- No alerting integration in v1; the WARN log and the diagnostics block are the surface.

---

## 6. User experience (design question 5)

### 6.1 Options

| Option | JavaScript | Server work | Control over styling and ranking | Roster exposure | Accessibility | Verdict |
|---|---|---|---|---|---|---|
| **`<datalist>`** | None | Render names into the page | None — the browser draws the menu; no ranking beyond its own substring match | The whole list is in the HTML | Good: native combobox semantics, announced by screen readers, keyboard-driven | **Recommended for v1** |
| Browser-native autocomplete (`autocomplete="character-name"`) | None | None | None | None | Native | **Rejected:** it recalls what this browser typed before. It cannot know the roster, so it does not solve spelling at all |
| Custom type-ahead (`/static/*.js` + JSON endpoint) | ~120 lines, same-origin | One JSON endpoint | Full: prefix matching, `Class`/`Level` badges, result cap, debounce | Only the matches the member asked for | Requires careful ARIA (`role="combobox"`, `aria-expanded`, `aria-activedescendant`, live region) | **Phase 2**, gated on roster size or metadata |
| JavaScript "search box" (separate field that fills the name input) | Yes | One endpoint | Full | Same as above | Two controls to explain; more error states | **Rejected:** it makes the suggestion a destination instead of an affordance on the field the member is already typing in |

### 6.2 Why `<datalist>` first

1. **It satisfies every stated requirement natively.** Typing filters the list; selecting fills the field; ignoring it and typing something else works; a name that is not in the list submits normally. Free text is the default behaviour of a text input, not an exception that must be coded.
2. **It needs no new route, no CSP change and no asset.** The existing policy is `script-src 'self'`, assets are embedded and pinned by `embed_test.go`, and a new script is a new file to embed, cache-bust and test.
3. **It cannot break the form.** If the datalist is absent, empty or ignored, the markup renders exactly as today. There is no JavaScript failure mode, no partial initialisation, no dependency on `fetch`.
4. **The page already depends on that query.** The profile page reads `UserCharacters` from SQLite; adding one more read from the same database adds no new failure surface.

The cost is page weight and total roster exposure (§6.5), both of which are bounded and measurable. The switch point is explicit: if the roster exceeds **5,000** names, or if `Class`/`Level` must appear in the menu, move to Phase 2 and keep the datalist as the no-JavaScript fallback.

### 6.3 Proposed markup (design sketch, not an implementation)

```html
<label>
  Character name
  <input name="characterName" value="" maxlength="15" autocomplete="off"
         list="opendkp-roster" aria-describedby="character-name-help" required>
  <span class="help" id="character-name-help">
    3–15 letters, exactly as it appears in game.
    Start typing for names from the guild roster; any name is still accepted.
  </span>
</label>
{{if .Suggestions}}
<datalist id="opendkp-roster">
  {{range .Suggestions}}<option value="{{.}}"></option>{{end}}
</datalist>
{{end}}
```

Rules encoded in that sketch:

- `list` and the `<datalist>` are rendered **only** when there is at least one suggestion, so a disabled, empty or failing cache produces byte-identical HTML to today.
- Only the **name** goes into `value`. `label` attributes on `<option>` have inconsistent support and would leak metadata into a tooltip nobody controls.
- The help text stays truthful in both states: it must not say "choose a character" (that would imply a fixed list).
- `required`, `maxlength`, `autocomplete="off"` and the server-side validation are unchanged.

### 6.4 Interaction requirements, mapped

| Requirement | How it is met |
|---|---|
| User begins typing | The browser shows matching options as soon as the field has focus and one character; matching is substring-based and case-insensitive |
| Matching names appear | Native filtering over the rendered options |
| User may select a suggestion | Click, tap, or arrow keys + Enter — all handled by the browser |
| User may ignore suggestions | Press `Esc` or keep typing; the menu closes and the typed value stays |
| User may enter a completely new name | Free text is the input's native behaviour; the server validates with `domain.ValidateCharacterName` and `UserCharacters` as today |
| No accidental submission | The datalist never submits; `Enter` in a single-input form still submits, which is the existing behaviour and is unchanged |

### 6.5 Should names already owned by an account be suggested?

| Choice | Effect on the member | Information disclosed |
|---|---|---|
| Suggest everything | Picking a registered name always ends in `409 "that character name is already registered"` — the single most likely failure the feature could prevent | Nothing beyond the roster |
| **Exclude names registered by any account** (recommended) | The list only offers names that can actually be added; no guaranteed-error choices | The dropdown implies which names are taken. Today the same fact is available one name at a time through the existing `409`; the datalist merely makes it convenient |
| Exclude only the member's own names | Nobody is offered a name they already hold, but other accounts' names still fail | Nothing |

Recommendation: **exclude every name already present in `UserCharacters`** for the member's own page. The 409 already discloses registration on demand, membership of the guild is the audience, and character names are identity rather than secrets. If the owner considers bulk enumeration unacceptable, the third option is a one-line predicate change (`uc.UserID = ?`) with no schema impact — record it as decision D-ODK-6.

The exclusion is also cheap: `NOT EXISTS (SELECT 1 FROM UserCharacters uc WHERE uc.CharacterName = r.CharacterName)` uses `ux_user_characters_name`, and both columns are `NOCASE`, so the comparison is case-insensitive.

### 6.6 Accessibility and platform edge cases

| Case | Handling |
|---|---|
| Screen reader | `<datalist>` on an `<input>` exposes a combobox with a list of options in every current screen reader/browser pair; no ARIA is added, which is the safest option |
| Keyboard only | Native: arrow keys move, `Enter` accepts, `Esc` dismisses |
| `autocomplete="off"` suppressing the menu | Documented in older Safari builds. Verify on the target browsers; if it interferes, drop the attribute for this field only (the browser's history suggestion is a weaker nuisance than a missing roster) |
| Mobile | The native picker is used; the list is capped (§6.2) so the menu stays usable |
| Very large roster | Above 5,000 names the datalist is **not** rendered and diagnostics say why; the input is unchanged. Phase 2 solves it properly |
| Names that cannot be entered | Filtered at ingest, so they never appear as a dead end |
| Member's browser has no datalist support | The attribute is ignored; the form works unchanged |

---

## 7. Administration (design question 6)

### 7.1 What to expose

| Signal | Why | Where |
|---|---|---|
| **Enabled / disabled** | Explains at a glance why no list appears | Settings page, OpenDKP section |
| **Last successful sync** (UTC, plus "3 hours ago") | The only honest statement about freshness | Same |
| **Cached roster size** | Detects a truncated or empty cache at a glance | Same |
| **Last attempt + last error code** | Turns "it stopped working" into "http_404, the slug changed" | Same |
| **Skipped / duplicate counts** | Distinguishes "a few odd names" from "the shape changed" | Same |
| **Manual Refresh** (CSRF `POST`, Administrator only, 60 s rate limit) | Recovery without a restart, and a way to test a settings change immediately | Same |
| The resolved source **URL** (host and path) | Confirms what was actually fetched, especially after a URL change | Same |

### 7.2 Where: the existing settings page, not a new page

`/admin/settings` is already Administrator-only (`CanManageSettings`), already lists configuration, and already has a form-and-CSRF pattern. Adding a read-only status block plus one `POST` endpoint:

- avoids a new page, a new nav entry and the navigation tests that guard them;
- keeps "configure" and "observe" in one place, which is how an operator debugs this feature;
- costs one route in the authorization matrix (`POST /admin/settings/opendkp/refresh` → `classAdmin`).

The refresh handler redirects back with a fixed notice code — `?opendkp=refreshed`, `failed` or `busy` — following the `profileNotice` convention, never echoing a provider message. **Implementation note:** the delivered status/refresh block remains on Settings, and a separate Officer/Administrator character list page was added later under the same cached-roster model (§19.3); it does not change the Settings authorization.

### 7.3 What *not* to expose

- **No member-visible status.** Members see suggestions or nothing.
- **No `/readyz` check.** §10.2.
- **No audit event.** The roster is not guild data and the Audit table lives in MariaDB; writing a sync event would couple a profile hint to the guild store and would flood the trail with a daily no-op. The manual refresh is logged (slog) with the actor name, which is enough for an operational trace.
- **No raw payload, no response body, no `User` field** anywhere in logs, the page or the database.
- **No credential fields.** The endpoint today needs no authentication. If OpenDKP ever requires a token, add it as `SettingSecret` (blank keeps the stored value) and never log it — the settings model already supports this without a design change.

---

## 8. Future use cases (design question 7)

| Use case | Supported by this design? | Gating rule |
|---|---|---|
| Showing `Class`/`Level` beside a member's **own** names ("Shaman, 58 — from OpenDKP") | Yes, columns are cached | Display only, must carry an "as of" date, must never look like a GuildBank attribute |
| Soft validation while typing: "This name is not in the guild roster — add it anyway?" | Yes | A **hint**, never a block; the Add action must remain available with one click and the server must not enforce it |
| Suggestion for **public** requesters on the request form | Yes, same table | Defer until §16 OQ-4 is answered: it exposes the roster to unauthenticated visitors, a different audience from a signed-in profile |
| Guild roster reporting ("who is unranked / inactive / has no account") | Yes, as a **snapshot** report | Every screen must show the sync timestamp; the report may never feed access decisions |
| Rank-based display ("Main/Alt" badge) | Yes, `RankLabel` | Cosmetic. `RankLabel` must never be mapped onto `domain.Role` |
| Notification targeting | **No — by design** | The cache stores neither the OpenDKP `User` nor a Discord ID. Targeting keeps using `Users.DiscordUserID` and the existing linking rules |
| Reconciliation ("roster names no account claims", "profile names absent from the roster") | Yes | Read-only Administrator/Officer report; genuinely useful and safe. The strongest Phase 3 candidate |
| Two-way sync, rank enforcement, automatic character creation | **No** | Out of scope permanently: OpenDKP is a suggestion source, not a master |

The boundary to hold in code review: **the cache may inform what is displayed, never what is permitted.**

---

## 9. Schema impact (design question 8)

This section is implemented as `0006_opendkp_roster.sql`; the DDL below matches the delivered tables and seed rows.

### 9.1 Tables

```sql
-- 0006_opendkp_roster.sql  (implemented 2026-11-29)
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
```

Design notes:

- **`CharacterName` is the primary key.** The column-level `COLLATE NOCASE` makes the implicit primary-key index case-insensitive, so `Geezeer` and `geezeer` are one row and no separate unique index is required. This mirrors the case-insensitive identity `ux_user_characters_name` already enforces.
- **No surrogate ID and no `AUTOINCREMENT`.** The table is replaced wholesale on every successful sync; a rowid alias would grow `sqlite_sequence` for no benefit.
- **Timestamps are `TEXT` in `time.RFC3339Nano`**, matching `formatTime`/`parseTime` in `repository/sqlite/users.go`.
- **`Level` has no `CHECK`.** EverQuest raises the cap; a constraint would eventually reject valid provider data and force a migration for a cosmetic column. The client normalises obviously invalid values to `NULL`.
- **`OpenDkpRosterSync` is a one-row table** (`CHECK (SingletonId = 1)`) rather than key/value rows: the fields are read together on one admin page and written together on one swap.
- **`SourceUrl`** records the URL that produced the current snapshot, so a later settings change cannot misattribute the data.
- **`ETag`** is reserved for conditional requests: if OpenDKP returns an `ETag`, a `304` is a successful no-op refresh that updates `LastAttemptAt`/`LastSuccessAt` only.

### 9.2 Indexes

| Index | Purpose |
|---|---|
| Implicit PK on `OpenDkpRoster (CharacterName COLLATE NOCASE)` | Uniqueness, `ORDER BY CharacterName`, and the prefix range a future `?q=` endpoint would use |

No index is proposed on `ClassName`, `Level` or `RankLabel`. The roster is a few thousand rows; a grouping scan is trivial, and a speculative index is a maintenance cost with no measured benefit. `UserCharacters` keeps its existing two indexes.

### 9.3 Read query shape

v1 renders the whole list (a `SELECT CharacterName ... ORDER BY CharacterName` over ≤5,000 rows), so no search predicate is needed. Phase 2's endpoint would use:

```sql
SELECT r.CharacterName, r.ClassName, r.Level, r.RankLabel
FROM OpenDkpRoster r
WHERE r.CharacterName LIKE ? || '%'
  AND NOT EXISTS (SELECT 1 FROM UserCharacters uc
                  WHERE uc.CharacterName = r.CharacterName)
ORDER BY r.CharacterName COLLATE NOCASE
LIMIT 10;
```

`LIKE` prefix matching is index-assisted because the column is `NOCASE` and `case_sensitive_like` stays at its default. Substring matching (`%q%`) would scan, which is acceptable at this size; if that ever matters the fix is a canonical range predicate, not a new table.

### 9.4 Settings (SQLite `Settings`, no migration)

| Key | Type | Default | Validation |
|---|---|---|---|
| `OpenDkpEnabled` | `boolean` | `false` | `true`/`false` |
| `OpenDkpRosterUrl` | `url` | `https://api.opendkp.com/clients/aeternus/characters` | `https://` only, no credentials or fragment (query parameters are permitted) |
| `OpenDkpRosterRefreshHours` | `integer` | `24` | 1–168 |

A single URL setting (rather than base URL + client slug) keeps another guild's deployment to one edit and avoids inventing a slug grammar GuildBank does not own. The default embeds `aeternus` only as a **default**, never as hard-coded behaviour, so a fork needs no code change.

### 9.5 Migration strategy

- **One additive SQLite migration**, next in sequence after `0005_password_capability.sql`. It creates two new tables and alters nothing, so there is no table rebuild, no `Sessions` cascade and nobody is signed out.
- It runs through the existing synchronous path (`appStore.Migrate` before the listener binds), so the tables exist before the first request and a failure is a startup failure, not a runtime surprise.
- The expected schema version is derived from the embedded migration count, so the existing migration tests pick up version 6 automatically; the change must add the usual content assertions.
- **No MariaDB migration.** The guild-store version stream (currently `0008_inventory_request.sql`) is untouched.
- **Semantics:** the two tables are a cache. A restore that loses them is recoverable with one refresh; no data-repair procedure is needed.

---

## 10. Operational impact (design question 9)

### 10.1 Startup

| Aspect | Impact |
|---|---|
| Migration | One new file creating two empty tables. No `ALTER`, no rebuild, no data movement — microseconds on any realistic SQLite file |
| First render after deploy | No roster yet: the page renders exactly as today, and the first profile view schedules a background refresh |
| Network at boot | **None.** No synchronous fetch, no new goroutine at start in v1 |
| Readiness | Unchanged (§10.2) |
| Rollback | Revert the release; the tables become unreferenced. Deleting them is optional cleanup, not a requirement |

### 10.2 Health and readiness: deliberately excluded

`/readyz` answers "can GuildBank do its job". A roster hint is not part of that job, and adding a check would:

- take the whole installation out of a load balancer because a third-party site had an incident;
- turn an optional feature into an availability dependency;
- break the existing contract that only SQLite, setup state and the MariaDB supervisor appear in `checks`.

If observability is wanted, it belongs on `/admin/settings` (§7) and in the WARN log line — never in `/readyz`.

### 10.3 Performance

| Layer | Cost |
|---|---|
| Read | One indexed `SELECT` over ≤5,000 rows on the same connection pool the profile page already uses; single-digit milliseconds |
| Page weight | ~15 bytes per name (~90 KB at 5,000 names) in an already `no-store` HTML response; above the cap the datalist is skipped (§6.2) |
| Write | One transaction per successful refresh: `DELETE FROM OpenDkpRoster` + batched `INSERT`s + one `OpenDkpRosterSync` upsert. Holds the SQLite write lock for tens of milliseconds, once per TTL |
| Contention | The write is short and rare, but it does take the writer lock. Mitigation: do all parsing and filtering **before** opening the write transaction, insert in one prepared statement, and skip the write entirely on a `304` |
| External | ≤ 1 request per TTL per instance (~30/month) |

### 10.4 Refresh frequency and multi-instance behaviour

- One instance: ≤ 1 automatic request per TTL, plus manual refreshes.
- **Multiple instances** sharing a SQLite file are not a supported topology (SQLite is the per-instance application store), but if two processes did run, each would refresh independently. The work is idempotent, bounded and cheap, so no coordination is needed; if it ever mattered, the fix is an `OwnerInstance` column, not a redesign.
- Changing `OpenDkpRosterRefreshHours` takes effect on the next read — no restart, because the setting is read per refresh decision.

### 10.5 API dependency risk

| Risk | Mitigation |
|---|---|
| Endpoint disappears or moves | Configurable URL; `404` reported prominently; feature degrades to plain input |
| Response shape changes | Shape check (§5.4) rejects rather than corrupts; no partial application |
| Rate limiting or blocking | One call/day, identifiable `User-Agent`, no retries in a tight loop, backoff on failure |
| Slow response | 10 s client timeout, body cap 8 MiB, record cap 20,000; the request path never waits |
| Provider outage during a deploy | Irrelevant: the cache is served from SQLite and a fresh install simply has no suggestions |
| Terms of use | The endpoint is already public and read-only; GuildBank sends no credentials, writes nothing and identifies itself. Confirm with the guild that read access is intended before enabling |

### 10.6 Deployment considerations

- **Off by default.** `OpenDkpEnabled = false` means a deploy changes nothing observable until an Administrator enables it and saves a URL.
- **No new environment variables**, no secrets, no container changes, no new ports or egress rules beyond outbound HTTPS to `api.opendkp.com`.
- **No new dependency**: `net/http`, `encoding/json` and the existing bounded-client pattern only.
- **Logging**: one INFO per successful refresh (count, duration) and one WARN per failure (code only). A daily INFO line is the entire steady-state log volume.
- **Restore/DR**: nothing to restore; a cache rebuilds itself.
- **Multi-tenant forks**: the URL is a setting, so the same binary serves a different guild by configuration.

---

## 11. Recommended implementation approach (design question 10)

### 11.1 Components

| Component | Package / file | Responsibility |
|---|---|---|
| `OpenDkpClient` | `internal/platform/opendkp/client.go` | Bounded GET, status handling, `io.LimitReader`, JSON decode into the five-field record struct, `ETag`/`If-None-Match`, `User-Agent: GuildBank/<version>`, error codes from §5.2. Mirrors `internal/platform/discord/client.go`. A `nil *http.Client` falls back to the shared bounded default, exactly as Discord does |
| `RosterService` | `internal/service/opendkp.go` | `Suggestions(ctx, userID, limit)`; `Status(ctx)`; `Refresh(ctx, actor)`; `MaybeRefresh(ctx)` with single-flight, backoff and the TTL decision. Reads settings through `SettingsService` (already a dependency of every service) and never touches repositories directly |
| `RosterRepository` | methods on the existing `repository/sqlite` store | `ListRosterNames(ctx, excludeUserID, limit)`; `ReplaceRoster(ctx, records, sync)` in one transaction; `RosterSyncStatus(ctx)` |
| `domain` types | `internal/domain/opendkp.go` | `RosterEntry` (name, id, class, level, rank), `RosterSyncState`, and the error codes as constants. Name normalisation/validation reuses `NormalizeCharacterName` + `ValidateCharacterName` |
| Wiring | `internal/platform/app/app.go` | `opendkp.NewClient(nil)` → `service.NewRosterService(settingsService, appStore, client, logger)`. No new goroutine. Passed into `api.Deps` |
| API surface | `internal/api/router.go`, `internal/api/profile.go`, `internal/api/settings.go` | Add `Suggestions []string` to `profilePageData`; render the datalist in `account_profile.html`; extend the settings page model with the status block; add the refresh route |
| Template | `internal/web/templates/account_profile.html` | `list=` attribute plus a conditional `<datalist>` (§6.3) |
| Settings | `internal/service/settings.go` | Three definitions plus validators |

### 11.2 Read path (v1)

```
accountsHandler.Profile
  ├── characterService.List(ctx, userID)               (unchanged)
  ├── roster.Suggestions(ctx, cap)                    (new; may return nil)
  │     ├── settings.OpenDkpEnabled? false or error → nil
  │     ├── store.ListRosterNames(...) → names
  │     └── roster.MaybeRefresh(ctx)   → fire-and-forget, never awaited
  └── render: Suggestions non-empty → datalist; empty or nil → current markup
```

Rules:

- `Suggestions` returns `(nil, nil)` for **every** error path; the handler has no error branch, which is what keeps the page identical.
- `MaybeRefresh` must never block the response: it starts a goroutine holding its own `context.WithTimeout`, derived from the **process** context rather than the request, so a member closing the tab cannot cancel a write mid-transaction.
- The write goroutine is bounded: at most one in flight, no queue.

### 11.3 Write path (unchanged, restated)

`POST /api/v1/me/characters` keeps its full current behaviour: normalise, validate, check the per-user cap inside the transaction, insert, `409` on `ux_user_characters_name`, audit `CHARACTER_ADDED`. The roster is not consulted. A name typed manually, a name chosen from the datalist and a name that is not in the roster are identical from the server's point of view. **That identity is the point of the whole design.**

### 11.4 Phasing

| Phase | Contents | Ships independently? |
|---|---|---|
| **P1 — v1** | Migration, client, service, read path, datalist, settings block with status and manual refresh | Yes |
| **P2 — metadata and scale** | `GET /api/v1/characters/suggestions?q=` (authenticated, rate-limited, `limit ≤ 10`), same-origin type-ahead with `Class`/`Level`, datalist retained as fallback | Yes, on top of P1 |
| **P3 — reporting** | Read-only reconciliation view for Officers ("roster names no account claims", "profile names absent from the roster", sync health), optional daily ticker | Yes, independently valuable |

Each phase is separately revertible. P2 adds one route to the authorization matrix (authenticated class); P3 adds one page and one route.

### 11.5 Explicitly not part of the recommendation

- No scheduled ticker in v1 (§4.5).
- No `/readyz` check (§10.2).
- No audit event (§7.3).
- No member-visible status, error or badge.
- No CSRF-free refresh endpoint, and no `GET` that mutates.
- No storage of the OpenDKP `User` handle, ever.

---

## 12. Alternatives considered (summary)

| # | Alternative | Why rejected |
|---|---|---|
| A1 | Live OpenDKP call per profile view | Availability, latency and provider-load cost for zero benefit (§3.3) |
| A2 | Cache in MariaDB | Couples a profile hint to guild-store readiness; splits the exclusion query (§3.2) |
| A3 | Store only `Name`, no second table | Acceptable, but the sync table is needed anyway for §7 diagnostics, and the metadata columns cost nothing while avoiding a later migration (§2.4) |
| A4 | Store the OpenDKP `User` handle | Turns a hint cache into an identity directory; no use case; invites misuse (§2.2) |
| A5 | One row per account↔character link, joined to `Users` | Creates a parallel ownership model competing with `UserCharacters`; the roster is not an ownership source (§2.3) |
| A6 | Blocking refresh on expiry | Adds seconds to the first view after expiry; SWR has no downside at this data scale (§4.1) |
| A7 | Refresh on every visit | §4.1 |
| A8 | Long TTL (7 days) | Fails the primary use case — a new alt is not suggested for a week (§4.4) |
| A9 | Delete the cache on an empty response | Turns an upstream incident into silent feature deletion (§5.3) |
| A10 | Hard validation against the roster | Violates "manual entry must always work"; OpenDKP is not authoritative (§2.1) |
| A11 | Suggest every roster name, including claimed ones | Guarantees `409` choices (§6.5) |
| A12 | An `autocomplete` token instead of a datalist | Cannot know the roster (§6.1) |
| A13 | Custom type-ahead in v1 | New asset, route, CSP surface and ARIA contract for no v1 requirement (§6.1) |
| A14 | A separate "search OpenDKP" field | Splits the interaction across two controls; confusing (§6.1) |
| A15 | Import OpenDKP ranks into GuildBank roles | Entitlement from an external system — explicitly out of scope (§8) |
| A16 | Startup sync | Delays readiness or adds fire-and-forget complexity at boot (§4.3) |
| A17 | Load the roster by a MariaDB `LOAD DATA`/scheduled SQL job | Untestable in-process, couples the stores, no graceful degradation |
| A18 | A generic "external roster provider" abstraction now | One provider, one endpoint; an interface with a single implementation is speculative generality. The client is small and can be generalised when a second source exists |

---

## 13. Risks and edge cases

### 13.1 Risks

| Risk | Likelihood | Impact | Mitigation |
|---|---|---|---|
| The endpoint is undocumented and changes without notice | Medium | Suggestions stop | Shape check, error codes, stale-serving, configurable URL (§5.4) |
| An operator enables the feature and expects enforcement | Low | Confusion, support load | Help text and admin diagnostics state plainly that names are suggestions; no enforcement code exists to mislead (§2.3) |
| Bulk disclosure of guild characters to every signed-in member | Medium | Privacy grumble, not a breach | Exclude claimed names, cap at 5,000, members only in v1, open question §16 OQ-3 |
| SQLite write lock during the swap | Low | A concurrent profile write could see `SQLITE_BUSY` briefly | Parse and filter before the transaction, one batched insert, sub-100 ms write once per TTL; the existing busy-timeout behaviour applies |
| Page weight at the 5,000 cap | Low | ~90 KB extra HTML | Cap enforced; above it the datalist is skipped and Phase 2 takes over (§6.2) |
| Stale names offered after a rename | Certain, within TTL | A member picks an outdated name | Accepted: the name is a hint, server validation is unchanged, and the "as of" date is in diagnostics |
| Accidental wipe of the roster by an operator | Low | No suggestions until the next refresh | Recovery is a manual refresh; documented |

### 13.2 Edge cases to cover in tests

| Case | Expected |
|---|---|
| Roster empty, feature enabled, first visit | No datalist, page identical to today, refresh attempted once |
| `OpenDkpEnabled = false` | No fetch, no query, no datalist, diagnostics `disabled` |
| URL blank or malformed | Setting validation rejects a non-`https` value at save time; at runtime an unparsable stored value yields `disabled` |
| Duplicate names differing only by case | One row, `DuplicateCount = 1` |
| Name with digits or punctuation (`Geezeer2`, `O'Brien`) | Skipped at ingest, `SkippedCount` incremented, never suggested |
| 16+ character name | Skipped (`ValidateCharacterName` rejects >15) |
| `Name` missing on every record | `shape_mismatch`, cache untouched |
| Body of exactly 8 MiB / 20,000 records | Accepted at the boundary, rejected one past it |
| `304 Not Modified` | No write, `LastSuccessAt` updated, `CharacterCount` preserved |
| Provider returns 200 with names, then 500 | Second attempt leaves the cache intact; `LastErrorCode = http_500` |
| Concurrent profile requests after expiry | Exactly one refresh; the second returns immediately |
| Member already holds 10 names | Suggestions still render; the add returns the existing cap error — unchanged behaviour |
| Suggestion equals a name the member already holds | Excluded from the list |
| Name in the datalist, registered by another account mid-session | `409` on submit with the existing message — the exclusion is a convenience, not a guarantee |
| Feature enabled on a fork with a different guild | Works by changing one setting |
| Restore of an old SQLite file without the tables | Migration creates them empty at startup |
| Process shutdown during a refresh | The write goroutine's context is cancelled; a half-written swap is impossible because it is one transaction |

---

## 14. Estimated implementation complexity

| Work item | Estimate |
|---|---|
| Domain types + error codes + unit tests | 0.25 day |
| `OpenDkpClient` (bounded GET, decode, shape check, `ETag`) + `httptest` tests | 0.5 day |
| SQLite repository (both tables' queries, transactional swap) + tests | 0.5 day |
| `RosterService` (TTL, single-flight, backoff, `Suggestions`, `Status`, `Refresh`) + fake-clock tests | 0.5 day |
| Migration `0006` + migration/schema tests | 0.1 day |
| Profile handler/model/template + tests (datalist present, absent, disabled) | 0.25 day |
| Settings definitions, validators, status block, refresh route, notices, authorization matrix + tests | 0.5 day |
| Documentation (ProjectStatus entry, DatabaseDesign note) | 0.15 day |
| **P1 total** | **≈ 2 developer-days** |
| P2 JSON endpoint + type-ahead asset + ARIA + tests | ≈ 1 day |
| P3 reconciliation report + daily ticker | ≈ 0.5–1 day |

Confidence: **high for P1.** The risky parts are pre-solved — the bounded client is a copy of `discord/client.go`, the migration matches `0003`'s additive shape, and the template change is one attribute plus a conditional block. The only genuinely new logic is the TTL/single-flight/backoff state machine (≈60 lines) and the transactional swap, both directly testable with a fake clock and `httptest`.

---

## 15. Decision register (adopted)

| ID | Decision |
|---|---|
| D-ODK-1 | OpenDKP is a **suggestion source only**; manual entry always works; no enforcement, no gating |
| D-ODK-2 | The cache lives in **SQLite**, in `OpenDkpRoster` + `OpenDkpRosterSync` |
| D-ODK-3 | Store `Name`, `CharacterId`, `Class`, `Level`, `Rank`; **never** `User` |
| D-ODK-4 | Stale-while-revalidate with a **24 h** default TTL; stale data served indefinitely while refreshes fail |
| D-ODK-5 | An **empty** or shape-invalid response is a failure; the cache is never emptied by it |
| D-ODK-6 | Suggest only names **not already claimed** in `UserCharacters` (the owner may narrow to the member's own names) |
| D-ODK-7 | The UI is a native **`<datalist>`** in v1; type-ahead is Phase 2 |
| D-ODK-8 | Administration is a **status block + manual refresh** on `/admin/settings`, visible to `CanManageSettings` only. **Implementation extension:** a read-only `/admin/opendkp/characters` page with its own manual refresh is visible to Officers and Administrators (§19.3) |
| D-ODK-9 | **No** `/readyz` check, **no** audit event, **no** member-visible error state |
| D-ODK-10 | The feature ships **disabled**; enabling is an explicit Administrator action |
| D-ODK-11 | The client mirrors `internal/platform/discord`: 10 s timeout, 512-byte error excerpts, `io.LimitReader` |
| D-ODK-12 | No new dependency, no MariaDB migration, no new goroutine in v1 |

---

## 16. Open questions and approved answers

| ID | Question | Approved answer |
|---|---|---|
| OQ-1 | Should `Class`/`Level` be stored even though v1 does not show them? | Yes — free at swap time, avoids a later migration (§2.4) |
| OQ-2 | Should the exclusion in D-ODK-6 cover all accounts' names, or only the member's own? | All accounts' names (§6.5) |
| OQ-3 | Is bulk disclosure of the roster to signed-in members acceptable? | Yes for members; not for public requesters until separately approved |
| OQ-4 | Should the public request form (`request_form.html`, free-text branch) also offer suggestions? | Defer to Phase 2 with an explicit decision, since it changes the audience |
| OQ-5 | Is the 5,000-name datalist cap the right switch point to Phase 2? | Yes, with the real roster size measured after the first sync |
| OQ-6 | One roster URL setting, or base URL plus guild slug? | One URL setting (§9.4) |
| OQ-7 | Is a scheduled daily refresh wanted despite the lazy design? | No in v1; revisit with Phase 3 |

---

## 17. Validation performed

| Layer | Test |
|---|---|
| `domain` | Roster-entry normalisation, name filtering, error-code mapping |
| `platform/opendkp` | `httptest` server: 200/304/404/429/500, HTML body, truncated JSON, oversized body, slow response, renamed field, empty array |
| `repository/sqlite` | Swap in a transaction (rollback leaves the old rows), NOCASE uniqueness, `DuplicateCount`, exclusion query, sync-status upsert |
| `service` | TTL boundaries with a fake clock, single-flight under concurrent calls, backoff schedule, empty-response rejection, shrink warning, disabled/blank-URL short-circuit |
| `api` | Profile page renders a datalist when suggestions exist and is **byte-identical** when not; the settings status block for each error code; the refresh route requires CSRF and Administrator; authorization matrix and enforcement sweeps updated |
| Manual | Disable the network and confirm the profile page, add, remove and Discord linking are unaffected |

---

## 18. Bottom line

Cache the OpenDKP roster in SQLite, refresh it lazily at most once per configured interval in the background, render the names as a native `<datalist>` beside the existing character-name input, and show the sync state to Administrators. Every failure path renders the page exactly as it looks without the feature, the roster never enters an authorization decision, and `UserCharacters` with its case-insensitive unique index remains the only source of truth about who owns what. **Implemented 2026-11-29**, with one delivered extension: the Officer/Administrator character list (§19.3).

---

## 19. Implementation record (2026-11-29)

Phase 1 is implemented, including one delivered extension: the
Officer/Administrator OpenDKP Character List. The feature remains off by default
and none of the invariants in §2.3 changed.

### 19.1 Delivered components

| Area | Implementation |
|---|---|
| Schema | SQLite migration `internal/repository/sqlite/migrations/0006_opendkp_roster.sql` creates `OpenDkpRoster` and `OpenDkpRosterSync` exactly as specified and seeds the three settings (`OpenDkpEnabled=false`, Aeternus URL, `24` hours). No MariaDB migration. |
| Client | `internal/platform/opendkp/client.go`: one bounded GET with a 10 s timeout, 8 MiB body cap, 20,000-record cap, `ETag`/`If-None-Match`, `Accept: application/json`, `GuildBank/<version>` user agent, case-insensitive field matching, name normalisation/validation and the §5 shape checks. Error codes are the `domain.RosterError*` constants; the provider excerpt stays in memory for a DEBUG log only. |
| Domain | `internal/domain/opendkp.go`: `RosterEntry`, `RosterSyncState`, `RosterCharacter` (the joined read projection) and the bounded error codes. The OpenDKP `User` handle remains absent. |
| Repository | `repository/sqlite/opendkp_characters.go`: claim-excluded names for suggestions; one-transaction `ReplaceRoster`; `RosterSyncStatus`; `MarkRosterAttempt`; and `ListRosterCharacters`, a read-only `LEFT JOIN` to `UserCharacters`/`Users` for account and Discord mapping. |
| Service | `service/opendkp.go`: `Suggestions`, `Characters`, `MaybeRefresh`, `Refresh`, `Status` and `Enabled`, with TTL, single-flight, 5/15/60-minute backoff, 60-second manual throttle, 30-second refresh bound, stale-on-failure and success-backoff reset. Store/fetcher interfaces keep `api` independent of repositories. |
| Profile | `account_profile.html` renders `list="opendkp-roster"` and a `<datalist>` only when suggestions are non-empty. The read path calls `Suggestions` and never waits for a refresh; free text remains valid and server-side character validation is unchanged. |
| Settings | The three definitions are in `service.SettingDefinitions` with validators. `/admin/settings` renders the roster status block and the CSRF-protected Administrator refresh action; responses use `?opendkp=refreshed|failed|busy` and never echo provider text. |
| Wiring | `platform/app` constructs the client and service; `api.Deps` carries the service; no goroutine is started at boot. |

### 19.2 Synchronisation and cache behaviour as implemented

- A profile read serves the cached list and calls `MaybeRefresh`; the decision is
  skipped when disabled, unconfigured, already refreshing, backing off or within
  the configured TTL.
- An empty, invalid or shape-mismatched payload is a failure and leaves the old
  snapshot. A `304` updates only timestamps/ETag. Failure updates the attempt and
  error columns without changing the roster or `CharacterCount`.
- A successful refresh parses and filters before opening the transaction, then
  deletes and inserts the snapshot and writes the sync row in one commit. A
  case-duplicate is ignored at insert and counted; a shrink below half the prior
  count is applied and logged.
- Refreshes use a detached process context rather than the request context;
  shutdown cancels the attempt and rolls back the swap.

### 19.3 Officer/Administrator Character List (implementation extension)

The implementation extends Phase 1 with a roster-visibility page. This is additional to
D-ODK-8's Administrator settings block, not a replacement for it.

| Concern | Implemented behaviour |
|---|---|
| Routes | `GET /admin/opendkp/characters` and `POST /admin/opendkp/characters/refresh` in the existing `officer` group. The settings refresh remains Administrator-only. |
| Data source | SQLite only. `RosterService.Characters` calls `ListRosterCharacters`; the page never calls OpenDKP and does not require suggestions to be enabled. |
| Columns | Character name, claiming GuildBank account, Discord linked flag, Discord username, class, level and rank. Unclaimed names stay visible with blank account/Discord values. |
| Search/filter | Case-insensitive contains search over character, account and Discord username; claim status (`all`/`claimed`/`unclaimed`); Discord status (`all`/`linked`/`not-linked`). Unknown values normalise to `all`. |
| Sort | `name`, `account`, `discord`, `class`, `level`, `rank`; `asc`/`desc`; character name is the stable tie-breaker and level compares as a zero-padded number. Unknown values normalise to name/ascending. |
| Summary/states | Last successful sync, cached, claimed and unclaimed totals, and the filtered “shown” count. Disabled, unconfigured, empty, no-match and unavailable-store states are rendered explicitly. |
| Refresh | Reuses `refreshRosterOutcome` (the Settings action's implementation) and redirects with the same bounded outcomes. The action is CSRF-protected, throttled and single-flight; it writes no audit row. |
| Navigation | The Administration landing page carries an “OpenDKP characters” card linking to the page. |


### 19.4 Claim feedback change

A rejected duplicate claim now identifies the attempted name in both transports:
the HTML profile field error and the JSON `characterName` field message read
`The character "<name>" has already been claimed. If you believe this is
incorrect, please contact an officer.` The owner is never disclosed. The message
is generated by the API handler from the submitted value, not by the repository,
so the store's uniqueness rule is unchanged.

### 19.5 Validation

`gofmt -l internal` prints nothing; `go build ./...`, `go vet ./...` and
`go test ./... -count=1 -timeout 300s` pass. Tests cover the migration and its
seed/survival/NOCASE invariants, the client's status/shape/limit handling,
service TTL/backoff/single-flight/manual refresh, atomic swap rollback,
claim-excluded and joined repository reads, settings validation/persistence,
profile suggestions, the character list's authorization/search/filter/sort/
summary/notices, the refresh outcomes and the named claim message.

### 19.6 Known limitations

- The character list is unpaginated and renders every cached row (the refresh
  client bounds the cache at 20,000; the 5,000-name limit applies only to the
  profile suggestion list).
- There is no scheduled ticker, startup fetch or background reconciliation.
- The roster is not authoritative and never feeds ownership, authorization,
  notification targeting or audit.
- `/readyz` remains unaffected by OpenDKP availability.
- The deferred Phase 2 type-ahead endpoint and Phase 3 reconciliation report are
  not part of this implementation.