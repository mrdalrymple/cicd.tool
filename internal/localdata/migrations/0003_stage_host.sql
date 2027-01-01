-- On what infrastructure a stage ran, as JSON; '' when that was not recorded.
ALTER TABLE stage_runs ADD COLUMN host_json TEXT NOT NULL DEFAULT '';
