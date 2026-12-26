-- 0038: keep the spend a run inherited from the run it continues, so its own
-- share is known after the prior run is gone. '' means not recorded.
ALTER TABLE archived_runs
    ADD COLUMN IF NOT EXISTS prior_spend_usd TEXT NOT NULL DEFAULT '';
