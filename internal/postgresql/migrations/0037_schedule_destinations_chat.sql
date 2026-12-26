-- 0037: generalize schedule_destinations to any chat platform and allow direct
-- messages (user_id / user_name) in addition to channels (channel_id / channel_name).
-- Existing rows default to kind = 'slack' with channel_id populated and user_id = ''.
ALTER TABLE schedule_destinations
    ADD COLUMN IF NOT EXISTS kind      TEXT NOT NULL DEFAULT 'slack',
    ADD COLUMN IF NOT EXISTS user_id   TEXT NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS user_name TEXT NOT NULL DEFAULT '';

ALTER TABLE schedule_destinations
    ALTER COLUMN channel_id SET DEFAULT '';

DO $$
BEGIN
    IF NOT EXISTS (
        SELECT 1 FROM pg_constraint
        WHERE conname = 'schedule_destinations_target_xor'
          AND conrelid = 'schedule_destinations'::regclass
    ) THEN
        ALTER TABLE schedule_destinations
            ADD CONSTRAINT schedule_destinations_target_xor
            CHECK (kind <> '' AND ((channel_id <> '') <> (user_id <> '')));
    END IF;
END $$;
