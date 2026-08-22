-- Generalize push_devices from FCM-only to any push provider.
--
-- 019 named the column fcm_token and defaulted platform to 'android', which bakes
-- one provider into the schema. There are no clients, so the rename is free.
--
-- Note 019 declares `platform TEXT NOT NULL DEFAULT 'android'` with no CHECK
-- constraint, so the DROP below is a no-op on a fresh database and the ADD
-- introduces the check rather than widening an existing one. Dropping the default
-- means a row with an unspecified platform is now rejected outright, which is why
-- the handler must reject DEVICE_PLATFORM_UNSPECIFIED.

ALTER TABLE push_devices RENAME COLUMN fcm_token TO token;
ALTER INDEX IF EXISTS idx_push_devices_token RENAME TO idx_push_devices_token_lookup;

ALTER TABLE push_devices DROP CONSTRAINT IF EXISTS push_devices_platform_check;
ALTER TABLE push_devices ADD CONSTRAINT push_devices_platform_check
    CHECK (platform IN ('android', 'ios', 'web'));
ALTER TABLE push_devices ALTER COLUMN platform DROP DEFAULT;

-- Delivery health, so a token that keeps failing can be aged out deliberately
-- rather than only on an explicit provider "unregistered" verdict.
ALTER TABLE push_devices ADD COLUMN IF NOT EXISTS last_success_at TIMESTAMPTZ;
ALTER TABLE push_devices ADD COLUMN IF NOT EXISTS failure_count INT NOT NULL DEFAULT 0;
