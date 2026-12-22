-- The mailbox domains whose addresses may sign up by themselves
-- (docs/design.md §6.1), managed in the admin console unless
-- SIGNUP_EMAIL_DOMAINS is set. It starts with large providers, where a
-- mailbox costs some effort, so throwaway addresses and catch-all domains
-- cannot make accounts by the dozen. position keeps the most common first:
-- the login page names a few of them.
-- +goose Up
CREATE TABLE signup_domains (
  domain     text PRIMARY KEY,
  position   bigint GENERATED ALWAYS AS IDENTITY,
  added_by   uuid REFERENCES users (id) ON DELETE SET NULL,
  created_at timestamptz NOT NULL DEFAULT now()
);
INSERT INTO signup_domains (domain) VALUES
  ('qq.com'), ('163.com'), ('126.com'), ('gmail.com'), ('outlook.com'),
  ('foxmail.com'), ('vip.qq.com'), ('yeah.net'), ('vip.163.com'), ('vip.126.com'), ('188.com'),
  ('sina.com'), ('sina.cn'), ('vip.sina.com'), ('sohu.com'), ('139.com'), ('189.cn'), ('wo.cn'), ('aliyun.com'),
  ('googlemail.com'), ('hotmail.com'), ('live.com'), ('msn.com'), ('icloud.com'), ('me.com'), ('mac.com'),
  ('yahoo.com'), ('proton.me'), ('protonmail.com');

-- +goose Down
DROP TABLE signup_domains;
