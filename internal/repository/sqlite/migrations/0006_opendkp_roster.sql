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

INSERT INTO Settings (SettingKey, SettingValue, SettingType, IsSecret, ModAt, ModBy) VALUES
    ('OpenDkpEnabled',            'false',                                               'boolean', 0, '2026-01-01T00:00:00Z', 'system'),
    ('OpenDkpRosterUrl',          'https://api.opendkp.com/clients/aeternus/characters', 'url',     0, '2026-01-01T00:00:00Z', 'system'),
    ('OpenDkpRosterRefreshHours', '24',                                                  'integer', 0, '2026-01-01T00:00:00Z', 'system');
