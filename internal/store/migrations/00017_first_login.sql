-- +goose Up
-- A private invitation reserves the account before the recipient signs in.
-- Keep the old waiting period for users who have already signed in: their
-- actual first login was never recorded.
ALTER TABLE users ADD COLUMN first_login_at timestamptz;
UPDATE users SET first_login_at = created_at WHERE last_login_at IS NOT NULL;

-- A CLI invitation has no inviter, just like one from a deleted user.
ALTER TABLE invites ADD COLUMN via_cli boolean NOT NULL DEFAULT false;
-- The old CLI created both rows in one transaction (same now()). An
-- invitation to a pre-existing account must not claim its registration.
UPDATE invites i SET via_cli = true, invitee_id = u.id
FROM users u
WHERE i.inviter_id IS NULL AND i.invitee_id IS NULL AND i.email = u.email
  AND i.created_at = u.created_at
  AND NOT EXISTS (SELECT 1 FROM invites other WHERE other.invitee_id = u.id);

-- +goose Down
UPDATE invites SET invitee_id = NULL WHERE via_cli;
ALTER TABLE invites DROP COLUMN via_cli;
ALTER TABLE users DROP COLUMN first_login_at;
