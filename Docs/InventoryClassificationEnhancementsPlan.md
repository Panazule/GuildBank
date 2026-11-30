# Inventory Classification Enhancements — Implementation Plan

**Status:** approved plan implemented 2026-11-29. The schema, source parsing,
classification, generalized merge, slot read/display/filter path, import/admin
counts and public/admin JSON/UI surfaces are present with tests. Historical
rows are intentionally not backfilled; the production inventory reset remains
the launch gate. The delivered result and validation are recorded in §17.

**Revision 2 (2026-11-29):** incorporates the owner decisions on classification
precedence, spell-style tradeskill consolidation, the pre-launch production
inventory reset, `SlotsMask` persistence, slot normalization, slot display and
public/admin scope. This revision **removes** the previously proposed historical
classification backfill, one-time consolidation migration and
`-consolidate-tradeskills` command. No historical cleanup project is required.

**Requested outcomes:**

1. Add **Tradeskill** as a third inventory category alongside **Item** and
   **Spell**, sourced from the imported `items.tradeskills` flag.
2. Make tradeskill records use the existing spell-style consolidation model:
   one active inventory record per item, with later imports adding quantity.
3. Decode the imported `items.slots` bitmask into readable equipment-slot names.
4. Display a Slots column and add slot filtering to the inventory UI.
5. Add Tradeskill to item-type filtering and display.

**Inputs already available in GuildBank:**

- `GuildBankItems`, `ImportList`, the import pipeline, the public/admin inventory
  read paths and the move/issue/return ledger.
- The externally owned, read-only MariaDB `items` table, already used for
  `id`, `name`, `classes` and `races` during import and manual creation.
- `items.tradeskills` and `items.slots`, both decimal text in the supplied
  collector schema (`LONGTEXT` in `Docs/Samples/EQItemList-items.sql`).

No new external integration, credential, service, network call or Go module
dependency is required.

---

## 1. Executive summary

The clean implementation is a **snapshot-and-merge** design:

- Resolve `tradeskills` and `slots` from `items` at the same point where
  `classes` and `races` are already resolved.
- Store the resulting category in `GuildBankItems.ItemType` as `Tradeskill`.
- Apply one classification precedence everywhere:
  1. source `tradeskills = 1` → `Tradeskill`;
  2. otherwise the existing `Spell:` / `Song:` / `Ancient:` name detection →
     `Spell`;
  3. everything else → `Item`.
- Store the raw slot bitmask on `GuildBankItems.SlotsMask`. The mask is the
  durable, queryable value; human-readable slot names are decoded per render.
- Treat `Tradeskill` exactly like `Spell` in the import and manual-create merge
  paths, keyed by `(ItemType, EQUID)`, with `Item` retaining today’s behaviour.
- Normalize only the paired slots: left/right ear → `Ear`, left/right wrist →
  `Wrist`, left/right ring → `Finger`.
- Filter by the normalized slot’s bitmask, using a parameterized bitwise
  predicate against `SlotsMask`, while exposing only canonical slot names.
- Perform **no historical data operation**. The planned production inventory
  reset supplies a clean launch baseline. Existing development/test duplicates
  are acceptable; future imports must behave correctly.

The recommended decision is **GO**, subject to the migration, reset, scope and
performance conditions in §14. The feature requires one MariaDB **schema**
migration but **no data migration, no startup backfill, no bulk conversion, and
no one-time tradeskill consolidation command**.

Until the production reset is executed, legacy rows retain their stored type and
`SlotsMask = NULL`; they are displayed as `Unknown` slots and are not
reclassified or merged. That pre-reset state is explicitly accepted and is not a
launch blocker if the reset gate in §14 is met.

### 1.1 Owner decisions applied

| Decision | Approved position | Effect on this plan |
|---|---|---|
| D-IC-O1 | Three categories: `Item`, `Spell`, `Tradeskill`. | Enum and all validators accept three values. |
| D-IC-O2 | Precedence: `tradeskills = 1`, then spell name detection, then `Item`. | Classification is source-first and shared by import and manual create; reads consume the stored result. |
| D-IC-O3 | Tradeskills consolidate like spells; quantity is what matters. | Reuse the spell merge key, target selection and quantity update rather than invent a new engine. |
| D-IC-O4 | No historical cleanup, consolidation migration or bulk command. | Remove all backfill and remediation work from scope. Existing dev/test duplicates are tolerated. |
| D-IC-O5 | Persist `SlotsMask` on `GuildBankItems`. | Retained after a persistence review in §3.3; no live `items` join on inventory reads. |
| D-IC-O6 | Normalize ear, wrist and finger; retain all other slot names. | One canonical table drives display, validation and filter masks. |
| D-IC-O7 | Display readable names; no numeric masks; visible wrapping; not tooltip-only. | Public and admin list/detail UI; no JavaScript requirement. |
| D-IC-O8 | Public and administrative inventory pages are both in scope. | Includes type filters, slot columns/filters and detail rows; page coverage is listed in §11.2. |

---

## 2. Current-state analysis

### 2.1 The logical item and inventory projections

`internal/domain/item.go` currently exposes only:

```go
type Item struct {
    EQUID     uint64
    Name      string
    ClassList uint64
    RaceList  uint64
}
```

`internal/repository/mariadb/items.go` is deliberately the only file that knows
the physical source table. Its `itemColumns` constant is:

```go
id, name, classes, races
```

`slots` and `tradeskills` are therefore not read today, even though the source
rows contain them.

The inventory projection is just as narrow:

- `domain.InventoryRecord` and `domain.PublicInventoryItem` carry `ItemType`,
  quantity, class/race strings, metadata-missing state and dates. They do not
  carry a slot mask.
- `domain.AdminInventoryItem` has the same public metadata plus location,
  recipient, lifecycle and movement fields. It also has no slot mask.
- `domain.GuildBankItem`, the import/admin write projection, has no slot field.

### 2.2 How Item vs. Spell classification works today

There are two separate entry paths:

**Import classification**

- `internal/service/import_normalize.go` contains:

  ```go
  func ClassifyItem(name string) domain.ItemType
  ```

- The rule is name-only:
  - `Spell:`, `Song:` or `Ancient:` followed by an optional whitespace and a
    colon → `Spell`.
  - Everything else → `Item`.
- `internal/service/import_upload.go` classifies each parsed row by name,
  checks that one EQUID does not receive conflicting types in the same batch,
  then resolves metadata for the distinct EQUIDs and stages the rows.
- The staged type is persisted in `ImportList.ItemType`.

**Manual administration**

- The create form and JSON API carry an explicit `itemType` of `Item` or
  `Spell`.
- `internal/service/admin_inventory.go` validates that value and writes it into
  `GuildBankItems`.

The stored database contract is a two-value enum:

```sql
-- ImportList
ItemType ENUM('Item','Spell') NOT NULL
-- GuildBankItems
ItemType ENUM('Item','Spell') NOT NULL
```

Public/admin filters validate the same two values and add an exact
`ItemType = ?` predicate.

### 2.3 How spell consolidation works today

Spell consolidation is implemented in two related places.

**Import commit — `internal/service/import_commit.go`**

- `commitAttempt` gathers the distinct EQUIDs of selected spell rows.
- `ImportCommitTx.ActiveSpells` locks active spell rows for those EQUIDs.
- `buildCommitPlan`:
  - aggregates every selected spell row by EQUID, summing quantity;
  - finds the active spell rows for that EQUID;
  - uses the **lowest active `GuildBankItemID`** as the merge target;
  - creates one new spell row when no active target exists;
  - otherwise adds the aggregated quantity to the target;
  - preserves the target’s dates and `SourceLocation`;
  - warns when more than one active target exists;
  - rejects a quantity above the `uint32` storage range.
- For multiple selected rows of the same spell, the first row supplies the
  location and dates for a newly created record.
- `AddSpellQuantity` updates `Quantity`, `ModAt`, `ModBy` and `ModByUserID`
  only. It never changes `DateAdded`, `DateOpen` or `DateBazaar`.
- Audit writes one `ITEM_UPDATED` row per merge, with old/new quantity and
  movement/provenance fields.

**Manual create — `internal/service/admin_inventory.go`**

- `AdminWriteTx.FindActiveSpells` locks active spell rows by EQUID.
- `createAttempt` uses the first (lowest ID) active row, refuses explicit
  `dateOpen`/`dateBazaar` on a merge, checks the `uint32` sum, calls
  `AddSpellQuantity`, writes a `RECEIVE` movement and an `ITEM_UPDATED` audit.
- An unresolved-identity placeholder EQUID is deliberately not merged.

This is exactly the model the approved tradeskill rule asks for. The existing
logic should be generalized, not copied into a second divergent implementation.

### 2.4 How ordinary item consolidation works today

Ordinary items are **not** merged on import:

- each selected staged line creates one row with that line’s quantity;
- a later import of the same EQUID creates another row.

The owner-run `-consolidate-items` maintenance command folds legacy ordinary
items that share the complete provenance (EQUID, location, recipient and all
three lifecycle dates) into the lowest ID. That is a different rule from spells:
it is location/date-sensitive and is not used by the import path.

Tradeskills must **not** reuse that provenance-grouping command. They need the
spell rule: group by `(ItemType, EQUID)` and ignore location, dates and physical
stackability.

### 2.5 Read, filter and UI paths

Public reads (`internal/repository/mariadb/inventory.go`):

- explicit projection `GuildBankItemID, EQUID, Name, ItemType, Quantity,
  ClassString, RaceString, MetadataMissingFg, DateAdded, DateOpen, DateBazaar`;
- predicates for name, class, race, item type and availability;
- the repository rejects any item type other than `Item` or `Spell`.

Admin reads (`internal/repository/mariadb/admin_inventory.go`):

- explicit projection and two derived `UNION ALL` projections for issued rows;
- predicates for id, EQUID, name, recipient, metadata, location group and item
  type;
- the same two-value type validation.

Public UI (`internal/web/templates/inventory_list.html`):

- filters: search, class, race, item type, availability, sort;
- table: Name, Type, Class, Race, Qty, Availability, Link;
- no slot column and no slot filter.

Admin UI (`internal/web/templates/admin_inventory.html`):

- filters: search, id, EQUID, location group, recipient, metadata, item type,
  status, sort, page size;
- table: Select, ID, EQUID, Name, Type, Qty, Availability, Location, Group,
  Recipient, Status, Modified, Actions;
- no slot column and no slot filter.

Import UI (`internal/web/static/imports.js` and `import_detail.html`):

- summary tiles count Item rows/units and Spell rows/quantity/new/merged;
- the staged-row Type column displays the persisted `ItemType`;
- the commit help text says items create rows and spells merge by EQUID.

### 2.6 Gaps and consequences

| Gap | Consequence if unchanged |
|---|---|
| `items.slots` and `items.tradeskills` are never read | No slot display/filter and no source-accurate tradeskill category are possible. |
| `GuildBankItems.ItemType` is a two-value enum | A stored `Tradeskill` category cannot be written or validated. |
| Tradeskills are classified by name only | A source-flagged tradeskill with an ordinary name is stored as `Item` and never consolidates. |
| Merge planning and `AddSpellQuantity` are spell-specific | Tradeskills would need a parallel, drift-prone implementation. |
| Public/admin projections have no slot value | Slots cannot be rendered or filtered without a live join or a new snapshot column. |
| Import summary knows Item and Spell only | Counts and commit messages would omit the new category. |
| Historical rows have no slot snapshot and may have the wrong type | Existing rows remain `Item` with `Unknown` slots until the planned reset. This is accepted; no remediation is planned. |

---

## 3. Recommended architecture and decision record

### 3.1 Proposed decisions

| ID | Decision | Rationale |
|---|---|---|
| D-IC-01 | Add `Tradeskill` as the third persisted `ItemType`. | It is an inventory category with different consolidation semantics; deriving it at read time would make filters and merges depend on a live source join. |
| D-IC-02 | Apply the precedence `tradeskills = 1` → `Tradeskill`, then the existing spell-name rule → `Spell`, otherwise `Item`. The source flag is authoritative. | Implements the approved business rule and avoids classifying by an unreliable display-name convention. |
| D-IC-03 | Tradeskills use spell-style consolidation keyed by `(ItemType, EQUID)`, with the lowest active ID as the target; duplicate targets are warned about, never auto-removed. | Reuses the approved, already-tested spell model; `ItemType` keeps a hypothetical same-EQUID spell and tradeskill apart. |
| D-IC-04 | Cache the raw source slot bitmask in nullable `GuildBankItems.SlotsMask`; do not live-join the external `items` table on inventory reads. | Keeps inventory self-contained and queryable. `NULL` means “not captured”; `0` means a known item with no slots. The persistence decision is re-reviewed in §3.3. |
| D-IC-05 | Normalize paired slots before display and filtering. | Approved rule: ear, wrist and finger are presented and filtered as one name each. |
| D-IC-06 | Decode labels on render; do not persist a slot-name string or a decoded-label cache. | At most 100 public / 200 admin rows per page; 20 table checks per row is negligible and avoids stale labels. |
| D-IC-07 | Filter slots with `(SlotsMask & ?) <> 0`, using a server-owned normalized mask constant. | Correctly matches either left/right source bit without parsing display text. |
| D-IC-08 | Add one forward-only MariaDB **schema** migration; no SQLite migration. | SQLite owns accounts/settings/roster; inventory is MariaDB. The migration expands enums and adds a nullable column only. |
| D-IC-09 | Do not add a historical classification backfill, slot backfill, consolidation migration, bulk conversion or owner-run consolidation command. | The production inventory is reset before launch; old rows and duplicate development/test data are explicitly outside the remediation scope. |
| D-IC-10 | Read paths, filters, reports and templates consume the stored `ItemType`; they never re-derive it from the name or a live `items` lookup. | One write-time decision keeps display, filtering and reporting consistent. |

### 3.2 Why not read slots directly from `items` on every inventory query

A `LEFT JOIN items` would avoid a new column, but it has three costs:

1. The inventory read path would become dependent on the external `items`
   table, even though `GuildBankItems` already snapshots its derived metadata.
2. It would introduce a second source of truth for the displayed type:
   `ItemType` says `Tradeskill`, while `items.tradeskills` could later disagree.
3. It does not solve the `ItemType` enum, import merge or historical
   classification problems; those still need stored data and code changes.

The existing design already snapshots class/race strings from `Items`.
Snapshotting the slot mask and the category is consistent with that contract.

### 3.3 Persistence review: should `SlotsMask` live on `GuildBankItems`?

The owner preference is to persist the mask. This revision tested that preference
against the alternatives rather than accepting it uncritically.

**Case for persistence (recommended)**

- **Self-contained inventory.** `GuildBankItems` already snapshots the
  descriptive metadata used by inventory reads (`Name`, `ClassString`,
  `RaceString`, missing-metadata state). Slot data belongs to the same snapshot.
- **Availability.** Public inventory remains readable when the external,
  read-only `items` collector is unavailable or being refreshed. A live join
  would make a display/filter feature depend on that service being up.
- **No repeated lookups.** A list of 100 public or 200 admin rows can decode
  labels from one integer already in the row. A join or per-row metadata lookup
  adds work to every list, sort, pager and count query.
- **Efficient filtering.** `(SlotsMask & ?) <> 0` filters directly in the guild
  store. A live-join design would either make the slot predicate depend on the
  external table or force a second query to translate display names into source
  IDs.
- **Minimal storage.** One nullable `INT UNSIGNED` is 4 bytes per row plus null
  overhead; even 250k rows is a small, bounded addition compared with the
  existing descriptive strings.
- **Consistent with class/race.** The codebase already accepts snapshot
  staleness for `ClassString` and `RaceString`; slot data is the same kind of
  imported metadata.

**Case against persistence**

- It duplicates source data, so an edit to `items.slots` is not reflected in
  existing inventory rows until those rows are re-imported.
- It adds one field to every `GuildBankItems` insert and one projection/scanner
  field to every inventory read.
- A nullable column needs an explicit `SlotsKnown` distinction so `NULL` and a
  legitimate zero are not confused.

**Rejected alternatives**

| Alternative | Why it is not recommended |
|---|---|
| `LEFT JOIN items` on every inventory query | Adds cross-store availability and performance coupling, complicates paging/counts and still leaves `ItemType` stored. |
| Fetch slots only on the detail page | The slot column and filter need the value for every listed row; a detail-only lookup cannot support them. |
| Persist decoded slot text | Lossy, bulky, hard to filter and requires a data rewrite if normalization changes. |
| Persist a separate slot-membership table | Strong for a future indexed/filter-heavy phase, but unnecessary for Phase 1 and adds write complexity now. |
| No snapshot, decode from `items` at startup into memory | Creates a large in-memory dependency and still needs a fallback when the source is unavailable. |

**Decision:** keep `SlotsMask` on `GuildBankItems`. The only material drawback is
staleness, which is already an accepted property of the inventory metadata
snapshot. If source slot edits become frequent, a later explicit refresh command
can update the cached mask; that is not part of this feature.

### 3.4 Why not store slot names as text

- Normalization rules can change (for example, a future decision to show left and
  right separately), and a text column would need a data rewrite.
- Filtering by a normalized text value would require string matching rather than
  a bit test.
- A bitmask is the source contract; keeping it avoids lossy conversion.

### 3.5 Item-type precedence

The single classification rule should be:

```text
if Items row exists and tradeskills = 1
    -> Tradeskill
else if the name matches ^(Spell|Song|Ancient)\s*:
    -> Spell
else
    -> Item
```

Important consequences:

- A source-flagged tradeskill wins even if its display name begins with
  `Spell:`, `Song:` or `Ancient:`; the source flag is the business fact.
- An unresolved EQUID has no source flag. It keeps the existing name-prefix
  fallback (`Spell`/`Song`/`Ancient` → `Spell`, otherwise `Item`).
- The classification conflict check still applies when one EQUID appears more
  than once in a batch and the resulting types disagree.
- The persisted staged `ItemType` is the value the import review, summaries and
  commit use; no handler or template recomputes it from the display name.
- Because commit already re-resolves `ItemMetadata`, it must revalidate the
  staged type against the source tradeskill flag. A mismatch (for example, the
  source changed between upload and commit) fails the commit with a field-aware
  validation error asking for a re-upload; it is never silently committed under
  the stale category.
- Manual creation applies the same precedence at the moment of write. A
  submitted `Tradeskill` against a resolved non-tradeskill source row is a
  `422`; a source-flagged tradeskill submitted as `Item` or `Spell` is forced to
  `Tradeskill`.
- Filters, lists, detail pages, API responses and report/audit totals consume the
  stored `ItemType`. They must not re-derive it from the name or a live `items`
  lookup. This is what keeps import, manual creation, filtering, display and
  reporting consistent.

Categorization therefore belongs in the write paths: import upload after metadata
resolution, import commit revalidation, and manual create after metadata
resolution. Read paths only filter and display the stored `ItemType`.

### 3.6 Tradeskill merge key

Use `(ItemType, EQUID)` rather than EQUID alone:

- it makes the merge explicit and prevents a future data anomaly from folding a
  spell and a tradeskill with the same numeric identifier together;
- it lets the same generic query and merge code serve both mergeable types;
- ordinary `Item` rows remain outside the merge path.

The active target for a mergeable type is the lowest active
`GuildBankItemID` with that type and EQUID. Additional active duplicates are a
non-fatal integrity warning, exactly as they are for spells today.

---

## 4. Data model and migration

### 4.1 Source parsing

Extend the logical item contract in `internal/domain/item.go`:

```go
type Item struct {
    EQUID      uint64
    Name       string
    ClassList  uint64
    RaceList   uint64
    Slots      uint64
    Tradeskill bool
}
```

`internal/repository/mariadb/items.go` should select:

```go
const itemColumns = `id, name, classes, races, slots, tradeskills`
```

Parsing rules:

| Source column | Rule |
|---|---|
| `slots` | Reuse `parseMaskColumn("slots", value)`: NULL/blank → `0`; trim; base-10 `uint64`; malformed value is an error. |
| `tradeskills` | NULL/blank → `false`; trim; parse base-10. `0` → `false`, `1` → `true`; any other non-zero value is treated as `true` defensively. |

`slots` is **not** a 16-bit class/race-style mask and must not be passed through
`decodeMask`. `65535` is a legitimate slot combination (bits 0–15), not `ALL`.
The slot range currently uses bits 0–22.

### 4.2 Proposed MariaDB migration

The next migration is
`internal/repository/mariadb/migrations/0009_inventory_classification.sql`.
The current highest applied migration is `0008_inventory_request.sql`.

```sql
-- 0009_inventory_classification.sql
-- Add the Tradeskill inventory category and cache the source slot bitmask.

ALTER TABLE ImportList
    MODIFY COLUMN ItemType ENUM('Item','Spell','Tradeskill') NOT NULL;

ALTER TABLE GuildBankItems
    MODIFY COLUMN ItemType ENUM('Item','Spell','Tradeskill') NOT NULL;

ALTER TABLE GuildBankItems
    ADD COLUMN SlotsMask INT UNSIGNED NULL;
```

Notes:

- `SlotsMask` is nullable deliberately. Existing rows become `NULL` (“slot data
  has not been captured”), while a new row with metadata present writes `0` for
  a known non-equippable item. This distinction is required even though no
  historical repair is planned: it prevents a valid zero from being mistaken for
  missing data and keeps the migration additive.
- The migration does not classify, consolidate, delete or rewrite any existing
  inventory row. Existing `Item`/`Spell` types and quantities are untouched.
  Existing rows keep `SlotsMask = NULL` and display as `Unknown`; the production
  reset is the accepted boundary that removes this pre-launch state.
- There is no backfill, no startup repair and no data-conversion script in the
  deployment. The migration only changes the schema.
- No `AFTER` clause is used. The projection is explicit, and avoiding an
  optional column-position clause keeps the additive operation as cheap as the
  server permits.
- `MODIFY COLUMN` expands the enum without rewriting existing values. Appending
  an enum member may still force a table operation depending on the MariaDB
  version; validate on a clone and treat it as a maintenance migration.
- The migration does **not** update historical rows. It does not join the
  external `items` table, so a migration can never fail merely because the
  collector table is unavailable or stale.
- Downgrade is not supported. An older binary rejects `Tradeskill` in its scan
  validators and cannot safely serve the changed data; deployment is
  code-plus-migration and rollback is forward-fix only.

The migration hash manifest in
`internal/repository/mariadb/migration_files_test.go` must add the new file and
its SHA-256. Its structural test should assert the two enum expansions and the
new nullable column, and should continue to forbid `DROP`, `TRIGGER` and
`PROCEDURE`.

### 4.3 Domain and storage fields

Add these fields consistently:

| Type | New fields |
|---|---|
| `domain.Item` | `Slots uint64`, `Tradeskill bool` |
| `service.ItemMetadata` | `SlotsMask uint64`, `SlotsKnown bool`, `Tradeskill bool` |
| `domain.GuildBankItem` | `SlotsMask uint64`, `SlotsKnown bool` |
| `domain.InventoryRecord` | `SlotsMask uint64`, `SlotsKnown bool` |
| `domain.PublicInventoryItem` | `SlotsMask uint64`, `SlotsKnown bool` (or decoded `Slots []string` plus `SlotsKnown`) |
| `domain.AdminInventoryItem` | `SlotsMask uint64`, `SlotsKnown bool` |

`SlotsKnown` is true only when the source row was available and its `slots`
column was parsed. It is false for:

- a legacy row whose `SlotsMask` is still `NULL`;
- a row whose `MetadataMissingFg = 1` and whose source row is absent.

The insertion path writes SQL `NULL` when `SlotsKnown` is false and the numeric
mask otherwise. `insertInventoryRows` grows from 19 to 20 columns. The shared
insert is used by import commit, manual create and partial-return lot creation;
all three must copy `SlotsMask`/`SlotsKnown`.

`SlotsMask` is **not** added to `ImportList`. Upload uses resolved metadata only
to classify the staged row and produce warnings; commit already re-resolves
metadata for the selected rows and writes the mask into the new inventory
record. Persisting a second slot snapshot on staging would add a column, a
scanner and a staleness window without changing the committed result.

### 4.4 Projection reads

Update every explicit projection:

- `publicInventoryColumns`: add `SlotsMask`.
- `adminInventoryColumns`: add `SlotsMask`.
- `adminIssuedSelect` and `adminLotUnionSelect`: add `i.SlotsMask` in the same
  column position so the shared scanner remains valid.
- All scanners: scan `sql.NullInt64`; `Valid` becomes `SlotsKnown`, `Int64`
  becomes `SlotsMask`.
- The public/admin type validators accept `Item`, `Spell` and `Tradeskill`.

No other table needs a schema change:

- `ImportList` already stores `ItemType`; it only needs the enum expansion.
- `InventoryMovement` does not need slots; it references the lot, and the lot
  carries the mask.
- Audit JSON does not need the mask for this feature; existing audit payloads
  remain valid.

### 4.5 Backfill recommendation

**No backfill is recommended or required.** The production inventory reset is
the data-boundary decision. The migration must not:

- classify existing rows as `Tradeskill`;
- fill existing `SlotsMask` values;
- merge or soft-delete duplicate rows;
- rewrite `ImportList` or open batches;
- run a hidden startup repair.

If the reset cannot be completed, the only acceptable choices are to delay the
launch or obtain an explicit owner decision to expose the partial legacy state
(`Item` rows and `Unknown` slots). Reintroducing an unapproved backfill or
consolidation command would contradict this revision.

---

## 5. Tradeskill classification and consolidation

### 5.1 Metadata resolution

`ItemMetadataService` already resolves `classes` and `races`. Extend
`ItemMetadata` and `generate`:

```go
type ItemMetadata struct {
    EQUID           uint64
    Name            string
    ClassString     string
    RaceString      string
    SlotsMask       uint64
    SlotsKnown      bool
    Tradeskill      bool
    MetadataMissing bool
    Warnings        []ItemWarning
}
```

`generate(item domain.Item)` copies `item.Slots` to `SlotsMask`, sets
`SlotsKnown = true`, and copies `item.Tradeskill`. `missing(ref)` leaves
`SlotsKnown = false`, `SlotsMask = 0` and `Tradeskill = false`; the existing
`metadata_missing` warning remains the explanation.

No extra source query is needed: the same batch read that resolves class/race
metadata now returns `slots` and `tradeskills`.

### 5.2 Classification helper

Replace the one-argument helper with a source-aware helper while preserving the
name-prefix fallback:

```go
// ClassifyItem applies source-authoritative tradeskill classification first,
// then the existing Spell/Song/Ancient prefix rule.
func ClassifyItem(name string, tradeskill bool) domain.ItemType {
    if tradeskill {
        return domain.ItemTypeTradeskill
    }
    if spellPrefix.MatchString(strings.TrimSpace(name)) {
        return domain.ItemTypeSpell
    }
    return domain.ItemTypeItem
}
```

If keeping the old one-argument signature is preferred for callers that only have
a name, add it as a thin wrapper that passes `false`; the import and manual paths
must call the source-aware form.

Stage-time order in `ImportService.Upload` changes:

1. Parse the file.
2. Build the distinct EQUID references.
3. Resolve `ItemMetadata` for those references.
4. Build the per-EQUID type map using `ClassifyItem(row.Name,
   metadataByEQUID[row.EQUID].Tradeskill)`.
5. Detect classification conflicts as today.
6. Build `ImportList` rows with the resolved `ItemType`. Slot data is not staged.

Resolving metadata before classification is required because the tradeskill
flag lives in the source, not the staged name. The extra cost is neutral: the
existing code already resolves metadata before staging.

At commit, `resolveCommitMetadata` already runs for the selected rows. Before
building the plan, compare the staged type with
`ClassifyItem(row.Name, metadata[row.EQUID].Tradeskill)` when metadata is
present. Treat metadata as present only when the entry exists, its `EQUID`
matches and `MetadataMissing` is false. A disagreement must fail the commit with
a validation error on `selection` (for example, “source classification changed;
re-upload the batch”). If metadata is missing, retain the staged fallback
because there is no source fact to compare. This revalidation makes the source
precedence true at the moment of write without mutating an already-reviewed
batch.

### 5.3 Import commit: generalize the spell merge

`ImportCommitTx.ActiveSpells` should become a generic merge-target read, for
example:

```go
ActiveMergeTargets(ctx context.Context, equids []uint64) ([]domain.GuildBankItem, error)
```

with SQL:

```sql
SELECT GuildBankItemID, ItemType, EQUID, Quantity, SourceLocation, Name
FROM GuildBankItems
WHERE DeletedFg = 0
  AND ItemType IN ('Spell', 'Tradeskill')
  AND EQUID IN (...)
ORDER BY GuildBankItemID
FOR UPDATE
```

Then `buildCommitPlan`:

1. Creates a map keyed by:

   ```go
   type mergeKey struct {
       ItemType domain.ItemType
       EQUID    uint64
   }
   ```

2. Aggregates selected `Spell` and `Tradeskill` rows separately, summing
   quantities and retaining the first staged row for location/dates.
3. Looks up active targets by `(type, EQUID)`.
4. Sorts each target group by ascending `GuildBankItemID` and selects the first.
5. Creates one new row when no active target of the same type exists.
6. Adds the aggregated quantity to an existing target when one exists.
7. Leaves ordinary `Item` rows in the existing one-row-per-staged-line path.
8. Never changes an existing target’s `Name`, `ClassString`, `RaceString`,
   `SlotsMask`, `SourceLocation`, `DateAdded`, `DateOpen` or `DateBazaar`.
   Only `Quantity`, `ModAt`, `ModBy` and `ModByUserID` change.

**Exact target-selection rule**

For a selected tradeskill with EQUID *E*:

1. Read all rows where `DeletedFg = 0`, `ItemType = 'Tradeskill'` and
   `EQUID = E`, locking them `FOR UPDATE` and ordering by
   `GuildBankItemID`.
2. If the set is empty, create one `Tradeskill` record with the aggregate
   quantity from this selection.
3. If the set is non-empty, add the aggregate quantity to the **lowest
   `GuildBankItemID`** in that set.
4. If the set contains more than one row, emit a non-fatal
   `duplicate_tradeskill_target` warning naming the survivor and the number of
   duplicates. Do not merge, delete, restore or otherwise modify the other rows.
5. A same-EQUID active `Item` or `Spell` row is **not** a candidate target and is
   never reclassified by an import. It remains a separate record.

This is deliberately the existing spell rule. It ignores location, lifecycle
dates, stackability and source rows that are not already `Tradeskill`. No
historical duplicate is adopted, converted or removed.

The `mergePlan` should carry `ItemType` so the repository update/audit can be
type-specific if required. `AddSpellQuantity` becomes:

```go
AddMergeQuantity(ctx, id int64, itemType domain.ItemType, qty uint32,
    at time.Time, actorName string, actorID int64) error
```

and its SQL must keep the existing `GuildBankItemID = ?` and `DeletedFg = 0`
predicates and add `ItemType = ?` (the exact mergeable type). The `SET` clause
changes only `Quantity`, `ModAt`, `ModBy` and `ModByUserID`; it must never write
`ItemType`. Keeping the type in the predicate makes the lowest-ID selection safe
under concurrency and makes an accidental cross-type merge impossible.

The new-row path uses `aggregate.first.LocationRaw`,
`aggregate.first.LocationGroup`, `aggregate.first.LocationSort` and the commit
date fields exactly as the spell path does. For a tradeskill, the first staged
row's location is the record's displayed location even if the same item appeared
in several bank locations. That is the same documented compromise spells make.
The new row also copies `ItemMetadata.SlotsMask` and `SlotsKnown`; a merge never
rewrites the target’s mask.

`ImportMaxRows` must count `itemCount + newSpellCount + newTradeskillCount`.
The `uint32` sum check applies to both mergeable types.

### 5.4 Import summary, review and commit result

`domain.ImportTotals` and `domain.ImportSummary` should gain:

```go
TradeskillRows      int
TradeskillQuantity  uint64
DistinctTradeskills int
NewTradeskills      int
MergedTradeskills   int
```

`SelectedTotals` adds:

```sql
COALESCE(SUM(ItemType='Tradeskill'),0) AS TradeskillRows,
COALESCE(SUM(CASE WHEN ItemType='Tradeskill' THEN Quantity ELSE 0 END),0) AS TradeskillQuantity,
COUNT(DISTINCT CASE WHEN ItemType='Tradeskill' THEN EQUID END) AS DistinctTradeskills
```

`SpellPreview` should be generalized to a merge preview that groups both
mergeable types by `(ItemType, EQUID)` and fills active targets from
`ItemType IN ('Spell','Tradeskill')`.

`InventoryRecordsToCreate` becomes:

```text
item rows + new spells + new tradeskills
```

`TotalRecordsToImport` becomes:

```text
item rows + distinct spells + distinct tradeskills
```

`domain.CommitResult` should add:

```go
TradeskillRecordsCreated int
TradeskillRecordsMerged  int
TradeskillQuantityAdded  uint64
```

`TotalRecordsAffected` includes all three created/merged counts. If duplicate
active target rows are found, expose an additive
`DuplicateTradeskillTargets` field (reusing the existing duplicate-target shape)
so the API can retain the current `duplicateSpellTargets` contract unchanged.
Audit payloads add the same totals under `tradeskill*` keys; the event types
remain `IMPORT_COMMITTED`, `ITEM_CREATED` and `ITEM_UPDATED`. No new audit
vocabulary is introduced.

`internal/api/imports.go` adds the new summary/commit response fields. Existing
JSON fields are unchanged, so current consumers remain valid.

`internal/web/static/imports.js` adds summary cards:

```text
Tradeskill rows   <rows> rows / qty <quantity>
Tradeskills       <new> new / <merged> merged
```

The commit confirmation and success text remain record-based and therefore
already include tradeskill records once the counts are correct.

`import_detail.html` updates the help text:

> Committing creates one inventory record per selected item line, merges spells
> and tradeskills by EQUID, and lets tradeskills consolidate regardless of
> physical stackability.

### 5.5 Manual create and update

**Create**

- Add `Tradeskill` to the HTML select and both JSON/form parsers.
- Allow quantity up to the `uint32` ceiling for Tradeskill, matching Spell;
  retain `AdminMaxItemQuantity` for ordinary Item.
- Resolve metadata before deciding the final type. Recommended rule:
  - If the resolved source row says `tradeskills = 1`, force the row type to
    `Tradeskill` even if the caller submitted `Item` or `Spell`.
  - If the caller submitted `Tradeskill` but the source row says it is not a
    tradeskill (and metadata is present), return a `422` field error.
  - If metadata is missing, honor the submitted type; an unresolved identity is
    never merged anyway.
- Perform the **final** quantity-cap validation after the authoritative type is
  known. Today `prepareCreate` validates quantity before metadata; the
  implementation must revalidate after the override so a legitimate tradeskill
  quantity above the ordinary-item cap is not rejected merely because the
  caller initially selected `Item`.
- Reuse the generalized `FindActiveMergeTargets` and `AddMergeQuantity` path.
  Refuse explicit `dateOpen`/`dateBazaar` on a merge, exactly as spells do.
- Write the same `RECEIVE` movement and `ITEM_UPDATED` audit for a tradeskill
  merge. The movement is quantity-based and does not consult stackability.
- The create form label should read
  `Tradeskill (one record; quantity merged by EQUID)`.

**Update**

- `ItemType` is immutable in the edit form and JSON contract, as today.
- The quantity cap check should continue to apply only to `Item`; Tradeskill
  follows the Spell `uint32` rule.
- Editing a Tradeskill row does not change its type, slot mask or merge target.

### 5.6 Read and issue semantics

- Tradeskill rows are ordinary inventory records for list, detail, request,
  issue, return and removal purposes; only their classification and merge rule
  differ.
- The issue path already derives partial issuance from on-hand quantity, not
  EQUID stackability (`admin_movement.go` comment at the `partial :=` branch).
  No change is needed and no stackability lookup may be added.
- A Tradeskill merge is a `RECEIVE` movement just like a spell merge, so the
  ledger and audit history remain complete.
- `removePartialIssued` and any other path that copies a lot must copy
  `SlotsMask` and `SlotsKnown` in addition to the existing descriptive fields.

### 5.7 Historical data boundary and duplicate-row behaviour

**Owner decision:** a production inventory reset is planned before launch. There
is no historical cleanup project, no classification backfill, no slot backfill,
no consolidation migration and no bulk conversion command. Development/test
duplicates are acceptable. The requirement is that **future imports behave
correctly**.

Consequences of that decision:

- The migration leaves every existing `GuildBankItems` row untouched. Existing
  rows keep their stored `ItemType`, quantity, dates, location, audit history
  and `SlotsMask = NULL`.
- Existing rows are not reclassified as `Tradeskill` even when the source says
  `tradeskills = 1`.
- Existing rows are not adopted as merge targets unless they are already active
  `Tradeskill` rows.
- Existing rows display `Unknown` in the Slots column until they are removed by
  the reset.
- No startup repair, owner command, dry run, batch job or manual SQL script is
  part of the delivery.

**Future imports when duplicate historical rows already exist**

The merge algorithm in §5.3 is the complete rule. In practical terms:

| Existing rows for the selected EQUID | What the next import does |
|---|---|
| No active `Tradeskill` row | Creates one new `Tradeskill` record with the aggregate selected quantity. Existing `Item` or `Spell` rows with that EQUID are ignored and remain visible. |
| One active `Tradeskill` row | Adds the aggregate selected quantity to that row. |
| Two or more active `Tradeskill` rows | Adds the aggregate quantity to the **lowest active `GuildBankItemID`**; leaves every other row untouched; emits `duplicate_tradeskill_target` naming the survivor. |
| Active `Tradeskill` plus active `Item` duplicates | Merges into the lowest active `Tradeskill`; the `Item` duplicates remain separate and are never converted. |
| Only issued/soft-deleted rows | They are not active targets; a new active `Tradeskill` row is created. |
| Multiple selected rows for the same EQUID | Their quantities are summed first, then one target is created or incremented. |

This means the “one row” invariant applies to rows written after the feature:
the first new import creates one active `Tradeskill`, and later imports add to
it. Pre-existing `Item` duplicates can coexist until the production reset; that
is the accepted historical boundary, not a defect to repair in this release.

**What the import does not do**

- It does not soft-delete, merge or rewrite an old `Item` row, even if its EQUID
  is now source-flagged as a tradeskill.
- It does not fold a `Spell` and a `Tradeskill` together; the key includes
  `ItemType`.
- It does not consult stackability, location, lifecycle dates or pending
  requests when choosing the target. The spell rule is intentionally
  location- and date-agnostic.
- It does not repair old slot metadata. Newly written rows carry the current
  source mask; old rows remain `Unknown`.

**Existing open import batches**

A batch staged before deployment has its old `ItemType` values persisted. The
recommended policy is to discard or re-upload such a batch after the change.
`ImportList` is not rewritten because it is a record of what was staged and
reviewed. The commit-time classification revalidation in §5.2 turns a stale
source-flagged type into an explicit validation error rather than silently
committing the wrong category. No migration, backfill or startup reconciliation
rewrites an open batch.

---

## 6. Slot decoding

### 6.1 Canonical slot table

The source contract is `bit = 1 << slot ID`. The normalized values below are
the **only** values accepted by the `slot` query parameter and rendered by the
UI.

| Source ID | Source slot | Filter value | Display label | Source bits | Normalized mask |
|---:|---|---|---|---:|---:|
| 0 | Charm | `charm` | Charm | 0 | 1 |
| 1 | Left Ear | `ear` | Ear | 1 or 4 | 18 |
| 2 | Head | `head` | Head | 2 | 4 |
| 3 | Face | `face` | Face | 3 | 8 |
| 4 | Right Ear | `ear` | Ear | 1 or 4 | 18 |
| 5 | Neck | `neck` | Neck | 5 | 32 |
| 6 | Shoulders | `shoulders` | Shoulders | 6 | 64 |
| 7 | Arms | `arms` | Arms | 7 | 128 |
| 8 | Back | `back` | Back | 8 | 256 |
| 9 | Left Wrist | `wrist` | Wrist | 9 or 10 | 1536 |
| 10 | Right Wrist | `wrist` | Wrist | 9 or 10 | 1536 |
| 11 | Range | `range` | Range | 11 | 2048 |
| 12 | Hands | `hands` | Hands | 12 | 4096 |
| 13 | Primary | `primary` | Primary | 13 | 8192 |
| 14 | Secondary | `secondary` | Secondary | 14 | 16384 |
| 15 | Left Ring | `finger` | Finger | 15 or 16 | 98304 |
| 16 | Right Ring | `finger` | Finger | 15 or 16 | 98304 |
| 17 | Chest | `chest` | Chest | 17 | 131072 |
| 18 | Legs | `legs` | Legs | 18 | 262144 |
| 19 | Feet | `feet` | Feet | 19 | 524288 |
| 20 | Waist | `waist` | Waist | 20 | 1048576 |
| 21 | Power Source | `power_source` | Power Source | 21 | 2097152 |
| 22 | Ammo | `ammo` | Ammo | 22 | 4194304 |

The ordered canonical display and filter list is exactly the first occurrence
order above, omitting the duplicate left/right rows:

```text
All slots, Charm, Ear, Head, Face, Neck, Shoulders, Arms, Back, Wrist,
Range, Hands, Primary, Secondary, Finger, Chest, Legs, Feet, Waist,
Power Source, Ammo
```

These are the **only** visible names. `Left Ear`, `Right Ear`, `Left Wrist`,
`Right Wrist`, `Left Ring` and `Right Ring` are never displayed or offered as
filter values in Phase 1. Filtering still tests the underlying bitmask: the
`Ear` filter uses the union of the two ear bits, and similarly for `Wrist` and
`Finger`.

### 6.2 Domain representation

Put the canonical table in `internal/domain/item.go` so validation, decoding and
SQL predicates cannot drift:

```go
type ItemSlot string

const (
    ItemSlotCharm       ItemSlot = "charm"
    ItemSlotEar         ItemSlot = "ear"
    ItemSlotHead        ItemSlot = "head"
    ItemSlotFace        ItemSlot = "face"
    ItemSlotNeck        ItemSlot = "neck"
    ItemSlotShoulders   ItemSlot = "shoulders"
    ItemSlotArms        ItemSlot = "arms"
    ItemSlotBack        ItemSlot = "back"
    ItemSlotWrist       ItemSlot = "wrist"
    ItemSlotRange       ItemSlot = "range"
    ItemSlotHands       ItemSlot = "hands"
    ItemSlotPrimary     ItemSlot = "primary"
    ItemSlotSecondary   ItemSlot = "secondary"
    ItemSlotFinger      ItemSlot = "finger"
    ItemSlotChest       ItemSlot = "chest"
    ItemSlotLegs        ItemSlot = "legs"
    ItemSlotFeet        ItemSlot = "feet"
    ItemSlotWaist       ItemSlot = "waist"
    ItemSlotPowerSource ItemSlot = "power_source"
    ItemSlotAmmo        ItemSlot = "ammo"
)

type ItemSlotDefinition struct {
    Slot  ItemSlot
    Label string
    Mask  uint64
}

var ItemSlotDefinitions = []ItemSlotDefinition{
    {ItemSlotCharm, "Charm", 1 << 0},
    {ItemSlotEar, "Ear", (1 << 1) | (1 << 4)},
    // ...
}
```

Expose:

```go
func (s ItemSlot) Valid() bool
func (s ItemSlot) Label() string
func CanonicalItemSlot(value string) (ItemSlot, bool) // case-insensitive, trims
func SlotFilterMask(slot ItemSlot) uint64
```

`CanonicalItemSlot` accepts `power_source` and should also accept
`power source` as a tolerant spelling; the canonical returned value is
`power_source`. It does not accept `left ear`, `right ear`, `left wrist`,
`right wrist`, `left ring` or `right ring`; those are raw source values, not
approved filter values.

### 6.3 Decoder

Add a pure decoder alongside the class/race decoders, for example
`internal/service/slot_mask.go`:

```go
func DecodeItemSlots(mask uint64) []domain.ItemSlot {
    result := make([]domain.ItemSlot, 0, len(domain.ItemSlotDefinitions))
    for _, definition := range domain.ItemSlotDefinitions {
        if mask&definition.Mask != 0 {
            result = append(result, definition.Slot)
        }
    }
    return result
}
```

Because `Ear`, `Wrist` and `Finger` each have a two-bit normalized mask and
appear only once in the definition list, a mask containing both left and right
bits yields one label. The order is the table order, so display is stable.

Decoding occurs in the API/view-model mapping (`inventoryItemViewOf`,
`adminItemViewOf` or the shared `SlotViewOf` helper), not in SQL and not in a
template. Templates receive labels; they never perform bit arithmetic.

### 6.4 Approved examples

| Mask | Bits | Display |
|---:|---|---|
| `0` | none | no slots (rendered as `—`) |
| `1` | 0 | Charm |
| `18` | 1 and 4 | Ear |
| `1536` | 9 and 10 | Wrist |
| `98304` | 15 and 16 | Finger |
| `24576` | 13 and 14 | Primary, Secondary |
| `8388607` | 0–22 | all 20 normalized slots |
| `NULL` / not captured | unknown | Unknown |

`24576` is `8192 + 16384`, so it must display exactly two names and no numeric
value. `18`, `1536` and `98304` each collapse their paired source slots to one
name.

### 6.5 Unknown bits, zero and missing data

- Bits 0–22 are defined. Bits above 22 are ignored for display and filtering;
  they are preserved in `SlotsMask` and can be reported as a non-fatal
  `undefined_high_bits` warning with `Field = "slots"`, `Mask` and `HighBits` if
  warning parity with class/race decoding is desired.
- A zero mask is **not** an error. It means an item has no wearable slots (for
  example, a tradeskill component), and the UI must not display `0`.
- `SlotsKnown = false` means the mask could not be captured (legacy row or
  missing metadata). Display `Unknown`, not `—`, because the absence is not a
  conclusion about the item.
- Never use the class/race `decodeMask` helper for slots. It treats `65535` as
  `ALL` and only reads 16 bits, both of which are wrong for the slot contract.

### 6.6 Caching and formatting

No persistent decoded cache is recommended:

- decode cost is at most 20 table entries per row;
- public page size is 50 by default and 100 maximum;
- admin page size is 50 by default and 200 maximum;
- a per-request map of mask → labels would add complexity for no measurable
  gain.

Formatting:

- use `strings.Join(labels, ", ")` for text output, or render each label in a
  `span`;
- preserve the canonical order;
- render visible text; do not make the numeric mask the visible value;
- let the container wrap naturally to approximately three slot names per line;
  do not hard-code line breaks or split a multi-word slot name;
- do not use a tooltip as the only presentation (Phase 1 requirement);
- if a value is later exposed in JSON, expose the labels and an explicit
  `slotsKnown` boolean rather than requiring clients to decode the mask.

---

## 7. API, filtering and UI recommendations

### 7.1 View and API shape

Add a presentation helper that returns both the canonical labels and whether the
slots are known:

```go
type SlotView struct {
    Labels []string
    Known  bool
}

func SlotViewOf(mask uint64, known bool) SlotView
```

For JSON, expose:

```json
"slots": ["Primary", "Secondary"],
"slotsKnown": true
```

The labels are already normalized and ordered. Do not expose `slotsMask` in the
public response. The admin response may expose the same `slots`/`slotsKnown`
shape; internal handlers may still use the raw mask for filtering.

This is an additive JSON change. Existing fields remain unchanged.

### 7.2 Public inventory filters

Add a **Slot** select without reordering or removing existing controls:

```text
Search | Class | Race | Item type | Slot | Availability | Sort
```

Recommended markup:

```html
<label>
  Slot
  <select name="slot">
    {{range .SlotOptions}}<option value="{{.Value}}"{{if .Selected}} selected{{end}}>{{.Label}}</option>{{end}}
  </select>
</label>
```

Use the existing `inventorySelectOption` shape. Values and labels:

| Value | Label |
|---|---|
| empty | All slots |
| `charm` | Charm |
| `ear` | Ear |
| `head` | Head |
| `face` | Face |
| `neck` | Neck |
| `shoulders` | Shoulders |
| `arms` | Arms |
| `back` | Back |
| `wrist` | Wrist |
| `range` | Range |
| `hands` | Hands |
| `primary` | Primary |
| `secondary` | Secondary |
| `finger` | Finger |
| `chest` | Chest |
| `legs` | Legs |
| `feet` | Feet |
| `waist` | Waist |
| `power_source` | Power Source |
| `ammo` | Ammo |

Extend `inventoryFilterView` with `Slot string`; extend
`inventoryListPageData` with `SlotOptions`; include `slot` in `HasFilters`,
`inventoryListURL` and every pager/sort URL. `Clear filters` remains `/`.

The public copy becomes:

> Search by item name and filter by class, race, item type, slot or availability.

### 7.3 Public inventory table and detail

Change the public table column order to:

```text
Name | Type | Slots | Class | Race | Qty | Availability | Link
```

- `Slots` is immediately after `Type`, where a reader looks for equipability.
- Render visible text, never the numeric mask.
- If `SlotsKnown` is false, render `Unknown`.
- If `SlotsKnown` is true and no labels exist, render `—` plus screen-reader
  text `No slots`.
- If labels exist, render them in canonical order with a visible comma separator.

Suggested template shape:

```html
<td class="slots-cell">
  {{if .SlotsKnown}}
    {{if .Slots}}
      {{range $i, $slot := .Slots}}{{if $i}}, {{end}}<span class="slot-name">{{$slot}}</span>{{end}}
    {{else}}
      <span class="muted" aria-hidden="true">—</span><span class="sr-only">No slots</span>
    {{end}}
  {{else}}
    <span class="muted">Unknown</span>
  {{end}}
</td>
```

Keep the existing Name/Type/Class/Race/Qty/Availability cells and row actions
unchanged.

On `inventory_detail.html`, add a visible `Slots` definition-list row after
`Type`:

```html
<div><dt>Slots</dt><dd>{{.Item.SlotsText}}</dd></div>
```

Use the same `Unknown` / `—` / comma-separated rules. Do not make the detail page
depend on a tooltip.

### 7.4 Admin inventory

The officer page should use the same slot vocabulary and display rules.

- Add `Slot` to `adminFilterView`, `adminListURL`, `adminItemTypeOptions`
  (including Tradeskill), `adminSlotOptions`, and every status-tab/pager URL.
- Add a `Slots` column after `Type` in `admin_inventory.html`.
- Add `SlotsText`/`SlotsKnown` to `adminItemView`.
- Add the Slots row to `admin_inventory_detail.html`.
- Add the Slots row to `admin_inventory_form.html` when editing; on create the
  source metadata is not yet known, so the form explains that slots are derived
  after the name/EQUID is resolved.
- Add Tradeskill to the create select:

  ```html
  <option value="Tradeskill">Tradeskill (one record; quantity merged by EQUID)</option>
  ```

- Add the Slots row to the single-record `admin_remove.html` and
  `admin_restore.html` confirmations because they already repeat descriptive
  record metadata. Do not add a slot column to the bulk-removal preview; its
  Type column already shows `Tradeskill`, and slots do not affect eligibility.
- `admin_inventory_issue.html`, `admin_inventory_return.html` and
  `admin_inventory_history.html` do not need a slots row or change: those pages
  operate on quantity, recipient and movement history, not equipability.
- Update the help text near the create form:
  > Tradeskill rows are merged by EQUID. Physical stackability does not affect
  > consolidation. Slots are read from the Items metadata source.

The admin table is already wide and horizontally scrollable; the slots cell must
be allowed to grow vertically rather than force the table wider.

### 7.5 Import review

The staged-row Type column needs no new markup: it already renders the stored
`ItemType`, so `Tradeskill` appears automatically after classification changes.

Add the summary tiles described in §5.4 to `imports.js`:

```text
Tradeskill rows   <rows> rows / qty <quantity>
Tradeskills       <new> new / <merged> merged
```

Update the commit help copy in `import_detail.html` to describe both mergeable
types. The import summary should remain a set of scalar counts; do not try to
infer tradeskill counts from row names in JavaScript.

The import review does **not** need a slot column. Slots are item metadata, not
staged-file data, and adding them would require displaying metadata on every
staged row for no selection benefit.

### 7.6 CSS and word wrapping

Add a dedicated class rather than relying on `white-space: nowrap`:

```css
.slots-cell {
  min-width: 9rem;
  max-width: 18rem;
  white-space: normal;
  overflow-wrap: normal;
}

.slot-name {
  display: inline-block;
  white-space: nowrap;
}
```

Guidance:

- The target is approximately three slot names per line; `18rem` is a starting
  point, not a hard character count. Verify with `Power Source`, `Shoulders`,
  `Secondary` and a full 20-slot mask.
- `white-space: normal` allows wrapping; `.slot-name` prevents an individual
  multi-word name from splitting.
- The existing `.table-scroll` wrapper handles narrow viewports. Do not shrink
  the font below the page’s normal table size.
- No tooltip-only display. A `title` attribute may supplement, but the text must
  be visibly rendered.
- Keep the `—` / `Unknown` text accessible to screen readers; the `sr-only`
  companion text prevents an em dash from being announced as the only meaning.
- The Slots header and cells must remain readable at 200% zoom; this is a
  vertical-growth cell, not an ellipsis cell.

---

## 8. Filtering semantics

### 8.1 Item type filter

Accepted `itemType` values:

```text
(empty) or all -> no predicate
Item           -> ItemType = 'Item'
Spell          -> ItemType = 'Spell'
Tradeskill     -> ItemType = 'Tradeskill'
```

Rules:

- trim, then compare case-insensitively as the existing filters do;
- reject any other value with a field error on `itemType`;
- update the error text to `itemType must be Item, Spell, Tradeskill or all`;
- update public and admin option lists to `All types`, `Items`, `Spells`,
  `Tradeskills`;
- `Item` intentionally excludes Tradeskill and Spell, preserving the notion that
  the category is a single exact value.

### 8.2 Slot filter

Add a `Slot domain.ItemSlot` to `InventoryFilter` and
`AdminInventoryFilter`; empty means no predicate.

Accepted values are the 20 canonical values in §6.1. Empty/absent/`all` mean no
predicate. Trim and compare case-insensitively; `power source` is tolerated as
input and canonicalized to `power_source`. Reject `left ear`, `right ear`,
`left wrist`, `right wrist`, `left ring` and `right ring` because the public
vocabulary is normalized.

The SQL predicate is:

```sql
(SlotsMask & ?) <> 0
```

The argument is `domain.SlotFilterMask(filter.Slot)`:

- `ear` → `18`;
- `wrist` → `1536`;
- `finger` → `98304`;
- every other slot → its single-bit value.

Consequences:

- Ear matches a row with left ear, right ear or both.
- Wrist and Finger behave the same way.
- A row with `SlotsMask = 0` or `NULL` never matches a specific slot.
- Multiple selected slots are not in Phase 1. If added later, OR the selected
  slot masks and use one `(SlotsMask & combinedMask) <> 0` predicate; do not add
  repeated predicates for each slot unless AND semantics are explicitly wanted.
- The slot predicate combines with search, class, race, type and availability
  with `AND`.

### 8.3 Validation and URL contract

- Add `slot` to `inventoryFilterFrom` and `adminFilterFrom`.
- `NormalizeInventoryFilter` and `NormalizeAdminInventoryFilter` validate the
  value through `domain.CanonicalItemSlot`.
- Invalid values return the existing field-keyed `422` / HTML validation error.
- Add `slot` to `inventoryListURL` and `adminListURL`, preserving it on pager,
  sort and status-tab links.
- Empty slot is omitted from URLs, matching the existing item type behavior.
- `HasFilters` includes `filter.Slot != ""`; Clear filters remains `/` on public
  and `/admin/inventory` on admin.

### 8.4 Repository predicates

Public:

```go
if filter.Slot != "" {
    where = append(where, "(SlotsMask & ?) <> 0")
    args = append(args, domain.SlotFilterMask(filter.Slot))
}
```

Admin:

- add the same predicate to `adminInventoryWhere`;
- add the same predicate to `adminIssuedWhere` using `i.SlotsMask`;
- `SumActiveQuantity` already delegates to `adminInventoryWhere`, so the
  filtered on-hand total automatically follows the same definition.

The predicate must be parameterized; the slot name is never interpolated into
SQL. `SlotsMask` is selected and scanned but never used as an `ORDER BY` key.

### 8.5 Index and performance expectations

The bitwise predicate is not sargable. That is acceptable for Phase 1 because:

- the public page is capped at 100 rows;
- the admin page is capped at 200 rows;
- the existing type index can still narrow the candidate set when a type filter
  is also present;
- inventory scale is expected to be thousands to low hundreds of thousands, not
  millions of simultaneous distinct masks.

Measure a 250k-row fixture. If slot filtering breaches the accepted public
latency budget, the next step is **not** a live `items` join. Prefer either:

1. generated boolean columns per normalized slot group, or
2. a normalized `GuildBankItemSlots` membership table,

with the same decoder table as the source of truth. Neither is required for the
initial implementation.

---

## 9. Testing strategy

### 9.1 Domain and decoder unit tests

Create `internal/domain/item_slot_test.go` (or extend `item_test.go`) and
`internal/service/slot_mask_test.go`.

Required cases:

| Case | Expected |
|---|---|
| canonical value round-trip | each `ItemSlot` → label → mask → value |
| mask `0` | no labels |
| mask `1` | `Charm` |
| mask `18` | `Ear` exactly once |
| mask `1536` | `Wrist` exactly once |
| mask `98304` | `Finger` exactly once |
| mask `24576` | `Primary, Secondary` in that order |
| all bits 0–22 | all 20 normalized labels, no duplicates |
| consecutive/combined pairs | stable table order |
| unknown high bit above 22 | not displayed; preserved in the raw mask |
| invalid canonical input | rejected |
| `power source` tolerant input | canonicalized to `power_source` |

Also test that `SlotFilterMask(ear) == 18`, `SlotFilterMask(wrist) == 1536` and
`SlotFilterMask(finger) == 98304`.

### 9.2 Classification and metadata tests

Extend `internal/repository/mariadb/items_test.go`, `items_readonly_test.go`,
`internal/service/item_metadata_test.go` and `import_normalize_test.go`:

- scan a source row with `slots = "24576"` and `tradeskills = "0"` → mask
  `24576`, `Tradeskill=false`;
- scan `tradeskills = "1"` → `true`;
- blank/NULL `slots`/`tradeskills` → zero/false;
- malformed `slots` → error;
- `ClassifyItem("Spider Silk", true)` → `Tradeskill`;
- `ClassifyItem("Spell: Minor Healing", true)` → `Tradeskill` (source wins);
- `ClassifyItem("Ancient: Lcea's Lament", false)` → `Spell`;
- `ClassifyItem("Ancient Burrower", false)` → `Item`;
- missing metadata preserves the imported name, blanks class/race, sets
  `SlotsKnown=false`.

### 9.3 Import commit tests

Extend `internal/service/import_commit_test.go` with table-driven cases:

1. **Tradeskill single batch** — rows Spider Silk 100 and 200 in different
   locations → one new `Tradeskill` row quantity 300, first row’s location/dates.
2. **Tradeskill second import** — active target quantity 300 plus new 50 → 350;
   target dates and location unchanged; one `ITEM_UPDATED`.
3. **Blue Diamond** — 5 then 10 → 15.
4. **Non-stackable** — a tradeskill row whose EQUID has no stackability entry
   still merges; no stackability lookup is made.
5. **Duplicate active targets** — lowest ID wins and duplicate warning is
   emitted.
6. **Unresolved EQUID** — manual unresolved tradeskill does not merge.
7. **Overflow** — sum above `uint32` returns the selection validation error.
8. **Ordinary item unchanged** — same EQUID imported twice still creates two
   rows.
9. **Spell unchanged** — existing spell cases continue to pass.
10. **Same EQUID, different mergeable type** — keyed by `(type, EQUID)`, not
    merged across types (a defensive unit test even if production data should
    not produce it).
11. **Commit classification revalidation** — a staged `Item` row whose commit
    metadata now says `tradeskills = 1` fails with a validation error and writes
    nothing.
12. **Historical Item duplicates** — an active `Item` row for the same EQUID is
    not adopted; the import creates a new `Tradeskill` row.
13. **Duplicate Tradeskill targets** — two active `Tradeskill` rows; the lowest
    ID receives the quantity and the second row is unchanged.

Test `ImportSummary` counts for new/merged tradeskills and that
`InventoryRecordsToCreate`/`TotalRecordsToImport` use record semantics, not
quantity totals.

### 9.4 Admin service and repository tests

- Create a tradeskill with an existing active target → merge, movement, audit.
- Create a tradeskill with no target → one row.
- Resolved source `tradeskills=1` plus submitted `Item` or `Spell` → forced
  Tradeskill.
- Submitted `Tradeskill` but source says `tradeskills=0` → `422`.
- Metadata missing plus submitted Tradeskill → allowed, unresolved placeholder,
  no merge.
- Tradeskill quantity above 100,000 but within `uint32` → accepted.
- Partial return copies `SlotsMask` and `SlotsKnown`.
- `ListAdminInventory` scans `SlotsMask` from both the lot and issued union
  projections.
- Item type and slot filters compose with existing filters.
- `SumActiveQuantity` respects the slot filter.

### 9.5 Repository and migration tests

- Add `migration_0009_test.go`: start at `0008`, insert an `Item` and a `Spell`,
  apply `0009`, verify:
  - both enums accept `Tradeskill`;
  - existing type, quantity, dates, location and audit rows survive unchanged;
  - existing `SlotsMask` values are `NULL`;
  - a new row can store a mask and `0` is distinct from `NULL`;
  - the migration performs no `UPDATE`, `DELETE` or data conversion.
- Update the hash manifest and its structural assertions.
- Test public/admin slot SQL with a fixture containing left ear, right ear,
  wrist, finger, primary/secondary, zero-mask and NULL-mask rows.
- Test that the public/admin repositories contain no startup backfill or
  consolidation entry point. No backfill/consolidation test is required because
  neither operation is implemented.

### 9.6 API and HTML tests

- Public list JSON includes `slots` and `slotsKnown`.
- A `24576` item renders `["Primary","Secondary"]` and does not render the
  numeric mask as slots.
- `slot=ear` returns rows with either ear bit; `slot=finger` matches both ring
  bits.
- Invalid slot and invalid Tradeskill item type return field-keyed `422`.
- Pager and sort links preserve `slot`.
- Public list contains the Slots header and filter; detail contains the Slots
  row.
- Admin list/form contain Tradeskill and slot controls; admin union scan works.
- Import summary JSON includes the new Tradeskill fields; summary cards render.
- Accessibility assertions: visible slot text, no tooltip-only reliance, `—` has
  screen-reader text.
- Public/admin type displays and filters read the stored `ItemType`; no template
  reclassifies by name or exposes a numeric mask.

### 9.7 Manual and integration validation

Use `Docs/Samples/InventoryExport-Sample.txt` and, when available, the
provisioned `GuildBank.items` copy:

1. Run migrations on a clone and confirm existing rows/quantities are unchanged
   and legacy `SlotsMask` values are `NULL`.
2. Seed old duplicate `Item` rows for a source-flagged tradeskill, import the
   item, and confirm a new `Tradeskill` row is created while the old `Item` rows
   remain untouched.
3. Seed two active `Tradeskill` rows for one EQUID, import again, and confirm the
   lowest ID receives the quantity and the other row is unchanged.
4. Upload Spider Silk 100 and 200 → one row 300.
5. Upload Blue Diamond 5, then a second import of 10 → 15.
6. Verify the 18 / 1536 / 98304 / 24576 display vectors.
7. Verify Ear/Wrist/Finger filter results.
8. Verify a non-equippable tradeskill shows `—`, not `0`.
9. Verify a metadata-missing row shows `Unknown` slots and remains importable.
10. Verify `Item` and `Spell` counts/filters/merges are unchanged.
11. Verify the launch reset was executed before production sign-off; there is
    no backfill or consolidation command to run.
12. Run `gofmt`, `go vet`, `go test -count=1 ./...`; run the opt-in Items
    integration test if the source is available.

---

## 10. File impact analysis

### 10.1 Schema and repository

| File | Change |
|---|---|
| `internal/repository/mariadb/migrations/0009_inventory_classification.sql` | **New.** Expand the two `ItemType` enums and add nullable `SlotsMask`. |
| `internal/repository/mariadb/migration_files_test.go` | Add the file hash, version and structural assertions. |
| `internal/repository/mariadb/items.go` | Select/scan `slots` and `tradeskills`; parse them into `domain.Item`. |
| `internal/repository/mariadb/inventory.go` | Add `SlotsMask` to the public projection, scanner and slot predicate. |
| `internal/repository/mariadb/admin_inventory.go` | Add `SlotsMask` to lot/issued/union projections and scanners; add slot predicate; generalize spell target lookup/merge update; accept Tradeskill. |
| `internal/repository/mariadb/imports.go` | Add Tradeskill totals/preview; stage type already persisted; no new `ImportList` column. |
| `internal/repository/mariadb/imports_commit.go` | Generalize active merge query and quantity update; add `SlotsMask` to the shared 20-column insert. |
| `internal/repository/mariadb/item_consolidation.go` | Leave provenance-based ordinary-item consolidation unchanged. No tradeskill command or backfill file is added. |

### 10.2 Domain and service

| File | Change |
|---|---|
| `internal/domain/item.go` | `ItemTypeTradeskill`; `ItemSlot`, definitions, parsing helpers; `Item.Slots/Tradeskill`. |
| `internal/domain/inventory.go` | Filter `Slot`; record/public slot fields. |
| `internal/domain/inventory_admin.go` | Filter `Slot`; admin slot fields; Tradeskill input type. |
| `internal/domain/import.go` | Tradeskill totals/summary/commit fields; `GuildBankItem.SlotsMask/SlotsKnown`. |
| `internal/service/import_normalize.go` | Source-aware `ClassifyItem`. |
| `internal/service/import_upload.go` | Resolve metadata before classification; use source flag for staging. |
| `internal/service/item_metadata.go` | Carry/validate slots and tradeskill metadata. |
| `internal/service/slot_mask.go` | **New.** Pure slot label decoder. |
| `internal/service/import_commit.go` | Revalidate staged type against commit metadata; aggregate both mergeable types by `(ItemType, EQUID)`; new counts/audit; slot fields when inserting. |
| `internal/service/import_service.go` | Tradeskill totals and summary composition. |
| `internal/service/inventory.go` | Slot/item type validation and public mapping. |
| `internal/service/admin_inventory.go` | Tradeskill create/merge, caps, authoritative classification, slot fields. |
| `internal/service/admin_movement.go` | Copy slot fields on partial-return lot creation. |

### 10.3 API and web

| File | Change |
|---|---|
| `internal/api/inventory.go` | `slot` query, validation, JSON `slots`/`slotsKnown`, options, URLs, Tradeskill option. |
| `internal/api/admin_inventory.go` | Admin `slot` query and response fields. |
| `internal/api/admin_pages.go` | Admin slot/type options, filter view, URL, item view. |
| `internal/api/admin_pages_handlers.go` | Parse Tradeskill from the create form. |
| `internal/api/admin_json.go` | Accept/return Tradeskill and slot fields. |
| `internal/api/imports.go` | Add Tradeskill summary and commit response fields. |
| `internal/api/views.go` | New filter/view fields and `SlotOptions`. |
| `internal/web/templates/inventory_list.html` | Slot filter and Slots column. |
| `internal/web/templates/inventory_detail.html` | Slots row. |
| `internal/web/templates/admin_inventory.html` | Slot filter/column; Tradeskill option via view model. |
| `internal/web/templates/admin_inventory_detail.html` | Slots row. |
| `internal/web/templates/admin_inventory_form.html` | Tradeskill option, help text, edit Slots row. |
| `internal/web/templates/admin_remove.html`, `admin_restore.html` | Slots row using the shared `adminItemView`. |
| `internal/web/templates/admin_bulk_remove.html` | No slot column; existing Type column shows Tradeskill automatically. |
| `internal/web/templates/import_detail.html` | Updated merge/help copy. |
| `internal/web/static/imports.js` | Tradeskill summary cards. |
| `internal/web/static/app.css` | `.slots-cell` / `.slot-name` wrapping and width. |

### 10.4 Tests and documentation

Expected test files:

- `internal/domain/item_test.go` / new `item_slot_test.go`;
- `internal/service/slot_mask_test.go`;
- `internal/service/import_normalize_test.go`, `import_commit_test.go`,
  `item_metadata_test.go`, `inventory_test.go`, `admin_inventory_test.go`,
  `admin_lifecycle_test.go`, `admin_issuance_return_test.go`;
- `internal/repository/mariadb/items_test.go`, `items_readonly_test.go`,
  `inventory_test.go`, `admin_inventory_test.go`, import tests,
  `migration_0009_test.go`, `migration_files_test.go`;
- `internal/api/inventory_test.go`, `admin_*_test.go`, `imports_test.go`,
  `admin_json_test.go`;
- `internal/web/inventory_ui_test.go` and any import-page template tests.

Documentation follow-ups when implementing:

- `Docs/DatabaseDesign.md` — enum and `SlotsMask`.
- `Docs/PublicInventoryAPI.md` — `slot`, `slots`, `slotsKnown`, Tradeskill type.
- `Design.md` — D-06 extension and item-type/slot decision record.
- `Docs/ProjectStatus.md` / `README.md` — delivered-state text after validation.
- This plan — replace the planning status with the implementation record, not
  before.

### 10.5 Files that should not change

To keep the change reviewable:

- `internal/repository/sqlite/*` — no SQLite schema or setting is involved.
- Authentication, roles, sessions, CSRF and route guards.
- The import parser’s field/quantity rules.
- The request workflow’s identity snapshot and status machine.
- The existing ordinary-item provenance consolidation semantics.
- Configuration, command-line flags and startup `Initialize` ordering; no
  tradeskill consolidation command or classification backfill is added.
- Any external `items` writer or collector procedure.
- No new dependency in `go.mod` / `go.sum`.

---

## 11. Scope review

### 11.1 Required for the requested outcome

| Scope item | Required? | Notes |
|---|---|---|
| MariaDB migration adding Tradeskill and `SlotsMask` | Yes | One forward-only schema migration. |
| Source `tradeskills`/`slots` reading | Yes | Same `items` table and read-only repository. |
| Source-aware classification | Yes | Import upload, import commit revalidation and manual create. |
| Tradeskill spell-style merge | Yes | New imports and manual create; exact target rule in §5.3. |
| Duplicate-target warning | Yes | Non-fatal warning; duplicates are not auto-removed. |
| Slot decoder and normalized table | Yes | Shared by display and filter. |
| Public list/detail slot UI | Yes | Member-visible inventory. |
| Public item-type Tradeskill | Yes | Filter and display. |
| Admin list/detail/form/manual-slot UI and Tradeskill | Yes | Officer workflow; otherwise feedback is only half-addressed. |
| Admin remove/restore slot row | Yes | These single-record confirmations reuse the same view model. |
| Import summary/commit copy and counts | Yes | Prevent totals from lying about a new mergeable type. |
| Public JSON `slots`/`slotsKnown` | Yes | Keeps HTML and API views consistent. |
| Slot filter in admin issued/All union | Yes | The shared admin filter must not silently omit a tab. |
| Historical classification/slot backfill | **No** | Owner decision: production inventory reset; no cleanup project. |
| One-time tradeskill consolidation command | **No** | Owner decision: existing dev/test duplicates are acceptable. |

### 11.2 Page coverage

This is the complete page review. “No change” means the page was checked and
does not need a type or slot control.

| Page | Item type | Slot display/filter | Action |
|---|---|---|---|
| Public inventory list `/` | Tradeskill option and badge | Slots column and Slot filter | **Change** |
| Public inventory detail `/inventory/{id}` | Stored type | Slots row | **Change** |
| Public inventory API | Stored type in JSON | `slots` / `slotsKnown` | **Change** |
| Public request form `/request/new` | Not shown today | Not relevant to quantity/identity | No change |
| Public “My requests” list/detail | Request snapshot has name/quantity only | Not applicable | No change |
| Admin inventory list `/admin/inventory` | Tradeskill option and badge | Slots column and Slot filter; issued/All union predicate | **Change** |
| Admin inventory detail | Stored type | Slots row | **Change** |
| Admin inventory create/edit form | Tradeskill option; authoritative outcome explained | Read-only Slots row on edit; create explains resolution | **Change** |
| Admin single-record remove/restore | Stored type already shown | Slots row for confirmation completeness | **Change** |
| Admin bulk-remove preview | Stored type already shown | No slot column; slots do not affect eligibility | No change |
| Admin issue / return | Quantity, recipient and location only | Not relevant to the operation | No change |
| Admin movement history | Movement type, not item type | Not relevant to movement history | No change |
| Admin requests list/detail | Request snapshots | Not applicable | No change |
| Admin audit | Event type, not item type | Not applicable | No change |
| Import list / import detail | Tradeskill type and counts | Slots deliberately not shown (not staged data) | **Change** for type/counts only |
| Admin JSON inventory API | Tradeskill type | `slots` / `slotsKnown` plus slot filter | **Change** |

If a later requirement asks for slots on issue, return, request or movement
pages, that is a separate additive change. It is not needed to satisfy the
approved Phase 1 direction.

### 11.3 Explicit non-goals for Phase 1

- Per-location tradeskill inventory. The approved analogue is spell
  consolidation, which is cross-location.
- Changing ordinary item merge rules.
- Showing left/right ear, wrist or ring separately.
- Multiple-slot filter selection (one Slot select).
- Slot sorting or grouping.
- A live `items` join in inventory reads.
- New audit event types; reuse `ITEM_CREATED`/`ITEM_UPDATED`/`ITEM_REMOVED`.
- Historical data cleanup: no classification backfill, no slot backfill, no
  bulk conversion, no consolidation migration and no owner-run consolidation
  command.
- Reclassifying or merging existing `Item` rows during an import.
- Reworking the request/issue policy for tradeskills; they remain normal lots.
- Slots on issue, return, movement-history, request or bulk-removal pages.

### 11.4 Import behavior changes at a glance

| Input | Before | After |
|---|---|---|
| Ordinary item, repeated import | New row(s), no merge | Unchanged |
| Spell, repeated import | Merge by EQUID | Unchanged |
| Tradeskill, first import | Stored as Item, no merge | One Tradeskill row with summed quantity |
| Tradeskill, later import | New Item row(s) | Quantity added to the lowest active Tradeskill row |
| Tradeskill named `Spell: …` | Spell based on name | Tradeskill because the source flag wins |
| Tradeskill with `slots=0` | Item with no slot data | Tradeskill with `SlotsKnown=true`, displayed `—` |
| Missing metadata | Item/Spell fallback | Unchanged fallback; slots unknown, staged type retained |
| Historical `Item` rows for the same EQUID | New Item row(s) | A new Tradeskill row is created; old Item rows remain untouched |
| Two active Tradeskill rows | Not possible before this feature | Lowest ID receives the quantity; duplicates remain and are warned about |
| Pre-deploy staged batch | Old Item/Spell type | Commit revalidation rejects a now-mismatched category; re-upload |

### 11.5 Migration and operational impact

- No SQLite migration.
- One MariaDB schema migration; the `GuildBankItems` enum alteration may require
  a table operation. Take a backup and validate on a clone.
- The migration performs no data backfill and does not read the external `items`
  table. Existing rows keep their type and NULL slot mask.
- No startup repair, dry-run command, bulk conversion or tradeskill
  consolidation command is deployed.
- **Launch gate:** the production inventory reset must be completed and verified
  before launch. After reset, all active inventory rows are created by the new
  write paths and therefore carry a current type and slot mask.
- An older binary cannot serve `Tradeskill` rows. Rollback is forward-fix only.
- No production grant changes are implied beyond the existing read-only `items`
  access.

---

## 12. Risks and edge cases

| Risk / edge case | Impact | Mitigation |
|---|---|---|
| Source flag and staged type disagree in an old batch | A pre-deploy batch could commit under the wrong category | Commit revalidation rejects the mismatch; discard/re-upload pre-deploy batches. |
| Historical duplicate tradeskill rows | “One row” is false until reset, but old data is explicitly out of scope | New imports use the lowest active `Tradeskill`; warn and leave duplicates untouched. |
| Historical `Item` rows for a source-flagged tradeskill | A new `Tradeskill` row coexists with old `Item` rows | Accepted until the production reset; never reclassify or adopt old rows during import. |
| Quantity sum exceeds `uint32` | Merge cannot be represented | Reject the selection with a validation error; do not truncate. |
| Production inventory reset not executed before launch | Legacy `Item` duplicates and NULL slot masks remain visible | Treat reset as a launch gate; §14 makes it a condition of GO. Do not substitute an unapproved backfill. |
| Enum alteration rebuilds the table | Lock/downtime on a large inventory | Clone-test, backup, maintenance window, code+migration deploy together. |
| `SlotsMask` remains NULL on legacy rows | UI shows Unknown and slot filters do not match them | Accepted pre-reset state; no backfill. Verify the launch reset. |
| `items` changes after import | Snapshot becomes stale | Same accepted limitation as class/race; no historical refresh in this feature. |
| Multiple active tradeskill rows before reset | New imports update only the lowest ID | Non-fatal duplicate warning; do not auto-remove. Reset supplies a clean baseline. |
| Bitwise filter cannot use an index | Full/partial scan on large inventory | Measure 250k; add generated columns/membership table only if the gate fails. |
| Unknown slot bits | Hidden values could confuse | Preserve mask, ignore unknown bits for UI, optional warning. |
| `65535` mistaken for ALL | Wrong slots displayed | Use the slot decoder/table; explicitly forbid `decodeMask`. |
| `SlotsMask = 0` mistaken for missing | UI prints 0 or hides a valid answer | Use nullable column + `SlotsKnown`; render `—` for known zero. |
| A tradeskill has a spell-like name | Wrong category under old rule | Source flag takes precedence. |
| Missing metadata for a tradeskill | Cannot know it is a tradeskill | Name fallback only; it remains Item/Spell until metadata is available. |
| Admin selects Tradeskill for a non-tradeskill source row | False category and unexpected merges | Reject with `422` when metadata is present. |
| Admin selects Item for a source-flagged tradeskill | Would violate the one-record rule | Server forces Tradeskill / reports the derived category. |
| Tradeskill appears in two locations | One record cannot show both | Follow spell precedent: survivor/first-row location; document clearly. |
| User expects left/right slot detail | Normalization hides it | Approved Phase 1 rule; raw mask retains the detail for a future view. |
| Long 20-slot value makes a tall row | Table readability | Allow wrapping, max width, no ellipsis, no tooltip dependency. |
| Slot filter with `NULL` | No match, which is correct | Use `(SlotsMask & ?) <> 0`; NULL is not true. |
| Old binary reads Tradeskill | Scan validation fails | Forward-only deployment; do not roll back after migration. |
| New code writes `SlotsMask` but an old inserter omits it | Old rows get NULL, not a wrong zero | Column nullable; this is the desired compatible behavior during rollout. |

### 12.1 Specific edge-case decisions

- **Same EQUID appears in two locations in one upload:** one Tradeskill record,
  quantity summed, location from the first selected staged row. This is the
  spell rule and should be stated in the import help and release notes.
- **Same EQUID appears in a spell row and a tradeskill row:** they are separate
  keys; an ordinary import of real source data should not produce this, but the
  code must not silently combine them.
- **Pre-existing `Item` duplicates share the EQUID:** they are not targets and
  are not reclassified. The new import creates or updates a `Tradeskill` row;
  both categories remain visible until the reset.
- **Two active `Tradeskill` rows share the EQUID:** the lowest ID is updated,
  the other remains, and a duplicate-target warning is returned. No cleanup pass
  runs.
- **The source classification changes between upload and commit:** the commit
  fails validation and the batch must be re-uploaded; no partial write occurs.
- **The production reset has not happened yet:** existing rows may show
  `Unknown` slots and may remain `Item`. This is accepted and must be recorded in
  release notes; it is not fixed by a hidden migration.
- **A row is already issued (`DeletedFg = 1`):** it is not an active merge
  target; a later import creates a new active record.
- **A row is removed administratively (`DeletedFg = 1`, no recipient):** also
  not a target; no restoration is implied by an import.
- **A tradeskill has quantity 0:** impossible under `ck_gbi_quantity`; import
  parser already enforces positive counts.
- **An item has `slots = NULL` but metadata is present:** store `SlotsKnown=true`
  with mask `0` only if the source column was actually read; if the row is
  missing entirely, keep `SlotsKnown=false`.
- **A slot bit above 22 is present:** preserve it in the mask but do not render
  it; if warning parity is added, include the high-bit data in `ImportWarning`.
- **A slot value is `65535`:** decode normally as bits 0–15; it is not `ALL`.
- **A filter is combined with class/race:** all predicates are `AND`; a
  tradeskill with `ALL` races still matches a race filter through the existing
  `RaceString = 'ALL'` branch.
- **Pagination:** every URL builder must carry `slot`; otherwise page 2 silently
  clears the filter.
- **Admin `All` tab:** the issued and lot halves must both expose `SlotsMask`;
  otherwise the shared scanner reads the wrong column.
- **Bulk removal:** slots do not affect the removal eligibility rules.

---

## 13. Recommended delivery sequence

1. **Schema and metadata foundation**
   - add `ItemTypeTradeskill`, `ItemSlot` table and helpers;
   - add `0009_inventory_classification.sql`;
   - extend `domain.Item`, `items.go` and `ItemMetadata`.
2. **Slot read path**
   - add `SlotsMask/SlotsKnown` to projections and scanners;
   - add decoder;
   - add public/admin API fields;
   - add public/admin UI column, filter and detail rows;
   - wire the filter and URL preservation.
3. **Tradeskill write path**
   - source-aware classification in upload and commit revalidation;
   - generalized merge target/quantity methods;
   - commit plan, summary, API and import UI counts;
   - admin create/merge and form option.
4. **Validation and documentation**
   - unit/API/HTML tests, 250k filter measurement, Compose smoke test;
   - update `DatabaseDesign`, `PublicInventoryAPI`, `Design`, `ProjectStatus`,
     `README` only after the implementation is validated.
5. **Launch reset gate**
   - execute the planned production inventory reset;
   - verify the active inventory is empty or was recreated through the new
     write paths;
   - deploy code and migration together;
   - confirm no backfill or consolidation command is run.

There is no historical-repair step. Steps 1–3 are the feature; step 4 proves it;
step 5 is the operational boundary that makes the accepted pre-reset state
irrelevant.

---

## 14. Go / No-Go recommendation

### Recommendation: **GO**

The design is a good fit for the existing architecture:

- it reuses the one item-metadata read path;
- it reuses the proven spell merge semantics instead of inventing a second
  consolidation engine;
- it requires no historical cleanup, backfill or consolidation command;
- it keeps inventory reads inside the guild store by snapshotting the mask;
- it adds no external integration, no background job and no new dependency;
- the UI change is a normal server-rendered column/filter, with no JavaScript
  framework requirement;
- the slot normalization rules are small, table-driven and exhaustively
  testable.

### Conditions of the Go decision

1. **Production reset gate.** The owner must confirm the planned inventory reset
   is executed and verified before launch. Without it, legacy `Item` duplicates
   and `Unknown` slots remain visible; this plan deliberately does not remediate
   them.
2. **Migration rehearsal.** Confirm enum alteration behavior on the target
   MariaDB version with real row counts; take a backup.
3. **Scope confirmation.** The plan includes the public and officer/admin
   inventory pages, the single-record admin confirmations and the JSON APIs
   listed in §11.2. Delivering only one view would leave some feedback
   unresolved.
4. **Performance gate.** Measure the bitwise slot filter on the 250k-row fixture.
   If it fails, do not fall back to a live `items` join; use the documented
   generated-column or membership-table escalation.
5. **Source-data confirmation.** The owner confirms `items.tradeskills` is
   reliable enough to be authoritative. A source flag is the approved
   precedence, not a best-effort hint.

### No-Go triggers

The feature should not be implemented as described if any of these are true:

- the production inventory reset will not happen and the owner is not willing to
  accept legacy `Item` duplicates and `Unknown` slots indefinitely;
- the owner requires historical duplicate cleanup as part of this release; that
  is a separate project and this plan deliberately excludes it;
- an in-place `GuildBankItems` enum change is unacceptable and a staged
  table-rebuild deployment cannot be scheduled;
- slot filtering must meet a strict latency target that the measured bitwise
  scan cannot meet and no Phase 2 index work is funded;
- the `items` source values are not actually reliable enough to be
  authoritative for tradeskill classification (for example, widespread
  inconsistent `tradeskills` data). In that case the category should wait for a
  data-quality decision rather than encode unreliable values.

---

## 15. Acceptance criteria

The implementation is complete only when all of the following are true:

### Classification

- `ImportList.ItemType` and `GuildBankItems.ItemType` accept `Item`, `Spell` and
  `Tradeskill`.
- The precedence is applied in this order everywhere:
  `tradeskills = 1` → `Tradeskill`; otherwise the existing name rule → `Spell`;
  otherwise → `Item`.
- An import of a source row with `tradeskills = 1` stores `Tradeskill`
  regardless of its display-name prefix.
- Import commit revalidates the staged type against current metadata and refuses
  a mismatch without writing.
- Manual create forces a source-flagged tradeskill to `Tradeskill` and returns
  `422` for a submitted `Tradeskill` against a resolved non-tradeskill source.
- An ordinary item remains one row per staged line and is never merged.
- A spell still merges by EQUID exactly as before.
- A tradeskill with no active `Tradeskill` row creates one record with the
  selected quantity sum, even if old `Item` rows share the EQUID.
- A later tradeskill import adds quantity to the lowest active `Tradeskill` row;
  other duplicate rows remain and produce a warning.
- A non-stackable tradeskill still merges; no stackability lookup is involved.
- Manual create can choose Tradeskill and merges into the lowest active row.
- `ImportSummary`, `CommitResult`, audit payloads, API responses and import UI
  counts include Tradeskill totals without changing existing fields.
- Filters, detail pages and reporting use the stored `ItemType`; none
  reclassifies by name.
- No migration or runtime process reclassifies an existing row.

### Slots

- Every public/admin inventory row exposes whether slots are known.
- `0` displays as no slots, `NULL` displays as Unknown, and a populated mask
  displays normalized visible names.
- `18` displays `Ear` once; `1536` displays `Wrist` once; `98304` displays
  `Finger` once; `24576` displays `Primary, Secondary`.
- The canonical visible names are exactly: Charm, Ear, Head, Face, Neck,
  Shoulders, Arms, Back, Wrist, Range, Hands, Primary, Secondary, Finger, Chest,
  Legs, Feet, Waist, Power Source, Ammo.
- No numeric bitmask is displayed as the slot value.
- Public and admin lists show a visible Slots column; public/admin details and
  the single-record remove/restore confirmations show a visible Slots row.
- The slot filter accepts exactly the 20 canonical values and rejects others.
- Ear/Wrist/Finger filters match either source bit.
- Slot filters survive pagination, sorting and admin status tabs.
- The admin union (Issued/All) applies the same slot predicate.
- Slot text wraps to approximately three names per line without a tooltip-only
  presentation.

### Data and operations

- Migration `0009_inventory_classification.sql` applies cleanly to a clone of
  the current schema.
- The migration performs no data backfill and leaves existing rows, quantities,
  dates, locations and audit history unchanged; legacy `SlotsMask` is `NULL`.
- No startup backfill, consolidation migration, bulk conversion or
  `-consolidate-tradeskills` command exists.
- The production inventory reset is executed and verified before launch.
- After reset, rows created through import and manual create carry current
  `ItemType` and `SlotsMask` values; later tradeskill imports merge into the
  lowest active `Tradeskill` row.
- `gofmt`, `go vet`, `go test -count=1 ./...` and the relevant integration test
  pass.

### Documentation

- `Docs/PublicInventoryAPI.md` documents the new `slot` parameter and the
  additive `slots`/`slotsKnown` fields.
- `Docs/DatabaseDesign.md` records the enum and `SlotsMask`.
- `Design.md` records the approved D-06 extension and slot normalization.
- `README.md` and `Docs/ProjectStatus.md` move the feature from planned to
  implemented only after the live validation is complete.

---

## 16. Revision completion report

### 16.1 What changed from the previous plan

- Added the explicit `Tradeskill` precedence and a commit-time revalidation so
  import, manual creation, filtering, display and reporting cannot disagree.
- Replaced the historical-data remediation proposal with the owner-approved
  production-reset boundary.
- Removed the startup classification/slot backfill, the one-time consolidation
  migration, the bulk conversion path and the `-consolidate-tradeskills`
  command from the design, file impact, tests, delivery sequence, risks,
  acceptance criteria and Go conditions.
- Added the exact future-import target rule and the duplicate-row scenarios.
- Re-reviewed `SlotsMask` persistence against live joins, text storage,
  membership tables and on-demand lookup; persistence remains recommended.
- Added an explicit page-coverage matrix, including request, issue, return,
  movement-history, audit, bulk-removal and import pages.
- Made slot display and filtering consistent with the approved canonical names
  and bitmask semantics.

### 16.2 How tradeskill consolidation is handled

Tradeskills use the spell model unchanged: selected rows are aggregated by
`(ItemType, EQUID)`, the lowest active `Tradeskill` `GuildBankItemID` is the
target, and later imports add quantity to it. Location, lifecycle dates,
stackability and old `Item` rows are irrelevant to target selection. Multiple
active `Tradeskill` targets produce a non-fatal warning and are never
auto-removed.

### 16.3 How historical tradeskill data is handled

It is not remediated. The production inventory is reset before launch. The
migration does not reclassify, backfill, merge or delete existing rows. Future
imports behave correctly when old duplicate `Item` rows exist: they create or
update a `Tradeskill` record and leave the old rows untouched. Existing
development/test duplicates and `NULL` slot masks are accepted.

### 16.4 Is `SlotsMask` persistence still recommended?

**Yes.** It keeps inventory self-contained, avoids cross-store availability and
query coupling, supports direct slot filtering and costs one nullable integer per
row. The accepted trade-off is snapshot staleness, which already applies to
class/race metadata. The alternatives (live join, decoded text, membership table
or detail-only lookup) are worse for this phase.

### 16.5 Final recommendation

**GO**, conditional on the production reset gate, migration rehearsal, confirmed
public/admin scope and the 250k-row slot-filter performance measurement. There
is no historical cleanup prerequisite and no owner-run consolidation command.


## 17. Implementation status (2026-11-29)

The plan was implemented as written. No historical classification, slot
backfill, consolidation migration, startup repair, bulk conversion or
`-consolidate-tradeskills` command was added. The production inventory reset
remains the launch boundary for legacy rows.

### 17.1 Delivered as planned

- MariaDB `0009_inventory_classification.sql` expands both `ItemType` enums to
  `Item`, `Spell`, `Tradeskill` and adds nullable `GuildBankItems.SlotsMask`.
  It performs no `UPDATE`, `DELETE` or data conversion.
- The read-only `items` mapping selects and parses `slots` and `tradeskills`;
  `domain.Item` carries `Slots` and `Tradeskill`; `ItemMetadata` carries
  `SlotsMask`, `SlotsKnown` and `Tradeskill`.
- Classification precedence is source `tradeskills=1` → `Tradeskill`, otherwise
  the existing `Spell`/`Song`/`Ancient` name rule → `Spell`, otherwise `Item`.
  Upload resolves metadata before staging the type; commit revalidates the
  staged type and refuses a changed classification without writing.
- Import commit and manual create generalize the spell rule to
  `(ItemType, EQUID)`, aggregate both mergeable types, choose the lowest active
  target of the same type, warn on duplicates and never alter ordinary `Item`
  rows. The quantity update keeps `GuildBankItemID`, `DeletedFg=0` and
  `ItemType=?` predicates and writes only quantity/audit attribution.
- Import totals, merge preview, summary, commit result, audit payloads and the
  import UI include Tradeskill counts while existing fields remain unchanged.
- The canonical 20-value slot table in `domain` drives decoding, validation,
  display and normalized filter masks. `NULL` displays `Unknown`, known zero
  displays `—`, and ear/wrist/finger collapse their paired source bits.
- Public and admin lists, details, create/edit help and single-record
  remove/restore confirmations display slots. Public/admin item type and slot
  filters, paging/sort/status URLs and the admin issued/All union apply the
  same parameterized predicates.
- Public and admin JSON expose additive `slots`/`slotsKnown`; the raw mask is
  not exposed or rendered.

### 17.2 Delivered extensions and deltas

| Item | Delivered behaviour | Reason |
|---|---|---|
| `ClassifyItem` signature | Kept a variadic optional source flag so name-only callers still compile; all write paths pass the source flag. | Preserves existing test/caller compatibility without weakening the source precedence. |
| Migration test | `migration_0009_test.go` pins the three `ALTER TABLE` operations and rejects data/DML, `AFTER`, `DROP`, triggers, procedures and functions. | The suite has no live MariaDB fixture; the structural gate mirrors the existing migration-manifest discipline. |
| Merge target naming | `ActiveMergeTargets` / `FindActiveMergeTargets` / `AddMergeQuantity` replace spell-specific transaction methods. | Makes the type part of the merge contract and prevents cross-type updates. |
| Slot helper | A known zero returns a non-nil empty label slice from `SlotViewOf`. | Lets HTML/JSON distinguish “no slots” from “not captured” without exposing the mask. |

### 17.3 Validation

- `gofmt -l internal` reports nothing.
- `go build ./...` and `go vet ./...` pass.
- `go test ./... -count=1` passes for the implementation packages.
- Tests cover the canonical slot vectors (`0`, `1`, `18`, `1536`, `98304`,
  `24576`, all 20 names, high-bit tolerance), source classification precedence,
  metadata slot/tradeskill propagation, import aggregation/merge/duplicate/
  historical-Item/revalidation cases, admin forced and rejected Tradeskill
  creation, public/admin slot predicates and URL rendering, public JSON
  `slots`/`slotsKnown`, and the schema-only migration contract.
- Live MariaDB migration rehearsal and the 250k-row slot-filter measurement
  remain operational gates; they require the deployment database and are not
  executable in the unit-test environment.

### 17.4 Not delivered (unchanged non-goals)

- Historical classification or slot backfill, consolidation migration, startup
  repair, batch conversion or an owner-run consolidation command.
- Reclassifying, soft-deleting or adopting existing `Item` rows during import.
- A live `items` join in inventory reads, slot sorting/grouping, multiple-slot
  selection, left/right slot detail, or slots on issue/return/movement/request/
  bulk-removal pages.
- Production reset execution and the 250k-row performance sign-off; both are
  launch gates owned by the operator.

