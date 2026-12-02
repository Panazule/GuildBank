# Production Reset - Clearing Activity Data Before Launch

Operator runbook for resetting the GuildBank guild store to an empty, launch-ready
state. Written for a non-developer administrator working on an Unraid server with a
MariaDB container and a GuildBank container. It assumes no prior SQLite experience.

**This document has not been executed against your server.** Every command below is
written to be copy-pasted exactly once, in order. Nothing here changes application
code or database structure - it only removes rows.

---

## 0. Read this first

### 0.1 What this procedure achieves

It empties the six tables that record *guild activity* - inventory lots, import
batches and their rows, inventory movements, inventory requests, and the Discord
notification queue - and it signs everybody out of the web UI. The result is a
launch-ready system that still knows who its members are, what the guild is called,
how it talks to Discord and OpenDKP, and which item ids exist in the game.

It is not a reinstall. No container is recreated, no schema object is dropped, no
migration is re-run, and no configuration is edited.

### 0.2 The two databases, and which one each phase touches

| Store | Where it physically lives | What it holds | Reset in |
|---|---|---|---|
| SQLite | file `guildbank.db` inside the GuildBank container's `/config` volume, which on the Unraid host is `/mnt/user/appdata/guildbank/guildbank.db` | accounts, sessions, all settings (guild name, windows, MariaDB mirror, Discord, OpenDKP), character links, OpenDKP roster cache | Phase D |
| MariaDB | database `GuildBank` inside the `mariadb` container | inventory, imports, movements, requests, notifications, audit trail, item catalogue (`items`) | Phase C |

Neither phase touches the other database. Both must be done, because a reset
MariaDB with stale sessions and stale settings would be confusing, and a reset
SQLite with live inventory would leave nothing to log in to.

### 0.3 Exactly what is deleted and what is preserved

MariaDB, database `GuildBank`:

| Table | Action | Why |
|---|---|---|
| `DiscordNotification` | **DELETE all rows** | Queue and history. A surviving `Pending` row would send a Discord DM about a request that no longer exists. It has no foreign key, so it is cleared first. |
| `InventoryRequest` | **DELETE all rows** | Request history. |
| `InventoryMovement` | **DELETE all rows** | Movement / ledger history. |
| `GuildBankItems` | **DELETE all rows** | Inventory lots. |
| `ImportList` | **DELETE all rows** | Import rows. |
| `ImportBatch` | **DELETE all rows** | Import batches. |
| `Audit` | **PRESERVE** (default) | Append-only audit trail. See 0.4. |
| `items` | **PRESERVE** | 144,712-row item catalogue. Read-only reference data, provisioned out-of-band from the EQItemList export; the app never writes to it and this procedure never touches it. |
| `schema_migrations` | **PRESERVE** | Migration bookkeeping. Editing it breaks the next upgrade. |

SQLite, `guildbank.db`:

| Table | Action | Why |
|---|---|---|
| `Sessions` | **DELETE all rows** | Signs everybody out. The only activity data in this file. |
| `Users` | **PRESERVE** | Accounts, password hashes, roles, approval state. |
| `Settings` | **PRESERVE** | Guild name, windows, MariaDB mirror, Discord credentials, OpenDKP config. |
| `UserCharacters` | **PRESERVE** | Character links. |
| `OpenDkpRoster`, `OpenDkpRosterSync` | **PRESERVE** | OpenDKP cache and diagnostics. Rebuildable, but there is no reason to lose it. |
| `PRAGMA user_version` | **PRESERVE** | The schema version (`7`). Owned by the migration runner. |

### 0.4 The one decision you must make before starting: the Audit table

The `Audit` table records who changed what. It is append-only by design.

* **Option A - preserve it (default, recommended).** The supplied
  `Scripts/reset_mariadb.sql` does not mention `Audit`. Old audit rows will refer to
  inventory records that no longer exist. That is normal for a history table and is
  how an audit trail is supposed to behave. Because Audit is preserved, the script
  also deliberately does **not** restart id counters - see Appendix A.
* **Option B - purge it.** Only with explicit owner sign-off. It requires uncommenting
  two lines at the bottom of `Scripts/reset_mariadb.sql`; Appendix A describes the
  consequences (id reuse, and how to avoid it).

If nobody has approved Option B in writing, do nothing: the default is Option A.

### 0.5 Time, impact and what you need before you begin

| Item | Value |
|---|---|
| Active downtime | 30-60 minutes |
| Who is affected | Everyone. All officers and administrators are signed out in Phase D. |
| Prerequisite | Nobody is importing, editing inventory, or approving requests |
| Credential needed | The MariaDB **root** password (not the GuildBank application password) |
| Access needed | The Unraid web terminal, and File Explorer on a Windows PC for two file copies. `sqlite3` is already on Unraid at `/usr/bin/sqlite3` - nothing to install. |
| Irreversible? | No. Phase A takes a verified backup first, and Phase H restores it. |

**WARNING - the single most important rule in this document:** Phase A must finish
with a backup that has been *verified*, not merely created. An unverified backup is
indistinguishable from no backup. Do not proceed to Phase C or D until Phase A shows
`DUMP OK`.

---

## 1. Which terminal to use, and how commands are written

Every command in this document is meant to be typed or pasted into **one place**:
the Unraid web terminal. It runs on the server itself, as `root`, and it is the only
place where `docker`, the appdata paths, the backup folder and Unraid's own `sqlite3`
all exist together.

| Terminal | Use it for | How to open it |
|---|---|---|
| **Unraid web terminal** (primary) | Every command in Phases A-H. It runs the MariaDB SQL through `docker exec`, and the SQLite phases through the `sqlite3` binary that Unraid itself ships at `/usr/bin/sqlite3`. | Unraid web UI → **Main** tab → the `>_` icon at the top right of the page. |
| **MariaDB container shell** | Nothing in this procedure. You never need to open it; MariaDB commands are passed to the container with `docker exec`. | Not used. (`docker exec -it mariadb bash` works, but is for troubleshooting only.) |
| **Windows PowerShell** | Optional HTTP health checks from your PC, marked `[PowerShell]`. | Start menu → PowerShell. |
| **Windows File Explorer** | Copying the two `.sql` files to the server. | `\\<SERVER>\appdata\guildbank\` or the Unraid **Shares** tab. |

Conventions used below:

* `<ANGLE_BRACKETS>` are placeholders you replace. Everything else is literal.
* `#` starts a comment; do not paste comment lines into the terminal if you are
  pasting block by block - they are harmless, but they add noise.
* Run every phase in the **same** Unraid terminal window, so shell variables such as
  `STAMP` survive between steps. If you close the terminal, re-enter the variable as
  shown where it is used.
* The MariaDB container is called `mariadb` and the GuildBank container is called
  `guildbank` throughout. Step 2.1 confirms this on your server; if your names differ,
  substitute them everywhere.
* The SQLite phases use Unraid's own `sqlite3`, at `/usr/bin/sqlite3`. Nothing is
  installed and no helper container is started: `sqlite3` runs on the host against the
  same file the GuildBank container sees as `/config/guildbank.db`, which on the host is
  `/mnt/user/appdata/guildbank/guildbank.db`.

---

## 2. Preparation (do this before Phase A)

Nothing here changes data. It discovers the facts this runbook depends on, and puts
the two SQL files where the reset commands can read them.

### 2.1 Confirm your container names

**Terminal:** Unraid web terminal. **Database:** neither.

```bash
docker ps --format 'table {{.Names}}\t{{.Image}}\t{{.Status}}'
```

* **Success looks like:** a table listing `guildbank` and `mariadb` (or similar)
  with a status of `Up ...`. The GuildBank image is
  `ghcr.io/panazule/guildbank:<tag>`; note the tag, because Phase H may need it.
* **Failure looks like:** `Cannot connect to the Docker daemon` (Docker is not
  running) or only one of the two containers listed. If a container is missing, start
  it from the Unraid **Docker** tab and re-run.
* **If the names differ:** write them down. Every later command uses `mariadb` and
  `guildbank`; replace those two words consistently. Do not rename containers.

### 2.2 Confirm the appdata path and record its ownership

**Terminal:** Unraid web terminal. **Database:** SQLite file system location.

```bash
ls -ln /mnt/user/appdata/guildbank; stat -c 'owner uid:gid = %u:%g' /mnt/user/appdata/guildbank
```

* **Success looks like:** `guildbank.db` (and possibly `guildbank.db-wal`,
  `guildbank.db-shm`) listed, plus one line `owner uid:gid = 99:100` or
  `owner uid:gid = 10001:10001`.
* **Write the uid:gid down.** The SQLite commands in Phases B, D and E run as `root` in
  the Unraid web terminal, so they can leave a root-owned `-wal`/`-shm` file beside the
  database. The recorded numbers are what you restore ownership to afterwards. Keep them
  in the record sheet in 3.1.
* **Failure looks like:** `No such file or directory`. The container has never
  started, or its `/config` maps somewhere else - check the container's **Path**
  setting in the Unraid Docker tab before continuing.

### 2.3 Put the two SQL files on the server

**Terminal:** Windows File Explorer for the copy; Unraid web terminal to create the
folder. **Database:** neither.

Create the folder (Unraid web terminal):

```bash
mkdir -p /mnt/user/appdata/guildbank/reset
```

Copy the files (Windows File Explorer): open `\\<SERVER>\appdata\guildbank\reset\` and
copy these two files from the repository into it:

* `Scripts/reset_mariadb.sql`
* `Scripts/reset_sqlite.sql`

Verify (Unraid web terminal):

```bash
ls -l /mnt/user/appdata/guildbank/reset
```

* **Success looks like:** both files listed, each a few kilobytes, owned by your
  normal share user.
* **Failure looks like:** an empty folder, or `Permission denied` when copying over
  SMB. Fix the share permissions, or paste the file contents with `nano`:
  `nano /mnt/user/appdata/guildbank/reset/reset_mariadb.sql` (paste, then
  `Ctrl+O`, `Enter`, `Ctrl+X`).

**Normalise the line endings.** The files come from a Windows PC, so they may carry
CRLF endings. Both scripts are written to tolerate that, but normalising removes a
whole class of confusing output (and the `sed` anchors in 5.2 and 5.3 then behave
predictably):

```bash
sed -i 's/\r$//' /mnt/user/appdata/guildbank/reset/reset_mariadb.sql /mnt/user/appdata/guildbank/reset/reset_sqlite.sql
grep -c $'\r' /mnt/user/appdata/guildbank/reset/reset_mariadb.sql /mnt/user/appdata/guildbank/reset/reset_sqlite.sql
```

* **Success looks like:** `0` beside each file name - no carriage returns left.
  Running this again on an already-clean file changes nothing.

### 2.4 Create the MariaDB credentials file inside the container

The MariaDB client asks for a password interactively, and an interactive prompt would
swallow the SQL file you are trying to pipe into it. Instead the password goes into a
temporary option file **inside the container**, which is deleted again in Phase F.

**Terminal:** Unraid web terminal. **Database:** MariaDB.

```bash
docker exec -i mariadb sh -c 'cat > /tmp/reset.cnf' <<'CNF'
[client]
user=root
password=REPLACE_WITH_YOUR_MARIADB_ROOT_PASSWORD
CNF
```

Replace `REPLACE_WITH_YOUR_MARIADB_ROOT_PASSWORD` with the real password **before**
running the block. The password now exists only in the MariaDB container's `/tmp`; it
is not written to any share and disappears when that container is recreated.

Test it:

```bash
docker exec mariadb mariadb --defaults-extra-file=/tmp/reset.cnf -t -e "SELECT CURRENT_USER() AS user, VERSION() AS version;"
```

* **Success looks like:** a small table, for example
  `root@localhost | 11.4.5-MariaDB-log`.
* **Failure looks like:** `ERROR 1045 (28000): Access denied for user
  'root'@'localhost'` - the password is wrong; re-run 2.4. `ERROR 2002 (HY000): Can't
  connect to local server` - the MariaDB container is not running.
* **If `root` is not permitted to log in from inside the container**, use the account
  that owns the database instead. It needs the privileges listed in Appendix C.3:
  `SELECT, DELETE, UPDATE` on the six tables being emptied and `SELECT` on the rest.

---

## 3. Phase A - Backup

**Database:** both. **Terminal:** Unraid web terminal throughout.

You are creating three things: a copy of the SQLite folder, a dump of the MariaDB
guild store, and a written record of every row count. All three are needed for
Phase H.

**WARNING - destructive work starts after this phase.** Do not continue to Phase C
until 3.5 prints `DUMP OK`, `CONFIG COPY OK` and a non-zero size for both artifacts.

### 3.1 Record sheet (fill this in as you go)

| Item | Value | Where it comes from |
|---|---|---|
| MariaDB container name | | 2.1 |
| GuildBank container name | | 2.1 |
| GuildBank image tag | | 2.1 |
| appdata owner uid:gid | | 2.2 |
| Backup stamp (`STAMP`) | | 3.2 |
| `ImportBatch` rows before | | 4.1 |
| `ImportList` rows before | | 4.1 |
| `GuildBankItems` rows before | | 4.1 |
| `InventoryMovement` rows before | | 4.1 |
| `InventoryRequest` rows before | | 4.1 |
| `DiscordNotification` rows before | | 4.1 |
| `Audit` rows before | | 4.1 |
| `items` rows before | | 4.2 |
| `schema_migrations` max version | | 4.2 |
| SQLite `user_version` | | 4.3 |
| SQLite `Users` rows | | 4.3 |
| SQLite `Settings` rows | | 4.3 |
| SQLite `Sessions` rows before | | 4.3 |

### 3.2 Stop the GuildBank container and set the backup stamp

**Database:** not touched (the app is stopped). **Terminal:** Unraid web terminal.

```bash
docker stop guildbank; STAMP=$(date +%F-%H%M); echo "STAMP=$STAMP"
```

**Write the printed `STAMP=` value into the record sheet.** Every later command uses
`"$STAMP"`; if you open a new terminal, re-enter it first, for example
`STAMP=2026-12-01-1430`.

* **Success looks like:** `guildbank` printed once, then `STAMP=2026-12-01-1430`
  (your date and time).
* **Failure looks like:** `Error response from daemon: No such container: guildbank`
  - wrong name; use the name from 2.1. `permission denied` - you are not in the
  Unraid web terminal (the one that opens as `root`).
* **Why the app must be stopped:** SQLite runs in WAL mode. A copy taken while the
  app is writing can miss the newest pages and restore to a corrupt state.
  `docker stop` makes the app checkpoint and close the database cleanly.

### 3.3 Copy the SQLite folder

**Database:** SQLite (file-level copy). **Terminal:** Unraid web terminal.

```bash
mkdir -p /mnt/user/backups/guildbank
cp -a /mnt/user/appdata/guildbank "/mnt/user/backups/guildbank/config-$STAMP"
ls -l "/mnt/user/backups/guildbank/config-$STAMP"
```

* **Success looks like:** a listing containing `guildbank.db`, `reset/`, and no error.
  The copy is a complete snapshot of accounts, settings, character links and sessions.
* **Failure looks like:** `cp: cannot stat ... No such file or directory` (wrong
  appdata path - see 2.2) or `No space left on device` (free space on the array;
  the folder is small, so this usually means the backup share is full).

**WARNING:** this folder contains the Discord client secret, the MariaDB password
copy and every password hash. It must never be placed on a web-served share or
committed to git.

### 3.4 Dump the MariaDB guild store

**Database:** MariaDB. **Terminal:** Unraid web terminal.

```bash
docker exec mariadb mariadb-dump \
  --defaults-extra-file=/tmp/reset.cnf \
  --single-transaction --quick --routines --triggers --events \
  --default-character-set=utf8mb4 \
  --ignore-table=GuildBank.items \
  GuildBank | gzip > "/mnt/user/backups/guildbank/db-$STAMP.sql.gz"
```

What this does: takes a consistent InnoDB snapshot without locking the tables, writes
it as plain SQL, compresses it. `--ignore-table` keeps `items` out of the dump: it is
144,712 rows / 218 MB of reference data, this procedure never modifies it, and
including it would make the restore slow and would re-insert a table the reset is
supposed to leave alone.

* **Success looks like:** the command returns to the prompt with no output. The file
  appears in the next step.
* **Failure looks like:** `ERROR 1045 ... Access denied` (credentials file, 2.4),
  `ERROR 2002 ... Can't connect` (MariaDB not running), or
  `mysqldump: Couldn't find table: "GuildBank.items"` - this last one means your
  MariaDB client is older than 11.x and rejects `--ignore-table` for a table that
  does not exist. Check with `docker exec mariadb mariadb --defaults-extra-file=/tmp/reset.cnf -e "SHOW TABLES FROM GuildBank;"` and remove the offending
  `--ignore-table` line only.

### 3.5 Verify the backups

**Database:** neither (read-only checks). **Terminal:** Unraid web terminal.

```bash
ls -lh /mnt/user/backups/guildbank/
gzip -t "/mnt/user/backups/guildbank/db-$STAMP.sql.gz" && echo "DUMP OK"
gzip -dc "/mnt/user/backups/guildbank/db-$STAMP.sql.gz" | grep -c 'INSERT INTO `items`' || true
```

* **Success looks like:** the dump is listed with a non-zero size (typically a few
  megabytes), then `DUMP OK`, then `0` - the zero proves the item catalogue is not in
  the dump and cannot be damaged by a restore.
* **Failure looks like:** `gzip: ... unexpected end of file` (the dump was truncated,
  usually a full disk) or a size of `0`. **Stop.** Delete the bad file, fix the cause,
  and re-run 3.4. Do not continue with an unverified dump.
* Additional check for the SQLite copy:

```bash
ls -l "/mnt/user/backups/guildbank/config-$STAMP/guildbank.db" && echo "CONFIG COPY OK"
```

---

## 4. Phase B - Verification before reset (read-only)

**Database:** MariaDB first, then SQLite. **Terminal:** Unraid web terminal.

Phase B writes nothing. It records the "before" numbers for the record sheet and
proves that the tables you are about to empty are exactly the tables you expect.

**WARNING - if any check in Phase B fails, stop.** A missing table, a `NULL` count or
an unexpected extra table means this database is not in the state this runbook was
written for. Investigate before deleting anything.

### 4.1 MariaDB - record current row counts

**Database:** MariaDB (`GuildBank`). **Terminal:** Unraid web terminal.

```bash
docker exec mariadb mariadb --defaults-extra-file=/tmp/reset.cnf -t GuildBank -e "
SELECT 'ImportBatch' AS tbl, COUNT(*) AS rows_now FROM ImportBatch
UNION ALL SELECT 'ImportList', COUNT(*) FROM ImportList
UNION ALL SELECT 'GuildBankItems', COUNT(*) FROM GuildBankItems
UNION ALL SELECT 'InventoryMovement', COUNT(*) FROM InventoryMovement
UNION ALL SELECT 'InventoryRequest', COUNT(*) FROM InventoryRequest
UNION ALL SELECT 'DiscordNotification', COUNT(*) FROM DiscordNotification
UNION ALL SELECT 'Audit', COUNT(*) FROM Audit
UNION ALL SELECT 'schema_migrations', COUNT(*) FROM schema_migrations;"
```

**Copy every number into the record sheet (3.1).** These are the values Phase E
compares against. `schema_migrations` gets one row per applied migration, so a
database created by this build shows `10` (migrations `0001`-`0010`) - it is a version
count, not an activity count.

Expected output (your numbers will differ - an empty pre-launch test instance shows
zeros):

```
+---------------------+----------+
| tbl                 | rows_now |
+---------------------+----------+
| ImportBatch         |        3 |
| ImportList          |       41 |
| GuildBankItems      |       12 |
| InventoryMovement   |       27 |
| InventoryRequest    |        2 |
| DiscordNotification |        5 |
| Audit               |      118 |
| schema_migrations   |       10 |
+---------------------+----------+
```

* **Success looks like:** eight rows, all numbers, no `NULL`.
* **Failure looks like:** `ERROR 1146 (42S02): Table 'GuildBank.ImportBatch' doesn't
  exist` - the migrations have not run, so this is a fresh database and there is
  nothing to reset. Skip Phase C and go to Phase F. `ERROR 1146` for `Audit` or
  `schema_migrations` only - **stop**, the database is in an unexpected state.
* `DiscordNotification` may be absent on an older schema (it arrives in
  `0010_discord_notification`); if only that one line errors, drop it and note it.

### 4.2 MariaDB - confirm the item catalogue and schema version

**Database:** MariaDB (`GuildBank`). **Terminal:** Unraid web terminal.

```bash
docker exec mariadb mariadb --defaults-extra-file=/tmp/reset.cnf -t GuildBank -e "
SELECT COUNT(*) AS items_rows FROM items;
SELECT Version AS latest_migration, AppliedAt FROM schema_migrations ORDER BY Version DESC LIMIT 3;"
```

* **Success looks like:** `items_rows` in the region of 144,000, and the newest
  migration printed as `0010_discord_notification` (or newer). Record both.
* **Failure looks like:** `ERROR 1146 ... Table 'GuildBank.items' doesn't exist` - the
  item catalogue was never loaded into this database. This does not block the reset
  (nothing below touches `items`), but the site will show no item names after launch.
  See Appendix C.4 for how to load it. `items_rows` of `0` is the same problem.
  `ERROR 1136` or a column error on `schema_migrations` - **stop**, the table has been
  altered.

### 4.3 SQLite - record `user_version`, accounts and settings

**Database:** SQLite (`/mnt/user/appdata/guildbank/guildbank.db`). **Terminal:** Unraid
web terminal, using the host's own `sqlite3`.

```bash
sqlite3 /mnt/user/appdata/guildbank/guildbank.db "PRAGMA user_version; SELECT 'Users', COUNT(*) FROM Users; SELECT 'Settings', COUNT(*) FROM Settings; SELECT 'Sessions', COUNT(*) FROM Sessions;"
```

* **Success looks like:** four lines, e.g. `7`, `Users|3`, `Settings|1`,
  `Sessions|4`. Record all four.
* **Failure looks like:** `-sh: sqlite3: command not found` - use the full path,
  `/usr/bin/sqlite3`, in every SQLite command in this runbook (Unraid ships it there;
  nothing needs installing). `Error: unable to open database file` - wrong appdata path
  or wrong permissions (re-check 2.2). `no such table: Users` - **stop**; the SQLite
  file has never been migrated and the GuildBank container has never completed
  startup on this volume.
* `PRAGMA user_version` must be `7`. A value higher than the app's own version means
  the file was written by a newer build; the app will refuse to start. A lower value
  simply means the app migrates forward on start, which is harmless.
* **Note:** this reads `guildbank.db` directly on the array - no container is started and
  nothing is downloaded. It only reads, so it is safe while the app is still running;
  the app is stopped later, in Phase A, so that the file copy there is consistent.

### 4.4 Confirm the reset script is on the server and the switch is off

**Database:** neither. **Terminal:** Unraid web terminal.

```bash
grep -n "SET @confirm" /mnt/user/appdata/guildbank/reset/reset_mariadb.sql
grep -c "WHERE @confirm = 'YES'" /mnt/user/appdata/guildbank/reset/reset_mariadb.sql
grep -n "^DELETE FROM Sessions;" /mnt/user/appdata/guildbank/reset/reset_sqlite.sql
```

* **Success looks like:** `SET @confirm := 'NO';` shown with its line number, a count
  of `7` (every destructive statement is gated), and the `DELETE FROM Sessions;` line
  found in the SQLite script.
* **Failure looks like:** `No such file or directory` (2.3 not done) or a count other
  than `7`. Do not edit the file to make the count match - re-copy it from the
  repository.

---

## 5. Phase C - MariaDB reset (the destructive step)

**Database:** MariaDB (`GuildBank`). **Terminal:** Unraid web terminal.

This is the first phase that deletes anything. Read the whole phase before you start
it; the switch that arms the script is flipped in 5.2 and it stays armed until you
flip it back in 5.3.

**WARNING - what is about to be deleted, permanently:**

* 100% of inventory lots (`GuildBankItems`), including issued and returned history.
* 100% of the movement ledger (`InventoryMovement`).
* 100% of member requests (`InventoryRequest`).
* 100% of the Discord notification queue and history (`DiscordNotification`).
* 100% of imports, both committed and staged (`ImportList`, `ImportBatch`).

**WARNING - what is preserved and must stay preserved:** the `Audit` trail, the
`items` catalogue and `schema_migrations`. The script's own result tables prove this
at the end of step 5.2. If `Audit` or `items` shows a *lower* number than your record
sheet, stop and go to Phase H.

### 5.1 Confirm the application is still stopped

**Database:** MariaDB. **Terminal:** Unraid web terminal.

```bash
docker ps --format '{{.Names}}' | grep -x guildbank && echo "STOPPED-CONFIRMED-FAILED" || echo "app is stopped - safe to continue"
```

* **Success looks like:** `app is stopped - safe to continue`.
* **Failure looks like:** `guildbank` echoed back and then
  `STOPPED-CONFIRMED-FAILED`. The app is running and could write to these tables
  while they are being emptied. Run `docker stop guildbank` and repeat. **Do not
  skip this check** - it is the difference between a clean reset and orphaned rows.

### 5.2 Arm the switch and run the reset

**Database:** MariaDB (`GuildBank`). **Terminal:** Unraid web terminal.

Step 1 - change the single safety line in the copy on the server from `'NO'` to
`'YES'`:

```bash
sed -i "s/^SET @confirm := 'NO';/SET @confirm := 'YES';/" /mnt/user/appdata/guildbank/reset/reset_mariadb.sql
grep -n "SET @confirm" /mnt/user/appdata/guildbank/reset/reset_mariadb.sql
```

* **Success looks like:** one line, `60:SET @confirm := 'YES';` (your line number may
  differ). If it still prints `'NO'`, the line is not byte-identical to the shipped
  one - see the next bullet.
* **If the `sed` changes nothing and the grep still shows `'NO'`:** the file has
  CRLF line endings (it was saved by a Windows editor) or extra spaces. Normalise the
  endings with `sed -i 's/\r$//' /mnt/user/appdata/guildbank/reset/reset_mariadb.sql`,
  then re-run the two commands above. If it still fails, edit the line by hand with
  `nano`.

Step 2 - run the reset. The SQL file stays on the Unraid server; the shell streams it
into the MariaDB client inside the container, so nothing has to be copied into
`/tmp`:

```bash
docker exec -i mariadb mariadb --defaults-extra-file=/tmp/reset.cnf --table GuildBank < /mnt/user/appdata/guildbank/reset/reset_mariadb.sql
```

Expected output, in this order:

1. The confirmation table - the first thing that proves the switch is armed:

```
+---------------------+------------------------------------------------------+
| confirmation_switch | effect                                               |
+---------------------+------------------------------------------------------+
| YES                 | DELETING - the six activity tables will be emptied   |
+---------------------+------------------------------------------------------+
```

2. `RESULT 1` - every one of the six activity tables at `0`:

```
+---------------------+----------+
| Label               | RowCount |
+---------------------+----------+
| ImportBatch         |        0 |
| ImportList          |        0 |
| GuildBankItems      |        0 |
| InventoryMovement   |        0 |
| InventoryRequest    |        0 |
| DiscordNotification |        0 |
+---------------------+----------+
```

3. `RESULT 2` - the preserved tables, unchanged:

```
+-------------------------------+----------+
| Label                         | RowCount |
+-------------------------------+----------+
| Audit (preserved)             |      118 |
| schema_migrations (preserved) |       10 |
+-------------------------------+----------+
```

4. `RESULT 3` - the item catalogue, unchanged and non-zero:

```
+-------------------+----------+
| Label             | RowCount |
+-------------------+----------+
| items (preserved) |   144712 |
+-------------------+----------+
```

* **Success looks like:** all four tables printed, six zeros in `RESULT 1`, and
  `Audit`, `schema_migrations` and `items` matching the numbers you wrote in the
  record sheet at 4.1 and 4.2. The whole reset is one transaction, so it either
  commits completely or not at all; there is no half-reset state to reason about.
* **Failure looks like:** `ERROR 1146 (42S02): Table 'GuildBank.DiscordNotification'
  doesn't exist` - this schema predates migration `0010`. That is the one table a
  slightly older database may lack; clear the `DiscordNotification` lines (see 4.1)
  and run the script again. `ERROR 1451 (23000): Cannot delete or update a parent
  row` - the request/movement cycle was not broken, which the supplied script does;
  it means the file was edited locally, so re-copy it from the repository.
  `ERROR 1045 ... Access denied` - the credentials file, back to 2.4. A `RowCount`
  still above `0` with no error - the transaction did not commit; run the script
  once more, and if it recurs, stop and restore with Phase H.
* **Nothing printed at all:** the file reached the client as one unterminated
  statement - usually a carriage return inside a quoted string, or a copy that was
  truncated by SMB. Normalise the line endings (2.3) or re-copy the file from the
  repository, then run it again.

### 5.3 Disarm the switch

**Database:** MariaDB (`GuildBank`). **Terminal:** Unraid web terminal.

```bash
sed -i "s/^SET @confirm := 'YES';/SET @confirm := 'NO';/" /mnt/user/appdata/guildbank/reset/reset_mariadb.sql
grep -n "SET @confirm" /mnt/user/appdata/guildbank/reset/reset_mariadb.sql
```

* **Success looks like:** `60:SET @confirm := 'NO';`. The file is back in its shipped
  state - an armed script left lying around is how a database gets emptied twice.
* **Failure looks like:** it still prints `'YES'`. Re-run the `sed`; if the line has
  extra spaces, edit it by hand with
  `nano /mnt/user/appdata/guildbank/reset/reset_mariadb.sql` and save with `Ctrl+O`,
  `Enter`, `Ctrl+X`.

---

## 6. Phase D - SQLite reset (signs everybody out)

**Database:** SQLite (`/mnt/user/appdata/guildbank/guildbank.db`). **Terminal:** Unraid
web terminal, using the host's own `sqlite3`.

SQLite has no `sqlite3` binary inside the GuildBank image, but Unraid itself ships one at
`/usr/bin/sqlite3`. This phase therefore runs on the host, against the same file the
container mounts at `/config/guildbank.db`, and executes `Scripts/reset_sqlite.sql`
directly. Nothing is installed, and no extra container is created or left behind.

**WARNING - this deletes every signed-in session.** Every administrator, officer and
member is signed out and must sign in again. Accounts, password hashes, roles,
approval state, the guild name, the Discord credentials and the OpenDKP configuration
are **not** touched. After this phase you will need your own administrator password
to sign back in - confirm you have it (or a password manager entry) before you run
the command.

### 6.1 Confirm the app is still stopped

**Database:** SQLite. **Terminal:** Unraid web terminal.

```bash
docker ps --format '{{.Names}}' | grep -x guildbank && echo "STOPPED-CONFIRMED-FAILED" || echo "app is stopped - safe to continue"
```

* **Success looks like:** `app is stopped - safe to continue`.
* **Failure looks like:** `STOPPED-CONFIRMED-FAILED`. SQLite allows only one writer;
  a running app can leave the `-wal` file ahead of the database and undo or corrupt
  this edit. Run `docker stop guildbank` and repeat.

### 6.2 Run the SQLite reset

**Database:** SQLite (`/mnt/user/appdata/guildbank/guildbank.db`). **Terminal:** Unraid
web terminal.

Replace `99:100` with the `uid:gid` you recorded in 2.2 (for example `10001:10001`).
The numbers appear twice: once for the run, once to restore ownership afterwards.

```bash
OWNER=99:100
sqlite3 /mnt/user/appdata/guildbank/guildbank.db ".read /mnt/user/appdata/guildbank/reset/reset_sqlite.sql"
chown "$OWNER" /mnt/user/appdata/guildbank/guildbank.db*
ls -ln /mnt/user/appdata/guildbank
```

Expected output, in this order:

```
==================================================
 GuildBank SQLite reset - sessions only
 Target: /config/guildbank.db
 The GuildBank container MUST be stopped.
==================================================

--- Sessions remaining (expect 0) ---
0

--- Preserved: accounts, settings, character links ---
Users|3
Settings|1
UserCharacters|2
OpenDkpRoster|0
OpenDkpRosterSync|1

--- Schema version (must be unchanged; expect 7) ---
7

--- Integrity check (expect: ok) ---
ok

SQLite reset finished.
```

* **Success looks like:** `sessions_remaining` is `0`, the `Users` and `Settings`
  counts equal what you recorded at 4.3, `user_version` is still `7`, and
  `integrity_check` prints `ok`. The final `ls -ln` shows `guildbank.db` owned by the
  uid:gid from 2.2, not by `0:0`.
* The script prints `Target: /config/guildbank.db`. That is the container's view of the
  file; on the host it is the `/mnt/user/appdata/guildbank/guildbank.db` you passed on
  the command line. The two are the same file.
* **Failure looks like:** `no such table: Sessions` - **stop**; this SQLite file was
  never migrated (it is not the production file). `Error: unable to open database
  file` - the path in the command is wrong, or the file is not readable; re-check 2.2.
  `Error: cannot open /mnt/user/appdata/guildbank/reset/reset_sqlite.sql` - the `.read`
  path is wrong (2.3 not done, or the file name differs). `sqlite3: command not found` -
  use `/usr/bin/sqlite3` (see 4.3). `database is locked` - the GuildBank container is
  still running (6.1). `Error: stepping, database disk image is malformed` - the file
  was already damaged; restore the copy from Phase H instead of continuing.
  Anything other than `ok` from `integrity_check` is a **stop**: restore from
  Phase H and treat the live database as suspect.
* **The `chown` reports `No such file or directory`:** harmless. It means the `-wal`
  and `-shm` files are already gone (they are removed on a clean checkpoint). Verify
  the database file's owner in the `ls -ln` output instead.
* **Why `.read` and not `< file`:** the SQLite script uses dot-commands
  (`.bail on`, `.print`); `.read` executes them exactly as an interactive session
  would, including the `.bail on` guard that stops at the first error.

---

## 7. Phase E - Verification

**Database:** MariaDB, then SQLite. **Terminal:** Unraid web terminal.

Phase E is independent of the two scripts: it queries the databases directly with
statements of its own, so a mistake inside a script cannot hide behind a script's own
"success" output. Nothing here writes anything.

**WARNING - do not start the application until every check in 7.1 and 7.2 passes.**
A missing preserved table or a non-zero activity count must be dealt with now, while
the app is still stopped and the backups are cold.

### 7.1 MariaDB - recount everything

**Database:** MariaDB (`GuildBank`). **Terminal:** Unraid web terminal.

```bash
docker exec mariadb mariadb --defaults-extra-file=/tmp/reset.cnf -t GuildBank -e "
SELECT 'ImportBatch' AS tbl, COUNT(*) AS rows_now FROM ImportBatch
UNION ALL SELECT 'ImportList', COUNT(*) FROM ImportList
UNION ALL SELECT 'GuildBankItems', COUNT(*) FROM GuildBankItems
UNION ALL SELECT 'InventoryMovement', COUNT(*) FROM InventoryMovement
UNION ALL SELECT 'InventoryRequest', COUNT(*) FROM InventoryRequest
UNION ALL SELECT 'DiscordNotification', COUNT(*) FROM DiscordNotification
UNION ALL SELECT 'Audit', COUNT(*) FROM Audit
UNION ALL SELECT 'schema_migrations', COUNT(*) FROM schema_migrations
UNION ALL SELECT 'items', COUNT(*) FROM items;"
```

Then confirm the id counters are still at their high-water mark (this is expected, see
Appendix A - a counter of `1` here would mean old audit rows can collide with new
records):

```bash
docker exec mariadb mariadb --defaults-extra-file=/tmp/reset.cnf -t -e "
SELECT TABLE_NAME, AUTO_INCREMENT FROM information_schema.TABLES
 WHERE TABLE_SCHEMA = 'GuildBank'
   AND TABLE_NAME IN ('ImportBatch','ImportList','GuildBankItems','InventoryMovement','InventoryRequest','DiscordNotification','Audit')
 ORDER BY TABLE_NAME;"
```

* **Success looks like:** the nine-row count table with `0` for the six activity
  tables, and `Audit`, `schema_migrations`, `items` unchanged from the record sheet.
  In the second query, `AUTO_INCREMENT` is `NULL` for an empty table whose counter was
  never advanced and a number **at or above** the "before" row count for the rest -
  never `1` for a table that previously held rows.
* **Failure looks like:** any activity table above `0` - re-run Phase C and check its
  output. `Audit` or `items` lower than the record sheet - restore with Phase H now;
  the reset was not the only change made to this database. `ERROR 1146` on `items` -
  the catalogue is absent (it was absent before the reset too): see Appendix C.4.
  `ERROR 1146` on `Audit` - **stop** and restore from Phase H.

### 7.2 SQLite - recount accounts and check the file

**Database:** SQLite (`/mnt/user/appdata/guildbank/guildbank.db`). **Terminal:** Unraid
web terminal, using the host's own `sqlite3`.

```bash
sqlite3 /mnt/user/appdata/guildbank/guildbank.db "SELECT 'Sessions', COUNT(*) FROM Sessions UNION ALL SELECT 'Users', COUNT(*) FROM Users UNION ALL SELECT 'Settings', COUNT(*) FROM Settings UNION ALL SELECT 'UserCharacters', COUNT(*) FROM UserCharacters;
PRAGMA user_version;
PRAGMA integrity_check;
PRAGMA foreign_key_check;"
```

* **Success looks like:** `Sessions|0`, `Users`, `Settings` and `UserCharacters`
  matching the record sheet, then `7`, then `ok`, then **no output at all** from
  `PRAGMA foreign_key_check` (no rows means no violations).
* **Failure looks like:** `Sessions` above `0` (Phase D did not run against this
  file), a `Users` count lower than the record sheet (wrong database - stop and check
  the path in the command), anything but `ok` from `integrity_check`, or anything printed
  by `foreign_key_check`. In every one of those cases restore with Phase H.
* **Note:** this is the same `sqlite3` you used in 4.3 and 6.2, run against the file on
  the array. Nothing is downloaded and it returns in well under a second.

### 7.3 Tick off the record sheet

Before Phase F, every line of the record sheet (3.1) must be filled in, and these
must all be true:

| Check | Must be |
|---|---|
| Six activity tables, MariaDB | `0` |
| `Audit` rows, MariaDB | equal to "before" |
| `items` rows, MariaDB | equal to "before", non-zero |
| `schema_migrations` rows, MariaDB | equal to "before" |
| SQLite `Sessions` | `0` |
| SQLite `Users`, `Settings`, `UserCharacters` | equal to "before" |
| SQLite `user_version` | `7` |
| SQLite `integrity_check` | `ok` |
| Backup artifacts | `db-$STAMP.sql.gz` and `config-$STAMP/` both present |

Leave the record sheet where you can find it again. It is the reference for the next
reset, and the proof of what this one did.

---

## 8. Phase F - Start the application

**Database:** both (the app opens them). **Terminal:** Unraid web terminal.

### 8.1 Remove the temporary credentials file

**Database:** MariaDB (file inside the container, not the database). **Terminal:**
Unraid web terminal.

```bash
docker exec mariadb sh -c 'rm -f /tmp/reset.cnf; ls -l /tmp/reset.cnf 2>&1 | tail -1'
```

* **Success looks like:** `ls: /tmp/reset.cnf: No such file or directory`.
* **Failure looks like:** the file is still listed. Re-run the `rm`. Do not leave the
  root password sitting in the container's `/tmp`.
* **If you need the credentials file again** (for Phase H, or a second reset),
  re-create it exactly as in 2.4 - the password is never stored anywhere else.

### 8.2 Start the container

**Database:** both. **Terminal:** Unraid web terminal.

```bash
docker start guildbank
sleep 15
docker logs --tail 30 guildbank
```

Expected log lines (JSON or text, depending on `GUILDBANK_LOG_FORMAT`), in this
order:

```
... msg="sqlite schema ready"      user_version=7 path=/config/guildbank.db
... msg="guild store schema ready" schema_version=0010_discord_notification
... msg="application starting"     addr=:8080 sqlite_path=/config/guildbank.db guild_store=<user>@<host>:3306/GuildBank
```

* **Success looks like:** those three lines, `user_version=7`, `schema_version`
  showing the same migration you recorded at 4.2, and no `level=ERROR` line after
  them. The app runs its migrations on start; because the database is already at the
  newest version, nothing is applied and the process serves immediately.
* **Failure looks like:** `level=ERROR msg="guild store supervisor failed; shutting
  down"` with an `error` - the guild store rejected the connection or a migration.
  Read the reason: `Access denied` means the application's MariaDB account is wrong
  (this is the app's own account from its environment, **not** the root account used
  in Phase C); `Unknown database` means the database name changed. The container
  exits non-zero in this case; nothing has been damaged - the reset already
  committed. `msg="data directory /config is not writable"` - the `chown` in 6.2 used
  the wrong uid:gid; fix ownership and start again.
* **Note:** the notification worker logs `notification startup recovery reset sending
  rows` only when the queue held rows in `Sending`. After this reset the queue is
  empty (`DiscordNotification` = 0), so **that line should not appear at all**. If it
  does, the reset did not empty the queue - re-check 7.1.

### 8.3 Confirm readiness

**Database:** both (via HTTP). **Terminal:** Unraid web terminal, or Windows
PowerShell.

```bash
curl -s http://localhost:8080/healthz; echo
curl -s http://localhost:8080/readyz; echo
```

`[PowerShell]` from your PC instead (replace `<SERVER>`):

```powershell
Invoke-RestMethod http://<SERVER>:8080/healthz
Invoke-RestMethod http://<SERVER>:8080/readyz
```

* **Success looks like:** `healthz` returns
  `{"status":"ok","version":"<tag>","uptime_seconds":12}` and `readyz` returns:

```json
{
  "status": "ready",
  "version": "<tag>",
  "checks": [
    { "name": "sqlite",  "status": "ok" },
    { "name": "setup",   "status": "ok" },
    { "name": "mariadb", "status": "ok" }
  ]
}
```

  `setup` must be `ok` (it is `pending` only when no administrator exists, which would
  mean the wrong SQLite file is mounted).
* **Failure looks like:** `connection refused` - the container is not running
  (`docker ps`, then `docker logs guildbank`); the port in the URL is not the
  container's mapped port. `{"status":"not_ready"}` with `mariadb` = `initializing` -
  give it a few seconds and retry; it means the supervisor is still connecting.
  `mariadb` = `error` with a reason - the guild store is unreachable from the
  container; check the container's MariaDB host settings. `mariadb` =
  `not_configured` - the guild store settings are missing from the SQLite file, so the
  wrong `guildbank.db` is mounted: **stop** and restore with Phase H. `setup` = `pending` -
  **stop**: `/config/guildbank.db` is not the file this procedure reset.

---

## 9. Phase G - Smoke test

**Database:** both (through the web UI). **Terminal:** a web browser.

You are checking two things at once: that all activity data is gone, and that nothing
else went with it. Work down the table in order. Sign in as your administrator
account first; if you cannot sign in, the SQLite reset in Phase D touched more than
`Sessions` - go to Phase H.

| # | Where | Expect |
|---|---|---|
| 1 | `http://<SERVER>:8080/login` | Sign-in page renders. Use "Sign in with password" (or go straight to `/login/password`) and sign in with your administrator password. |
| 2 | `/admin` | The officer home page loads with no error banner. |
| 3 | `/admin/inventory` | **"No items" / empty table.** No lots, no totals, no "issued" rows. |
| 4 | `/admin/imports` | **No batches listed.** The history that used to show committed imports is empty. |
| 5 | `/admin/requests` | **Empty queue.** No pending, approved or denied requests. |
| 6 | `/` (public inventory) | Empty public listing. No item cards. |
| 7 | `/admin/audit` | **Rows still present** (unless you chose Option B in 0.4). This proves the audit trail survived. |
| 8 | `/admin/settings` | Guild name, availability windows, MariaDB settings, Discord configuration and OpenDKP configuration all exactly as they were before. |
| 9 | `/admin/users` | Every account still listed, with the same roles and approval states. |
| 10 | `/admin/inventory/new` | Type the **full** name of a known item (e.g. `Rusty Short Sword`) into the item-name box, then click out of the field: the EQUID box fills in and a lookup message appears. **Do not submit the form** - it would create a lot. If nothing is found, see Appendix C.4. |
| 11 | `/admin/opendkp/characters` | The cached roster (if you had one) is still there; "Refresh" works. |
| 12 | `/my/requests` | Empty request list for your own account. |

* **Success looks like:** items 3-6 and 12 are empty, items 7-11 look exactly as they
  did before the reset, and nothing reports a 500 error.
* **Failure looks like:** **Activity data still visible** (items 3-6) - Phase C did not
  commit; go back to 7.1. **Audit rows gone** (item 7) - you ran Option B or the
  script was edited; if that was not approved, restore with Phase H. **Accounts
  missing** (item 9) - stop and restore with Phase H; the SQLite reset removed more
  than sessions. **No item match** (item 10) - the name lookups are exact, so check the
  spelling first; if the catalogue really is empty it was empty before the reset too -
  see Appendix C.4. **Settings blank** (item 8) - the settings row was lost; restore
  with Phase H.
* **Do not** re-import an old EQdkp export to "fill" the empty inventory during the
  smoke test. The point of the reset is to start from nothing; a test import now
  becomes data you have to clear again.
* When the smoke test passes, tell your officers that everyone was signed out in
  Phase D and needs to sign in once.

---

## 10. Phase H - Rollback (undo the whole procedure)

**Database:** both. **Terminal:** Unraid web terminal.

Use this if Phase E or G found a problem, or if the owner changes their mind. It
restores the exact backup taken in Phase A, so the site returns to the state it was
in immediately before the reset.

**WARNING - a rollback discards everything written since the backup.** Because the
application was stopped from Phase A until Phase F, "everything since" is normally
nothing. If the site has been live and collecting real data for a while, a rollback
destroys that data. In that case, do not roll back - fix forward or take a fresh
backup first.

### 10.1 Stop the application

**Database:** both (the app must not be open). **Terminal:** Unraid web terminal.

```bash
docker stop guildbank
docker ps --format '{{.Names}}' | grep -x guildbank && echo "STILL RUNNING" || echo "app is stopped - safe to restore"
```

* **Success looks like:** `app is stopped - safe to restore`.
* **Failure looks like:** `STILL RUNNING`. Restoring under a running app corrupts the
  SQLite file. Re-run `docker stop guildbank`.

### 10.2 Restore the SQLite folder

**Database:** SQLite. **Terminal:** Unraid web terminal.

```bash
mv /mnt/user/appdata/guildbank "/mnt/user/backups/guildbank/after-reset-$STAMP"
cp -a "/mnt/user/backups/guildbank/config-$STAMP" /mnt/user/appdata/guildbank
ls -ln /mnt/user/appdata/guildbank
```

The old (post-reset) folder is *moved*, not deleted, so nothing is lost if you change
your mind twice. `cp -a` keeps the original owner and permissions.

* **Success looks like:** `guildbank.db` listed with the same uid:gid as the record
  sheet, and no error.
* **Failure looks like:** `cp: cannot stat ... config-$STAMP` - the stamp is wrong or
  the backup is missing; list `/mnt/user/backups/guildbank/` and use the folder name
  you find. `mv: cannot move ... Device or resource busy` - the container is still
  running (10.1).
* **Clean-up later, by hand:** when you are sure the rollback is correct, delete the
  `after-reset-$STAMP` folder.

### 10.3 Restore the MariaDB guild store

**Database:** MariaDB. **Terminal:** Unraid web terminal.

Re-create the credentials file first - step 8.1 deleted it:

```bash
docker exec -i mariadb sh -c 'cat > /tmp/reset.cnf' <<'CNF'
[client]
user=root
password=REPLACE_WITH_YOUR_MARIADB_ROOT_PASSWORD
CNF
docker exec mariadb mariadb --defaults-extra-file=/tmp/reset.cnf -e "SELECT 1 AS ok;"
```

Then load the dump:

```bash
gunzip -c "/mnt/user/backups/guildbank/db-$STAMP.sql.gz" | docker exec -i mariadb mariadb --defaults-extra-file=/tmp/reset.cnf GuildBank
```

* **Success looks like:** no output at all, then a prompt. The dump contains
  `DROP TABLE` / `CREATE TABLE` / `INSERT` for the six activity tables plus `Audit`
  and `schema_migrations`, so it recreates them rather than merging into them.
* **Failure looks like:** `ERROR 1045 ... Access denied` (credentials, 2.4) or
  `ERROR 2002 ... Can't connect` (MariaDB not running). Any other `ERROR` means the
  restore stopped partway: fix the cause and **run the same command again** - it is
  safe to repeat, because it drops and recreates the tables it carries.
* **The `items` table is not in this dump** and is therefore never touched by a
  rollback. The catalogue that exists now is the one that existed before the reset.

### 10.4 Verify the rollback

**Database:** both. **Terminal:** Unraid web terminal.

```bash
docker exec mariadb mariadb --defaults-extra-file=/tmp/reset.cnf -t GuildBank -e "
SELECT 'ImportBatch' AS tbl, COUNT(*) AS rows_now FROM ImportBatch
UNION ALL SELECT 'ImportList', COUNT(*) FROM ImportList
UNION ALL SELECT 'GuildBankItems', COUNT(*) FROM GuildBankItems
UNION ALL SELECT 'InventoryMovement', COUNT(*) FROM InventoryMovement
UNION ALL SELECT 'InventoryRequest', COUNT(*) FROM InventoryRequest
UNION ALL SELECT 'DiscordNotification', COUNT(*) FROM DiscordNotification
UNION ALL SELECT 'Audit', COUNT(*) FROM Audit;"
sqlite3 /mnt/user/appdata/guildbank/guildbank.db "SELECT 'Sessions', COUNT(*) FROM Sessions UNION ALL SELECT 'Users', COUNT(*) FROM Users;"
```

* **Success looks like:** the six activity tables back at the numbers you recorded in
  the record sheet at 4.1, `Audit` equal to the sheet, and the SQLite `Users` count
  equal to 4.3. The `Sessions` count may differ from the sheet (expired rows are
  purged on startup) - that is harmless.
* **Failure looks like:** `0` rows in the activity tables - the dump did not load;
  re-run 10.3 and read its output. Counts that match neither the sheet nor zero -
  stop and read the dump's output again from the top; the restore is inconsistent.

### 10.5 Start the application again

**Database:** both. **Terminal:** Unraid web terminal.

```bash
docker exec mariadb sh -c 'rm -f /tmp/reset.cnf'
docker start guildbank
sleep 15
curl -s http://localhost:8080/readyz; echo
```

* **Success looks like:** `{"status":"ready", ...}` with every check `ok`, and the site
  showing the pre-reset data.
* **Failure looks like:** `not_ready` - see 8.3 for what each check means.
* **If the restore itself was the wrong move:** Phase A's backup is untouched by this
  phase, so you can re-run Phase C and Phase D to return to the empty state.

---

## Appendix A - Why the id counters are deliberately not reset

Every table in the guild store has an auto-incrementing integer primary key:

| Table | Key column |
|---|---|
| `ImportBatch` | `ImportBatchID` |
| `ImportList` | `ImportID` |
| `GuildBankItems` | `GuildBankItemID` |
| `InventoryMovement` | `MovementID` |
| `InventoryRequest` | `RequestID` |
| `DiscordNotification` | `NotificationID` |
| `Audit` | `AuditID` |

After the reset those tables are empty, but their counters stay where they were. That
is intentional, and it is why `Scripts/reset_mariadb.sql` contains no
`ALTER TABLE ... AUTO_INCREMENT = 1`.

**The reason is the preserved `Audit` table.** An audit row stores the table it
describes (`TableName`) and the id of the record in that table (`RecordID`), not a
foreign key. If the counters were restarted, the first new inventory lot would be
`GuildBankItems` id `1` - and every old audit row that mentions `GuildBankItems` with
`RecordID = 1` would silently start describing a different, brand-new record. The
history would be wrong, and nothing would warn you.

**What you may notice instead:**

* The first new import batch after the reset will have an id like `4`, `13` or `121`,
  not `1`. Ids are internal; they appear only in URLs and JSON.
* Gaps between ids are larger than the number of records. That is normal for any table
  that has ever been written to.

**Resetting the counters anyway (opt-in, requires Option B in 0.4).** Only do this
if you also purged `Audit` - an empty audit trail cannot be confused with new
records. With the application stopped, after Phase C and before Phase F:

```sql
ALTER TABLE DiscordNotification AUTO_INCREMENT = 1;
ALTER TABLE InventoryRequest    AUTO_INCREMENT = 1;
ALTER TABLE InventoryMovement   AUTO_INCREMENT = 1;
ALTER TABLE GuildBankItems      AUTO_INCREMENT = 1;
ALTER TABLE ImportList          AUTO_INCREMENT = 1;
ALTER TABLE ImportBatch         AUTO_INCREMENT = 1;
```

**Database:** MariaDB (`GuildBank`). **Terminal:** Unraid web terminal (the GuildBank
container stays stopped).

Save the statements next to the other scripts and stream them into the client, the
same way as Phase C:

```bash
cat > /mnt/user/appdata/guildbank/reset/reset_counters.sql <<'SQL'
ALTER TABLE DiscordNotification AUTO_INCREMENT = 1;
ALTER TABLE InventoryRequest    AUTO_INCREMENT = 1;
ALTER TABLE InventoryMovement   AUTO_INCREMENT = 1;
ALTER TABLE GuildBankItems      AUTO_INCREMENT = 1;
ALTER TABLE ImportList          AUTO_INCREMENT = 1;
ALTER TABLE ImportBatch         AUTO_INCREMENT = 1;
SQL
docker exec -i mariadb mariadb --defaults-extra-file=/tmp/reset.cnf GuildBank < /mnt/user/appdata/guildbank/reset/reset_counters.sql
```

* **Success looks like:** no output. Re-run 7.1's `information_schema` query: the six
  counters are now `1` (or `NULL`) rather than the old high-water marks.
* **Failure looks like:** `ERROR 1142 ... ALTER command denied` - you are using the
  least-privilege account from C.3; use an administrative account.

Each statement asks MariaDB to make the next id `1`. On an empty table that is exactly
what you get; on a table that still holds rows InnoDB raises the value to
`highest id + 1`, so the statement can never cause a duplicate key. It is safe to run
more than once.

**WARNING:** if `Audit` still holds rows and `AuditID` is not reset with them, do not
run this. Restarting the counters while keeping the audit trail is exactly the
mismatch Appendix A exists to prevent.

---

## Appendix B - The whole procedure on one page

For a second run, once you are confident. `STAMP` and the root password still have to
be entered by hand.

| Phase | Database | Command |
|---|---|---|
| Prepare | neither | `mkdir -p /mnt/user/appdata/guildbank/reset`, copy the two `.sql` files in, then normalise their line endings (2.3) |
| Prepare | MariaDB | create `/tmp/reset.cnf` inside the `mariadb` container (2.4) |
| A | SQLite | `docker stop guildbank; STAMP=$(date +%F-%H%M)` |
| A | SQLite | `cp -a /mnt/user/appdata/guildbank "/mnt/user/backups/guildbank/config-$STAMP"` |
| A | MariaDB | `mariadb-dump ... --ignore-table=GuildBank.items GuildBank \| gzip > db-$STAMP.sql.gz` |
| A | neither | `gzip -t db-$STAMP.sql.gz` must print `DUMP OK` |
| B | MariaDB | record the counts (4.1, 4.2) |
| B | SQLite | record `user_version`, `Users`, `Settings`, `Sessions` (4.3) |
| C | MariaDB | arm `@confirm`, run `reset_mariadb.sql`, disarm `@confirm` |
| D | SQLite | `sqlite3 /mnt/user/appdata/guildbank/guildbank.db ".read /mnt/user/appdata/guildbank/reset/reset_sqlite.sql"`, then `chown` back |
| E | both | recount (7.1, 7.2) |
| F | both | `rm /tmp/reset.cnf`, `docker start guildbank`, `curl /readyz` |
| G | both | sign in, confirm empty activity data and intact settings |
| H | both | rollback (10.1-10.5) if needed |

---

## Appendix C - Privileges and the item catalogue

### C.1 Two different database accounts

Nothing in this runbook needs the *application's* MariaDB account. Phase C uses an
administrative account, because emptying a table requires `DELETE` and breaking the
request/movement cycle requires `UPDATE`. The application's own account should stay as
narrow as the deployment design specifies; do not widen it "to make the reset work".

| Account | Used by | Needed for |
|---|---|---|
| `root` (or another admin account) | Phases C, E, H | `SELECT`, `DELETE`, `UPDATE`, and `ALTER` if you opt into Appendix A |
| The app's account (from the container's environment) | the running application | `SELECT`, `INSERT`, `UPDATE`, `DELETE` on the guild-store tables, `SELECT` on `items` - **never** `ALL PRIVILEGES` |

### C.2 Check what the application's account can do

**Database:** MariaDB. **Terminal:** Unraid web terminal.

```bash
docker exec mariadb mariadb --defaults-extra-file=/tmp/reset.cnf -t -e "
SELECT User, Host FROM mysql.user ORDER BY User;
SHOW GRANTS FOR 'guildbank'@'%';"
```

* **Success looks like:** the list of accounts, then the grants for whichever account
  the container uses. Record the account name in the record sheet - Phase H failures
  usually come back to it.
* **Failure looks like:** `ERROR 1141 ... There is no such grant defined` - the account
  name or host part is different; use one from the `mysql.user` list.
* **Do not** run `GRANT ALL PRIVILEGES ON *.* TO ...` to "fix" anything here. If the
  application reports `Access denied` in 8.2, the account or password in the
  container's environment is wrong; that is a configuration problem, not a privilege
  problem.

### C.3 A least-privilege account for the reset itself (optional)

If you would rather not hand `root` to a one-off script, create a dedicated account
that can do exactly what Phase C does and nothing more.

**Database:** MariaDB. **Terminal:** Unraid web terminal.

```sql
CREATE USER IF NOT EXISTS 'gb_reset'@'%' IDENTIFIED BY 'REPLACE_WITH_A_LONG_PASSWORD';

GRANT SELECT ON GuildBank.ImportBatch         TO 'gb_reset'@'%';
GRANT SELECT ON GuildBank.ImportList          TO 'gb_reset'@'%';
GRANT SELECT ON GuildBank.GuildBankItems      TO 'gb_reset'@'%';
GRANT SELECT ON GuildBank.InventoryRequest    TO 'gb_reset'@'%';
GRANT SELECT ON GuildBank.InventoryMovement   TO 'gb_reset'@'%';
GRANT SELECT ON GuildBank.DiscordNotification TO 'gb_reset'@'%';
GRANT SELECT ON GuildBank.Audit               TO 'gb_reset'@'%';
GRANT SELECT ON GuildBank.schema_migrations   TO 'gb_reset'@'%';
GRANT SELECT ON GuildBank.items               TO 'gb_reset'@'%';

GRANT DELETE ON GuildBank.ImportBatch         TO 'gb_reset'@'%';
GRANT DELETE ON GuildBank.ImportList          TO 'gb_reset'@'%';
GRANT DELETE ON GuildBank.GuildBankItems      TO 'gb_reset'@'%';
GRANT DELETE ON GuildBank.InventoryRequest    TO 'gb_reset'@'%';
GRANT DELETE ON GuildBank.DiscordNotification TO 'gb_reset'@'%';
-- InventoryMovement also needs UPDATE: the script nulls its two request columns.
GRANT DELETE, UPDATE ON GuildBank.InventoryMovement TO 'gb_reset'@'%';
```

`SELECT` on the three preserved objects is what lets the script print its result
tables; without it the reset still works but `RESULT 2` and `RESULT 3` fail.

Use it by putting that account in the credentials file instead of `root`:

```bash
docker exec -i mariadb sh -c 'cat > /tmp/reset.cnf' <<'CNF'
[client]
user=gb_reset
password=REPLACE_WITH_A_LONG_PASSWORD
CNF
docker exec mariadb mariadb --defaults-extra-file=/tmp/reset.cnf -t -e "SELECT CURRENT_USER() AS user;"
```

* **Success looks like:** `gb_reset@%` (or `gb_reset@localhost`).
* **Failure looks like:** `Access denied` - the password in the file and in the
  `CREATE USER` disagree, or the host part does not match how the client connects.
* **If you opt into Appendix A**, this account also needs
  `GRANT ALTER ON GuildBank.<table>` for each table whose counter you reset, or those
  statements fail with `ERROR 1142`.
* **Clean up when you are done** so the account cannot outlive the task:

```sql
DROP USER 'gb_reset'@'%';
```

---

### C.4 Loading the item catalogue (`items`)

The `items` table is not created by the application's migrations and the application
never writes to it. It is reference data that is loaded once, out-of-band, from an
EverQuest item export. This reset never touches it - this section is here because
step 4.2 and Phase G (item 10) point at it.

**What the application actually reads.** Six columns, by these exact names:

| Column | Used as | Type in the export |
|---|---|---|
| `id` | the item id (EQUID) | `bigint(20) NOT NULL` |
| `name` | display name | `longtext` |
| `classes` | class mask, decimal text | `longtext` |
| `races` | race mask, decimal text | `longtext` |
| `slots` | slot mask, decimal text | `longtext` |
| `tradeskills` | `0`/`1` flag | `longtext` |

The masks are decimal numbers stored as text; blank or `NULL` means "no restriction" and
is treated as zero. Extra columns are ignored.

**Option 1 - load the full export (recommended).** This is the operator's own
`EQItemList` dump: 315 columns, 144,712 rows, about 218 MB uncompressed, and it contains
`DROP TABLE IF EXISTS items` followed by `CREATE TABLE` and the inserts. It therefore
replaces the table wholesale rather than merging into it.

**WARNING - this drops and recreates `items`.** Do it with the GuildBank container
stopped, and only when you are happy to overwrite whatever is there now. It is not part
of the reset and is not needed if 4.2 already showed a populated table.

**Database:** MariaDB (`GuildBank`). **Terminal:** Unraid web terminal.

```bash
docker stop guildbank
gunzip -c /path/to/EQItemList-items.sql.gz | docker exec -i mariadb mariadb --defaults-extra-file=/tmp/reset.cnf GuildBank
docker exec mariadb mariadb --defaults-extra-file=/tmp/reset.cnf -t GuildBank -e "
SELECT COUNT(*) AS items_rows FROM items;
SELECT id, name FROM items ORDER BY id LIMIT 3;"
docker start guildbank
```

* **Success looks like:** no output from the load, then `items_rows` around `144712`
  and three plausible item names. About 218 MB of inserts takes a few minutes on a
  spinning array; the client prints nothing until it finishes.
* **Failure looks like:** `ERROR 1044 ... Access denied` - the account lacks `CREATE`
  or `DROP` on `GuildBank`; use an administrative account. `ERROR 1118 ... Row size too
  large` - the import hit a server row-size limit; raise `innodb_page_size`-related
  limits or import with a `--default-character-set` that matches the export.
  `ERROR 2006 ... MySQL server has gone away` on a slow array - the packet limit is too
  small; the export is plain SQL, so re-running it is safe (it drops the table first).

**Option 2 - build a minimal table by hand.** The application only needs the six
columns above, so this is valid and much smaller:

```sql
CREATE TABLE items (
    id          BIGINT NOT NULL,
    name        LONGTEXT DEFAULT NULL,
    classes     LONGTEXT DEFAULT NULL,
    races       LONGTEXT DEFAULT NULL,
    slots       LONGTEXT DEFAULT NULL,
    tradeskills LONGTEXT DEFAULT NULL,
    PRIMARY KEY (id),
    KEY ix_items_name (name(64))
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;

INSERT INTO items (id, name) VALUES (1001, 'Cloth Cap');
```

* Name lookups (`/admin/inventory/new` resolves the typed name through
  `/api/v1/admin/item-names?name=`) run `WHERE name = ?`, an exact match. Keep
  `ix_items_name` or accept a full scan.
* The match is exact: a misspelt or partial name resolves to "not found", and the
  create form would then store an unresolved-identity placeholder row. Type the whole
  name when you test.
* A row with an empty `name` makes the application report an error rather than a
  missing item, so never insert a blank name.
* Do **not** add a `UNIQUE` constraint on `name`: 144,712 source rows carry 139,190
  distinct names, and the application handles duplicates by asking the officer to pick.
* This table lives in `GuildBank`, exactly like the export, and is preserved by every
  phase of this runbook. It is also outside the Phase A dump, so a rollback will not
  undo it - load it once, before launch, and leave it alone.

**Verification for either option** is Phase G, item 10: type a full item name into the
new-inventory form, click out of the field, and confirm the EQUID box fills in.

---

## Before you close this document

Work through this list once, at the end, whatever the outcome.

| # | Item | Done |
|---|---|---|
| 1 | The application is running (`docker ps` shows `guildbank`) | |
| 2 | `/readyz` returns `"status":"ready"` with three `ok` checks | |
| 3 | You signed in successfully and the smoke test in Phase G passed | |
| 4 | All six activity tables are `0` and `Audit`, `items`, `schema_migrations` are unchanged | |
| 5 | `/tmp/reset.cnf` has been deleted from the `mariadb` container (8.1) | |
| 6 | `reset_mariadb.sql` on the server is back to `SET @confirm := 'NO';` (5.3) | |
| 7 | The backup pair `db-$STAMP.sql.gz` and `config-$STAMP/` still exists | |
| 8 | The record sheet is filled in and stored with the backup | |
| 9 | If you created `gb_reset` (C.3), it has been dropped | |
| 10 | If you created `reset_counters.sql` (Appendix A), it is removed | |

**Keep the backup pair.** It is the only way back to the pre-reset state. A sensible
retention is to keep it until the guild has been live for a full raid cycle and the
inventory is behaving, then delete it deliberately rather than by accident.

**What you did not change:** code, container configuration, images, ports, the item
catalogue, accounts, roles, settings, the audit trail and the schema. If a future
problem looks like a reset problem, check those before re-running anything - this
procedure touches exactly six tables in one database and one table in the other.

---

Document: `Docs/Operations/ProductionReset.md`. Companions: `Scripts/reset_mariadb.sql`,
`Scripts/reset_sqlite.sql`. Assumes migrations `0001`-`0010` and SQLite
`user_version = 7`; if 4.2/4.3 print different versions, stop and check the runbook
against the deployment before running Phase C.

