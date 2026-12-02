-- =============================================================================
--  reset_mariadb.sql
--  GuildBank production reset - MariaDB (guild store) half
-- =============================================================================
--
--  WHAT THIS DOES
--    Deletes every row from the six tables that hold "activity" data:
--        DiscordNotification   (notification queue and history)
--        InventoryRequest      (request history)
--        InventoryMovement     (movement / ledger history)
--        GuildBankItems        (inventory lots)
--        ImportList            (import rows)
--        ImportBatch           (import batches)
--
--  WHAT THIS DELIBERATELY DOES NOT TOUCH
--        Audit                 (append-only audit trail - owner decision)
--        items                 (144,712-row item catalogue, provisioned
--                               out-of-band and never written by the app)
--        schema_migrations     (migration bookkeeping - must not be edited)
--
--  HOW TO USE
--    1. The GuildBank container MUST be stopped. Run
--           docker ps --format '{{.Names}}'
--       and confirm "guildbank" is not listed.
--    2. Change the one line below from  'NO'  to  'YES'.
--    3. Run the exact command in Docs/Operations/ProductionReset.md, Phase C.
--
--  THE SAFETY SWITCH
--    Every destructive statement carries  WHERE @confirm = 'YES'.
--    While @confirm is 'NO' the script is a read-only no-op: it deletes nothing
--    and prints "SAFE: nothing will be deleted". This exists so that a
--    mis-pasted run cannot destroy data.
--
--  WHY DELETE AND NOT TRUNCATE
--    Four of the six tables are foreign-key parents. TRUNCATE is refused on a
--    parent table (ERROR 1701), so the reset uses DELETE inside one InnoDB
--    transaction, which is atomic: it either commits completely or not at all.
--
--  WHY THE ORDER IS WHAT IT IS
--    InventoryRequest and InventoryMovement reference each other:
--        InventoryMovement.RequestID -> InventoryRequest.RequestID
--        InventoryRequest.CompletedMovementID -> InventoryMovement.MovementID
--    Both foreign keys are ON DELETE RESTRICT, so neither table can be emptied
--    first. The cycle is broken on the MOVEMENT side (a nullable column that no
--    CHECK constraint depends on). It must never be broken by nulling
--    InventoryRequest.CompletedMovementID, because ck_request_completed
--    requires that column for any request whose Status is 'Completed'.
--
--    DiscordNotification has no foreign key to anything, but it is deleted
--    first so that a queue full of Pending/Retry rows cannot fire Discord DMs
--    about requests that no longer exist the moment the app is started.
--
--  WHY AUTO_INCREMENT IS NOT RESET
--    Audit is preserved. Retained audit rows refer to records by numeric id
--    (Audit.RecordID). Restarting the counters at 1 would make old audit rows
--    point at brand-new, unrelated records. Leaving each counter at its
--    high-water mark keeps ids unique forever.
-- =============================================================================

SET @confirm := 'NO';

SELECT
    @confirm AS `confirmation_switch`,
    CASE WHEN @confirm = 'YES'
         THEN 'DELETING - the six activity tables will be emptied'
         ELSE 'SAFE: nothing will be deleted' END AS `effect`;

START TRANSACTION;

-- 1. Notification queue and history. No foreign key; delete first.
DELETE FROM DiscordNotification WHERE @confirm = 'YES';

-- 2. Break the InventoryRequest <-> InventoryMovement cycle on the movement
--    side only. Both columns are nullable and no CHECK constraint reads them.
UPDATE InventoryMovement
   SET RequestID = NULL,
       RelatedMovementID = NULL
 WHERE @confirm = 'YES';

-- 3. Requests can now be removed (nothing points at them any more).
DELETE FROM InventoryRequest WHERE @confirm = 'YES';

-- 4. Movements (includes the self-reference fk_movement_related_movement).
DELETE FROM InventoryMovement WHERE @confirm = 'YES';

-- 5. Inventory lots. Safe now: requests and movements are gone.
DELETE FROM GuildBankItems WHERE @confirm = 'YES';

-- 6. Import rows before their parent batch.
DELETE FROM ImportList WHERE @confirm = 'YES';
DELETE FROM ImportBatch WHERE @confirm = 'YES';

COMMIT;

-- =============================================================================
--  RESULT 1 - the six activity tables. Every RowCount must be 0.
-- =============================================================================
SELECT 'ImportBatch' AS `Label`, COUNT(*) AS `RowCount` FROM ImportBatch
UNION ALL SELECT 'ImportList',          COUNT(*) FROM ImportList
UNION ALL SELECT 'GuildBankItems',      COUNT(*) FROM GuildBankItems
UNION ALL SELECT 'InventoryMovement',   COUNT(*) FROM InventoryMovement
UNION ALL SELECT 'InventoryRequest',    COUNT(*) FROM InventoryRequest
UNION ALL SELECT 'DiscordNotification', COUNT(*) FROM DiscordNotification;

-- =============================================================================
--  RESULT 2 - the preserved tables. Compare these with the numbers you recorded
--  in Phase B. They must be identical to the "before" values.
-- =============================================================================
SELECT 'Audit (preserved)' AS `Label`, COUNT(*) AS `RowCount` FROM Audit
UNION ALL SELECT 'schema_migrations (preserved)', COUNT(*) FROM schema_migrations;

-- =============================================================================
--  RESULT 3 - the item catalogue. Must be unchanged and non-zero.
--  If this statement fails with ERROR 1146 (table does not exist), the catalogue
--  was never provisioned on this database - see Appendix C.4 in the runbook.
-- =============================================================================
SELECT 'items (preserved)' AS `Label`, COUNT(*) AS `RowCount` FROM items;

-- =============================================================================
--  OPTIONAL - NOT PART OF THE DEFAULT PROCEDURE
--  Purging Audit requires explicit owner sign-off. If, and only if, the owner
--  has approved it, remove the two leading "-- " markers from the next two
--  lines and run the script again. Resetting Audit's counter is then also
--  consistent, and the other counters may be reset the same way.
-- =============================================================================
-- DELETE FROM Audit;
-- ALTER TABLE Audit AUTO_INCREMENT = 1;

