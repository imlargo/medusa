-- The queue's schema. Every statement is idempotent, so Install can run on
-- every deploy: a new version of the queue adds what is missing.

CREATE TABLE IF NOT EXISTS medusa_jobs (
    id             bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    queue          text        NOT NULL,
    kind           text        NOT NULL,
    payload        jsonb       NOT NULL,
    status         text        NOT NULL DEFAULT 'queued'
                   CHECK (status IN ('queued', 'running', 'succeeded', 'failed', 'superseded')),
    priority       integer     NOT NULL DEFAULT 0,
    attempts       integer     NOT NULL DEFAULT 0,
    max_attempts   integer     NOT NULL,
    scheduled_for  timestamptz NOT NULL DEFAULT now(),
    unique_key     text,
    active_key     text,
    correlation_id text        NOT NULL DEFAULT '',
    lease_token    uuid,
    lease_owner    text        NOT NULL DEFAULT '',
    lease_expires  timestamptz,
    last_error     text        NOT NULL DEFAULT '',
    enqueued_at    timestamptz NOT NULL DEFAULT now(),
    started_at     timestamptz,
    finished_at    timestamptz
);

-- Added after the first release: what the enqueuer wants the handler to know
-- about who caused the job.
ALTER TABLE medusa_jobs ADD COLUMN IF NOT EXISTS metadata jsonb NOT NULL DEFAULT '{}';

-- Added with Cancel for running jobs: when someone asked for the job to
-- stop. Its worker reads it at its next lease renewal.
ALTER TABLE medusa_jobs ADD COLUMN IF NOT EXISTS cancel_requested_at timestamptz;

-- Added with Step: the value of each step of the job that finished, by name.
-- A run reads it at its claim and skips those steps.
ALTER TABLE medusa_jobs ADD COLUMN IF NOT EXISTS steps jsonb NOT NULL DEFAULT '{}';

-- Added with ConcurrencyKey: the key a job shares with others, and how many
-- of them run at once. A job with a key runs once it is admitted, which a
-- worker does under a lock of the key after it claimed the job.
ALTER TABLE medusa_jobs ADD COLUMN IF NOT EXISTS concurrency_key text;
ALTER TABLE medusa_jobs ADD COLUMN IF NOT EXISTS concurrency_limit integer;
ALTER TABLE medusa_jobs ADD COLUMN IF NOT EXISTS admitted boolean NOT NULL DEFAULT false;

-- What a claim and an admission count: the running jobs of a key.
CREATE INDEX IF NOT EXISTS medusa_jobs_concurrency
    ON medusa_jobs (concurrency_key)
    WHERE status = 'running' AND concurrency_key IS NOT NULL;

-- What a claim reads: the next due job of a queue, best priority first.
CREATE INDEX IF NOT EXISTS medusa_jobs_claim
    ON medusa_jobs (queue, priority DESC, scheduled_for, id)
    WHERE status = 'queued';

-- What the reaper reads: running jobs by lease expiry.
CREATE INDEX IF NOT EXISTS medusa_jobs_lease
    ON medusa_jobs (lease_expires)
    WHERE status = 'running';

-- A unique key is taken for as long as its row exists.
CREATE UNIQUE INDEX IF NOT EXISTS medusa_jobs_unique_key
    ON medusa_jobs (unique_key)
    WHERE unique_key IS NOT NULL;

-- An active key is cleared when its job ends, so it allows one job at a time.
CREATE UNIQUE INDEX IF NOT EXISTS medusa_jobs_active_key
    ON medusa_jobs (active_key)
    WHERE active_key IS NOT NULL;

-- What retention deletes: finished jobs by age.
CREATE INDEX IF NOT EXISTS medusa_jobs_finished
    ON medusa_jobs (finished_at)
    WHERE finished_at IS NOT NULL;
