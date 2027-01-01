-- The names of the stages whose outputs a stage takes, as JSON; '' when that
-- was not recorded.
ALTER TABLE stage_runs ADD COLUMN needs_json TEXT NOT NULL DEFAULT '';
