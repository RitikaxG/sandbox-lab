-- L2: the sandbox list moves out of the API's memory into Postgres, so it survives an API restart.
-- Run on every start; safe to run twice.

CREATE TABLE IF NOT EXISTS sandboxes (
    id          text PRIMARY KEY,           -- our ID; the container is named sandbox-<id>
    runtime_id  text NOT NULL DEFAULT '',   -- the container ID, once Docker has made it
    image       text NOT NULL,
    cmd         text[] NOT NULL,
    state       text NOT NULL,              -- pending, running, failed, deleting
    error       text NOT NULL DEFAULT '',
    created_at  timestamptz NOT NULL DEFAULT now(),
    create_ms   bigint NOT NULL DEFAULT 0,  -- time spent in the runtime's Create (create + start)
    base_pids   integer[] NOT NULL DEFAULT '{}' -- the sandbox's own processes, seen right after create
);

-- One row per wish for a sandbox: the client's key and the sandbox it got.
-- The primary key is the atomic claim: only one request can save a given key.
-- DEFERRABLE INITIALLY DEFERRED: the reference to sandboxes is checked at COMMIT, not at the INSERT, so the key can be
-- claimed first (before the sandbox row exists) inside the same transaction.
-- ON DELETE CASCADE: deleting a sandbox also forgets its key.
CREATE TABLE IF NOT EXISTS idempotency_keys (
    key         text PRIMARY KEY,
    sandbox_id  text NOT NULL REFERENCES sandboxes (id) ON DELETE CASCADE DEFERRABLE INITIALLY DEFERRED,
    created_at  timestamptz NOT NULL DEFAULT now()
);
