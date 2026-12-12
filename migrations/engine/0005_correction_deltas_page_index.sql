-- The index a page of a correction's deltas is read through. The Reporting API
-- serves a run's deltas in the order of deltas.csv, by cloud, platform,
-- resource type, resource id, project and dimension, and resumes a page after
-- those six columns of the last delta it served. idx_delta_run of migration 1
-- holds the run id alone, so every page read every delta of the run and sorted
-- them again before its limit applied, and a walk over a correction that
-- re-rated a whole month read the run once per page. With the run id ahead of
-- the six columns, this index carries the filter, the order and the resume
-- position, and a page reads the rows it serves.
--
-- correction_deltas is a run artifact the engine writes once per correction
-- run, so the plain CREATE INDEX holds its lock on the table for as long as the
-- build of the rows already there takes, and a correction run that starts
-- meanwhile waits for it.

-- +goose Up
CREATE INDEX idx_delta_page ON correction_deltas
    (run_id, cloud, platform, resource_type, resource_id, project_id, dimension);

-- +goose Down
DROP INDEX idx_delta_page;
