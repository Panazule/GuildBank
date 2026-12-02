-- =============================================================================
--  reset_sqlite.sql
--  GuildBank production reset - SQLite (/config/guildbank.db) half
-- =============================================================================
--
--  THIS IS NOT MARIADB SQL. It is read by the sqlite3 command-line tool, which is
--  not installed in the GuildBank container but is part of Unraid itself, at
--  /usr/bin/sqlite3. The runbook (Phase D) runs it on the Unraid host, against the
--  same file the container mounts at /config/guildbank.db:
--
--      sqlite3 /mnt/user/appdata/guildbank/guildbank.db \
--          ".read /mnt/user/appdata/guildbank/reset/reset_sqlite.sql"
--
--  WHAT THIS DOES
--    Empties one table: Sessions (every signed-in browser session).
--    After this, every administrator and officer must sign in again. That is
--    intended: sessions are the only "activity" data this file holds.
--
--  WHAT THIS DELIBERATELY DOES NOT TOUCH
--    Users            (accounts, password hashes, roles, approval state)
--    Settings         (guild name, windows, MariaDB mirror, Discord, OpenDKP)
--    UserCharacters   (character links)
--    OpenDkpRoster    (OpenDKP roster cache)
--    OpenDkpRosterSync(OpenDKP sync diagnostics row)
--    PRAGMA user_version (schema version 7 - the runner owns this value)
--
--  SAFETY
--    .bail on  stops at the first error instead of continuing.
--    The delete runs inside BEGIN IMMEDIATE / COMMIT, so it is all or nothing.
--    VACUUM is deliberately NOT run: Sessions is tiny, the freed pages are
--    reused automatically, and VACUUM needs free space equal to the whole file.
-- =============================================================================

.bail on

.print ''
.print '=================================================='
.print ' GuildBank SQLite reset - sessions only'
.print ' Target: /config/guildbank.db'
.print ' The GuildBank container MUST be stopped.'
.print '=================================================='
.print ''

BEGIN IMMEDIATE;

DELETE FROM Sessions;

COMMIT;

-- Shrink the write-ahead log so no stale pages are left beside the database.
PRAGMA wal_checkpoint(TRUNCATE);

.print '--- Sessions remaining (expect 0) ---'
SELECT COUNT(*) AS sessions_remaining FROM Sessions;

.print ''
.print '--- Preserved: accounts, settings, character links ---'
SELECT 'Users' AS label, COUNT(*) AS row_count FROM Users
UNION ALL SELECT 'Settings', COUNT(*) FROM Settings
UNION ALL SELECT 'UserCharacters', COUNT(*) FROM UserCharacters
UNION ALL SELECT 'OpenDkpRoster', COUNT(*) FROM OpenDkpRoster
UNION ALL SELECT 'OpenDkpRosterSync', COUNT(*) FROM OpenDkpRosterSync;

.print ''
.print '--- Schema version (must be unchanged; expect 7) ---'
PRAGMA user_version;

.print ''
.print '--- Integrity check (expect: ok) ---'
PRAGMA integrity_check;

.print ''
.print 'SQLite reset finished.'
.print ''
