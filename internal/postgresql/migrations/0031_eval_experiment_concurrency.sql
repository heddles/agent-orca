-- 0031: allow eval experiments up to MaxExperimentConcurrency (50) runs in flight.
--
-- 0015 capped concurrency at 16. Dataset replay sends its batch size as the
-- concurrency and accepts 1..50, so a batch size above 16 passed the API check
-- and then failed the insert with eval_experiments_concurrency_check.
ALTER TABLE eval_experiments DROP CONSTRAINT IF EXISTS eval_experiments_concurrency_check;
ALTER TABLE eval_experiments
    ADD CONSTRAINT eval_experiments_concurrency_check CHECK (concurrency BETWEEN 1 AND 50);
