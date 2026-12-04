-- Adds the per-instance attempt token used to coordinate cancel/restart with the
-- worker. Safe to run repeatedly against an existing database:
--
--   docker-compose exec -T db psql -U postgres -d openencoder \
--     -f /docker-entrypoint-initdb.d/60_jobs_attempt_migration.sql
--
-- A fresh database created from 10_schema.sql already has this column, so the
-- statement below is a no-op there.
ALTER TABLE jobs
  ADD COLUMN IF NOT EXISTS attempt varchar(64) NOT NULL DEFAULT '';

-- Jobs left in a non-terminal status by a previous process have no worker and
-- would otherwise stay queued forever. Mark them cancelled so they can be
-- restarted explicitly.
UPDATE jobs
  SET status = 'cancelled'
  WHERE status IN ('queued', 'restarting', 'downloading', 'probing', 'encoding', 'uploading')
    AND attempt = '';
