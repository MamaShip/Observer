-- Keeps the text of alert emails. Otherwise it lives only in the app log,
-- lost when the container is recreated, and in the job table, pruned after
-- a day. Other emails leave it empty: they hold login codes and links.
-- +goose Up
ALTER TABLE email_log ADD COLUMN body text;

-- +goose Down
ALTER TABLE email_log DROP COLUMN body;
