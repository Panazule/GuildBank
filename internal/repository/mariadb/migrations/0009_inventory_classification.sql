-- 0009_inventory_classification.sql
-- Expand the inventory category and cache the source slot bitmask.
--
-- This is a schema-only migration. It deliberately does not classify, merge,
-- delete or rewrite any existing inventory row: the production inventory reset
-- is the data boundary for this release. Existing rows therefore keep their
-- ItemType, quantity, dates, location and audit history, and their new
-- SlotsMask remains NULL ("slot data was not captured") until they are removed
-- by that reset.

ALTER TABLE ImportList
    MODIFY COLUMN ItemType ENUM('Item','Spell','Tradeskill') NOT NULL;

ALTER TABLE GuildBankItems
    MODIFY COLUMN ItemType ENUM('Item','Spell','Tradeskill') NOT NULL;

-- No AFTER clause: the projections name columns explicitly, and a trailing
-- nullable column keeps the additive operation as cheap as the server permits.
ALTER TABLE GuildBankItems
    ADD COLUMN SlotsMask INT UNSIGNED NULL;
