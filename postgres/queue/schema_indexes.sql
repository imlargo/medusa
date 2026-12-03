-- The indexes added after the first release. Install creates them in a
-- transaction of their own, after the one that adds the columns: adding a
-- column locks the table against everything, for an instant, and building
-- an index reads all of it. In one transaction the first lock would be held
-- for the length of the second.

-- What a claim and an admission count: the running jobs of a key.
CREATE INDEX IF NOT EXISTS medusa_jobs_concurrency
    ON medusa_jobs (concurrency_key)
    WHERE status = 'running' AND concurrency_key IS NOT NULL;
