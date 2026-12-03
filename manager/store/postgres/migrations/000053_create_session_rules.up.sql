-- Session rules: an energy limit for a period, or a time limit for a session, that an org
-- sets for itself (scope 'org', scope_ref ''), for a location, for a token group or for a
-- token (scope_ref: the id of the location, the id of the token group, the UID of the
-- token). An org has one rule of a kind at most for each scope. params holds the settings
-- of the rule as a JSON object; version counts its changes, and an update names the
-- version that it changes.
--
-- scope_ref is not a foreign key: it names a location, a token group or a token, and who
-- writes a rule checks that it exists.
CREATE TABLE IF NOT EXISTS session_rules (
    id         UUID PRIMARY KEY,
    org_id     UUID NOT NULL,
    scope      TEXT NOT NULL,
    scope_ref  TEXT NOT NULL DEFAULT '',
    kind       TEXT NOT NULL,
    name       TEXT,
    params     JSONB NOT NULL,
    enabled    BOOLEAN NOT NULL DEFAULT true,
    version    BIGINT NOT NULL DEFAULT 1,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT session_rules_scope_check CHECK (scope IN ('org', 'location', 'token_group', 'token')),
    CONSTRAINT session_rules_kind_check CHECK (kind IN ('energy_limit', 'time_limit')),
    CONSTRAINT session_rules_scope_ref_check CHECK ((scope = 'org') = (scope_ref = '')),
    CONSTRAINT session_rules_energy_limit_scope_check CHECK (kind <> 'energy_limit' OR scope IN ('org', 'token_group', 'token')),
    CONSTRAINT session_rules_time_limit_scope_check CHECK (kind <> 'time_limit' OR scope IN ('org', 'location')),
    CONSTRAINT session_rules_params_check CHECK (jsonb_typeof(params) = 'object'),
    CONSTRAINT session_rules_scope_unique UNIQUE (org_id, kind, scope, scope_ref)
);
CREATE INDEX IF NOT EXISTS idx_session_rules_org ON session_rules(org_id, id);

-- Every time that a rule was triggered: an authorization that it refused ('reject'), a
-- session that came close to its limit ('warn'), a session that it asked to stop
-- ('stop'). dedupe_key says what was triggered; a rule has one event for a key, so that
-- what triggers again and again is recorded once, by whichever manager records it first.
-- rule_id is not a foreign key: the events of a rule stay when the rule is deleted.
CREATE TABLE IF NOT EXISTS session_rule_events (
    id             UUID PRIMARY KEY,
    org_id         UUID NOT NULL,
    rule_id        UUID NOT NULL,
    kind           TEXT NOT NULL,
    stage          TEXT NOT NULL,
    dry_run        BOOLEAN NOT NULL,
    dedupe_key     TEXT NOT NULL,
    station_key    VARCHAR(80) NOT NULL,
    connector_id   INTEGER,
    transaction_id VARCHAR(36),
    token_uid      TEXT,
    details        JSONB NOT NULL DEFAULT '{}',
    command_id     UUID,
    created_at     TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT session_rule_events_stage_check CHECK (stage IN ('reject', 'warn', 'stop')),
    CONSTRAINT session_rule_events_dedupe_unique UNIQUE (rule_id, dedupe_key)
);
-- the events of an org, the newest first
CREATE INDEX IF NOT EXISTS idx_session_rule_events_org_created ON session_rule_events(org_id, created_at DESC, id DESC);
-- the old events of every org, for their removal
CREATE INDEX IF NOT EXISTS idx_session_rule_events_created ON session_rule_events(created_at);

-- The token group of the org that the token of a transaction was in when the transaction
-- started. The energy of the transaction counts for that group, also when the token moves
-- to another group later. It is not id_token_group, the group that the issuer of the
-- token gave it. The id is not a foreign key: a transaction outlives its token group.
ALTER TABLE transactions ADD COLUMN IF NOT EXISTS token_group_id UUID;

-- For the energy that a token, or the tokens of a token group, used in a period: the
-- transactions of the org with the token (or recorded under the group) by their start.
CREATE INDEX IF NOT EXISTS idx_transactions_org_token_start ON transactions(org_id, token_uid, start_timestamp);
CREATE INDEX IF NOT EXISTS idx_transactions_org_token_group_start ON transactions(org_id, token_group_id, start_timestamp)
    WHERE token_group_id IS NOT NULL;
