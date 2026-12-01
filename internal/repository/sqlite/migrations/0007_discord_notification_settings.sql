-- 0007_discord_notification_settings.sql
-- Discord Notifications Phase 1 settings (design DN-001 §5.3). Additive only:
-- three seeded rows, no table change and no backfill. DiscordGuildId already
-- exists and is reused; the notification ready predicate requires it.
--
-- DiscordNotificationsEnabled defaults to false, so applying this migration
-- changes no behaviour on its own.

INSERT INTO Settings (SettingKey, SettingValue, SettingType, IsSecret, ModAt, ModBy) VALUES
    ('DiscordNotificationsEnabled', 'false', 'boolean', 0, '2026-01-01T00:00:00Z', 'system'),
    ('DiscordBotClientId',          '',      'string',  0, '2026-01-01T00:00:00Z', 'system'),
    ('DiscordBotToken',             '',      'secret',  1, '2026-01-01T00:00:00Z', 'system');
