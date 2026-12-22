-- Login codes that open an account in open registration (docs/design.md §5.6,
-- §6.1) are counted apart from logins, so strangers' addresses cannot use up
-- the day's email budget that logins and notifications need.
-- +goose Up
ALTER TABLE email_log DROP CONSTRAINT email_log_kind_check;
ALTER TABLE email_log ADD CHECK (kind IN ('login', 'join', 'signup', 'invite', 'deleted', 'expired', 'alert'));

-- +goose Down
ALTER TABLE email_log DROP CONSTRAINT email_log_kind_check;
-- Preserve the daily sending count; the previous version counts these as logins.
UPDATE email_log SET kind = 'login' WHERE kind = 'signup';
ALTER TABLE email_log ADD CHECK (kind IN ('login', 'join', 'invite', 'deleted', 'expired', 'alert'));
