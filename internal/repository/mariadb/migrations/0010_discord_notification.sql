-- 0010_discord_notification.sql
-- Discord Notifications Phase 1 (design DN-001 Revision 3): one additive table.
--
-- No existing table is changed, no row is backfilled and no behaviour is switched
-- on. The queue is operational state beside InventoryRequest and Audit; it is
-- written best-effort after a request decision commits (Docs/DiscordNotificationsDesign.md §0.3).
--
-- The application user needs SELECT, INSERT, UPDATE and DELETE on this table.
-- DELETE is used only by the bounded retention purge.
--
-- NotificationType and SubjectType use VARCHAR plus a CHECK rather than ENUM so a
-- future type does not require rebuilding an enum by which a live queue is keyed.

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
