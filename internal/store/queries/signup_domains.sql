-- Mailbox domains that may sign up by themselves (docs/design.md §6.1).

-- name: ListSignupDomains :many
SELECT d.domain, d.created_at, d.added_by, coalesce(u.email, '')::text AS added_by_email
FROM signup_domains d LEFT JOIN users u ON u.id = d.added_by
ORDER BY d.position;

-- name: IsSignupDomain :one
SELECT EXISTS (SELECT 1 FROM signup_domains WHERE domain = $1);

-- Hold the domain until the account or invitation commits. Other sign-ups
-- can use the same domain concurrently, but removal has to wait.
-- name: LockSignupDomain :one
SELECT EXISTS (SELECT 1 FROM signup_domains WHERE domain = $1 FOR KEY SHARE);

-- name: SignupDomainExamples :many
SELECT domain FROM signup_domains ORDER BY position LIMIT sqlc.arg(max_rows)::int;

-- AddSignupDomain affects no row when the domain is already listed.
-- name: AddSignupDomain :execrows
INSERT INTO signup_domains (domain, added_by) VALUES (sqlc.arg(domain), sqlc.arg(added_by))
ON CONFLICT (domain) DO NOTHING;

-- name: RemoveSignupDomain :execrows
DELETE FROM signup_domains WHERE domain = $1;

-- CountAccountsByDomain tells accounts that have logged in from those only
-- reserved by an invitation.
-- name: CountAccountsByDomain :many
SELECT lower(split_part(email::text, '@', -1))::text AS domain,
  (count(*) FILTER (WHERE first_login_at IS NOT NULL))::int AS registered,
  (count(*) FILTER (WHERE first_login_at IS NULL))::int AS pending
FROM users GROUP BY 1 ORDER BY 1;
