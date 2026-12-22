package auth

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/MamaShip/Observer/internal/store/db"
)

func TestMonthStart(t *testing.T) {
	// 2026-11-30 17:00 UTC is already December 1st in Beijing.
	got := MonthStart(time.Date(2026, 11, 30, 17, 0, 0, 0, time.UTC))
	if want := time.Date(2026, 12, 1, 0, 0, 0, 0, Beijing); !got.Equal(want) {
		t.Errorf("MonthStart = %v, want %v", got, want)
	}
}

func createInviter(t *testing.T, s *Service, email string) db.User {
	t.Helper()
	ctx := context.Background()
	u, err := s.q.CreateUser(ctx, email)
	if err != nil {
		t.Fatal(err)
	}
	u, err = s.q.TouchUserLogin(ctx, db.TouchUserLoginParams{ID: u.ID, Now: s.now().Add(-InviteMinAge)})
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func TestInvite(t *testing.T) {
	ctx := context.Background()
	s, sender, q, clk := newService(t, ModeInvite)
	alice := createInviter(t, s, "alice@example.com")
	if _, err := q.CreateUser(ctx, "member@example.com"); err != nil {
		t.Fatal(err)
	}
	const limit = 3

	if _, _, err := s.Invite(ctx, alice.ID, "Alice@Example.com", limit); !errors.Is(err, ErrInviteSelf) {
		t.Errorf("inviting oneself: %v", err)
	}
	if _, _, err := s.Invite(ctx, alice.ID, "not an address", limit); !errors.Is(err, ErrInvalidEmail) {
		t.Errorf("bad address: %v", err)
	}

	inv, quota, err := s.Invite(ctx, alice.ID, "Bob@Example.com", limit)
	if err != nil {
		t.Fatal(err)
	}
	if inv.Email != "bob@example.com" || inv.InviteeID == nil || quota != (InviteQuota{Used: 1, Limit: limit}) {
		t.Errorf("invite = %+v, quota %+v", inv, quota)
	}
	// The invited address can now log in.
	if _, err := s.RequestCode(ctx, "bob@example.com", "", ip); err != nil || sender.count() != 1 {
		t.Fatalf("invitee's code: %v, %d sent", err, sender.count())
	}

	// Repeating an invitation is free.
	again, quota, err := s.Invite(ctx, alice.ID, "bob@example.com", limit)
	if err != nil || again.ID != inv.ID || quota.Used != 1 {
		t.Errorf("repeat = %+v, %+v, %v", again, quota, err)
	}

	// An address with an account counts the same and is not linked.
	member, quota, err := s.Invite(ctx, alice.ID, "member@example.com", limit)
	if err != nil || member.InviteeID != nil || quota.Used != 2 {
		t.Errorf("existing account = %+v, %+v, %v", member, quota, err)
	}

	if _, _, err := s.Invite(ctx, alice.ID, "carol@example.com", limit); err != nil {
		t.Fatal(err)
	}
	if _, quota, err := s.Invite(ctx, alice.ID, "dave@example.com", limit); !errors.Is(err, ErrNoInvitesLeft) || quota.Used != 3 {
		t.Errorf("over the limit: %+v, %v", quota, err)
	}
	if _, err := q.GetUserByEmail(ctx, "dave@example.com"); err == nil {
		t.Error("a refused invitation created the account")
	}
	if quota, err := s.InviteQuotaOf(ctx, alice.ID, limit); err != nil || quota.Used != 3 {
		t.Errorf("quota = %+v, %v", quota, err)
	}

	// A new Beijing month brings a new allowance. The database stamps
	// invitations with its own clock, so the next month is the one after
	// the real current month, not after the test clock's.
	clk.t = MonthStart(time.Now()).AddDate(0, 1, 0).Add(time.Second)
	if _, quota, err := s.Invite(ctx, alice.ID, "dave@example.com", limit); err != nil || quota.Used != 1 {
		t.Errorf("next month: %+v, %v", quota, err)
	}
	// No limit.
	for _, e := range []string{"e1@example.com", "e2@example.com", "e3@example.com", "e4@example.com"} {
		if _, _, err := s.Invite(ctx, alice.ID, e, 0); err != nil {
			t.Fatalf("unlimited: %v", err)
		}
	}
}

func TestInvitesForgottenWithAccounts(t *testing.T) {
	ctx := context.Background()
	s, _, q, _ := newService(t, ModeInvite)
	alice := createInviter(t, s, "alice@example.com")
	if _, err := q.CreateUser(ctx, "member@example.com"); err != nil {
		t.Fatal(err)
	}
	for _, e := range []string{"bob@example.com", "carol@example.com", "member@example.com"} {
		if _, _, err := s.Invite(ctx, alice.ID, e, 0); err != nil {
			t.Fatal(err)
		}
	}
	count := func(where string) int {
		var n int
		if err := s.pool.QueryRow(ctx, "SELECT count(*) FROM invites WHERE "+where).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	// Bob deletes his account: his address leaves the invitations.
	bob, _ := q.GetUserByEmail(ctx, "bob@example.com")
	if err := s.DeleteAccount(ctx, bob.ID); err != nil {
		t.Fatal(err)
	}
	if n := count("email = 'bob@example.com'"); n != 0 {
		t.Errorf("%d invitations still name a deleted account", n)
	}
	// Alice deletes hers: Carol stays recorded as invited (by a deleted
	// account); the invitation to an existing account, which recorded
	// nothing but the address, goes.
	if err := s.DeleteAccount(ctx, alice.ID); err != nil {
		t.Fatal(err)
	}
	if n := count("inviter_id IS NULL AND email = 'carol@example.com' AND invitee_id IS NOT NULL"); n != 1 {
		t.Errorf("carol's invitation: %d rows", n)
	}
	if n := count("email = 'member@example.com'"); n != 0 {
		t.Errorf("%d invitations to an existing account kept", n)
	}
}

func TestInviteFromCLI(t *testing.T) {
	ctx := context.Background()
	s, sender, q, clk := newService(t, ModeOpen)
	for range 2 {
		if err := s.InviteFromCLI(ctx, "New@Example.com"); err != nil {
			t.Fatal(err)
		}
	}
	inv, err := q.GetInviteByInviter(ctx, db.GetInviteByInviterParams{Email: "new@example.com"})
	if err != nil || !inv.Invite.MailQueued || !inv.Invite.ViaCli || inv.Invite.InviteeID == nil {
		t.Fatalf("operator invitation: %+v, %v", inv, err)
	}
	var jobs int
	if err := s.pool.QueryRow(ctx, "SELECT count(*) FROM river_job WHERE kind='email_invite'").Scan(&jobs); err != nil || jobs != 1 {
		t.Fatalf("queued %d jobs: %v", jobs, err)
	}

	issued, err := s.IssueSession(ctx, "new@example.com", "smoke")
	if err != nil || issued.User.FirstLoginAt != nil {
		t.Fatalf("operator session started the waiting period: %v", err)
	}
	if _, _, err := s.Invite(ctx, issued.User.ID, "other@example.com", 5); !errors.Is(err, ErrInviteTooNew) {
		t.Fatalf("inviting before first login: %v", err)
	}
	guest, err := signUp(t, s, sender, "new@example.com", "")
	if err != nil || *inv.Invite.InviteeID != guest.User.ID {
		t.Fatalf("CLI account not linked: %v", err)
	}
	rows, err := q.AdminListUsers(ctx, db.AdminListUsersParams{OnlyID: &guest.User.ID, MaxRows: 1})
	if err != nil || len(rows) != 1 || rows[0].Invited {
		t.Fatalf("CLI invitation shown as a deleted inviter: %v", err)
	}
	if n, err := q.CountOpenSignups(ctx, clk.now()); err != nil || n != 0 {
		t.Fatalf("CLI registrations counted as open: %d, %v", n, err)
	}
	// Inviting an existing account must not change its origin.
	if _, err := signUp(t, s, sender, "open@example.com", ""); err != nil {
		t.Fatal(err)
	}
	if err := s.InviteFromCLI(ctx, "open@example.com"); err != nil {
		t.Fatal(err)
	}
	if n, err := q.CountOpenSignups(ctx, clk.now()); err != nil || n != 1 {
		t.Fatalf("open registrations after CLI invitation: %d, %v", n, err)
	}
}

func TestInviteAgeStartsAtFirstLogin(t *testing.T) {
	ctx := context.Background()
	s, sender, q, clk := newService(t, ModeInvite)
	owner := createInviter(t, s, "owner@example.com")
	for _, email := range []string{"link@example.com", "code@example.com"} {
		inv, _, err := s.Invite(ctx, owner.ID, email, 5)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.pool.Exec(ctx, `UPDATE users SET created_at = $1 WHERE email = $2`, clk.now().Add(-2*InviteMinAge), email); err != nil {
			t.Fatal(err)
		}
		if err := s.DeliverInvite(ctx, inv.ID); err != nil {
			t.Fatal(err)
		}
		first := clk.now()
		var sess Session
		if email == "link@example.com" {
			sess, err = s.AcceptInvite(ctx, sender.inviteToken, "")
		} else {
			sess, err = signUp(t, s, sender, email, "")
		}
		if err != nil || !InviteFrom(sess.User).Equal(first.Add(InviteMinAge)) {
			t.Fatalf("first login for %s: invite from %v, %v", email, InviteFrom(sess.User), err)
		}
		if _, _, err := s.Invite(ctx, sess.User.ID, "friend@example.com", 5); !errors.Is(err, ErrInviteTooNew) {
			t.Fatalf("inviting immediately: %v", err)
		}
		clk.advance(InviteMinAge)
		if _, err := signUp(t, s, sender, email, ""); err != nil {
			t.Fatal(err)
		}
		u, err := q.GetUser(ctx, sess.User.ID)
		if err != nil || u.FirstLoginAt == nil || !u.FirstLoginAt.Equal(first) || u.LastLoginAt == nil || !u.LastLoginAt.Equal(clk.now()) {
			t.Fatalf("login timestamps after returning: %v, %v, %v", u.FirstLoginAt, u.LastLoginAt, err)
		}
		if _, _, err := s.Invite(ctx, sess.User.ID, "friend@example.com", 5); err != nil {
			t.Fatalf("inviting after a week: %v", err)
		}
	}
}

func TestInvitationLinks(t *testing.T) {
	ctx := context.Background()
	s, sender, q, clk := newService(t, ModeInvite)
	owner := createInviter(t, s, "owner@example.com")
	invite := func(email string) (uuid.UUID, string) {
		t.Helper()
		inv, _, err := s.Invite(ctx, owner.ID, email, 0)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.DeliverInvite(ctx, inv.ID); err != nil {
			t.Fatal(err)
		}
		return inv.ID, sender.inviteToken
	}
	revoked, token := invite("revoked@example.com")
	if err := s.RevokeInvite(ctx, owner.ID, revoked); err != nil {
		t.Fatal(err)
	}
	_, replacement := invite("revoked@example.com")
	assertGone := func(token string) {
		t.Helper()
		if _, err := s.AcceptInvite(ctx, token, ""); !errors.Is(err, ErrInviteLink) {
			t.Fatalf("expected invalid invitation, got %v", err)
		}
	}
	assertGone(token)
	results := make(chan error, 2)
	for range 2 {
		go func() { _, err := s.AcceptInvite(ctx, replacement, ""); results <- err }()
	}
	a, b := <-results, <-results
	if b == nil {
		a, b = b, a
	}
	if a != nil || !errors.Is(b, ErrInviteLink) {
		t.Fatalf("concurrent acceptance: %v, %v", a, b)
	}
	_, expired := invite("expired@example.com")
	jobs := func() (n int) {
		t.Helper()
		if err := s.pool.QueryRow(ctx, "SELECT count(*) FROM river_job WHERE kind = 'email_invite'").Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	queued := jobs()
	if _, _, err := s.Invite(ctx, owner.ID, "expired@example.com", 0); err != nil || jobs() != queued {
		t.Fatalf("repeat while the link is valid: %d jobs, %v", jobs()-queued, err)
	}
	clk.advance(InviteLinkTTL)
	assertGone(expired)
	// Repeating the invitation once the link expired sends a fresh one.
	_, fresh := invite("expired@example.com")
	if fresh == expired || jobs() != queued+1 {
		t.Fatalf("no fresh link: %d jobs", jobs()-queued)
	}
	if _, err := s.AcceptInvite(ctx, fresh, ""); err != nil {
		t.Fatalf("fresh link: %v", err)
	}
	_, disabled := invite("disabled@example.com")
	if _, err := q.SetUserStatus(ctx, db.SetUserStatusParams{Email: "disabled@example.com", Status: "disabled"}); err != nil {
		t.Fatal(err)
	}
	assertGone(disabled)

	_, byCode := invite("code@example.com")
	if _, err := s.RequestCode(ctx, "code@example.com", "", ip); err != nil {
		t.Fatal(err)
	}
	email, code := sender.last(t)
	if _, err := s.Verify(ctx, email, code, "", ""); err != nil {
		t.Fatal(err)
	}
	assertGone(byCode)
}

func TestRevokeInvite(t *testing.T) {
	ctx := context.Background()
	s, sender, q, _ := newService(t, ModeInvite)
	alice := createInviter(t, s, "alice@example.com")
	carol := createInviter(t, s, "carol@example.com")
	if _, err := q.CreateUser(ctx, "member@example.com"); err != nil {
		t.Fatal(err)
	}
	const limit = 3
	status := func(inviter uuid.UUID) map[string]bool {
		rows, err := q.ListInvitesByInviter(ctx, &inviter)
		if err != nil {
			t.Fatal(err)
		}
		m := map[string]bool{}
		for _, r := range rows {
			m[r.Email] = r.Accepted
		}
		return m
	}

	bob, _, err := s.Invite(ctx, alice.ID, "bob@example.com", limit)
	if err != nil {
		t.Fatal(err)
	}
	member, _, err := s.Invite(ctx, alice.ID, "member@example.com", limit)
	if err != nil {
		t.Fatal(err)
	}
	if got := status(alice.ID); len(got) != 2 || got["bob@example.com"] || got["member@example.com"] {
		t.Errorf("before login: %v", got)
	}

	// Someone else's invitation is not found.
	if err := s.RevokeInvite(ctx, carol.ID, bob.ID); !errors.Is(err, ErrInviteNotFound) {
		t.Errorf("other inviter: %v", err)
	}
	// An invitation to an existing account goes, and the account stays.
	if err := s.RevokeInvite(ctx, alice.ID, member.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := q.GetUserByEmail(ctx, "member@example.com"); err != nil {
		t.Errorf("existing account: %v", err)
	}
	// Its email was queued, so its place stays counted.
	if quota, _ := s.InviteQuotaOf(ctx, alice.ID, limit); quota.Used != 2 {
		t.Errorf("allowance after revoking: %+v", quota)
	}
	// An invitation from before invitation emails gives its place back.
	if _, err := q.CreateUser(ctx, "early@example.com"); err != nil {
		t.Fatal(err)
	}
	var early uuid.UUID
	if err := s.pool.QueryRow(ctx, "INSERT INTO invites (inviter_id, email) VALUES ($1, 'early@example.com') RETURNING id", alice.ID).Scan(&early); err != nil {
		t.Fatal(err)
	}
	if quota, _ := s.InviteQuotaOf(ctx, alice.ID, limit); quota.Used != 3 {
		t.Errorf("allowance with the early invitation: %+v", quota)
	}
	if err := s.RevokeInvite(ctx, alice.ID, early); err != nil {
		t.Fatal(err)
	}
	if quota, _ := s.InviteQuotaOf(ctx, alice.ID, limit); quota.Used != 2 {
		t.Errorf("allowance after revoking the early invitation: %+v", quota)
	}

	// Carol invites bob too; when alice withdraws, carol's invitation holds
	// the account.
	carolsBob, _, err := s.Invite(ctx, carol.ID, "bob@example.com", limit)
	if err != nil || carolsBob.InviteeID != nil {
		t.Fatalf("second invitation: %+v, %v", carolsBob, err)
	}
	if err := s.RevokeInvite(ctx, alice.ID, bob.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := q.GetUserByEmail(ctx, "bob@example.com"); err != nil {
		t.Fatalf("bob's account went although carol invited him: %v", err)
	}

	// Bob logs in: carol's invitation is accepted and cannot be revoked.
	if _, err := s.RequestCode(ctx, "bob@example.com", "", ip); err != nil {
		t.Fatal(err)
	}
	_, code := sender.last(t)
	if _, err := s.Verify(ctx, "bob@example.com", code, "", ""); err != nil {
		t.Fatal(err)
	}
	if got := status(carol.ID); !got["bob@example.com"] {
		t.Errorf("after login: %v", got)
	}
	if err := s.RevokeInvite(ctx, carol.ID, carolsBob.ID); !errors.Is(err, ErrInviteAccepted) {
		t.Errorf("accepted: %v", err)
	}

	// The only invitation of an address that never logged in takes the
	// account with it.
	dave, _, err := s.Invite(ctx, alice.ID, "dave@example.com", limit)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.RevokeInvite(ctx, alice.ID, dave.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := q.GetUserByEmail(ctx, "dave@example.com"); !errors.Is(err, pgx.ErrNoRows) {
		t.Errorf("dave's account: %v", err)
	}
	if err := s.RevokeInvite(ctx, alice.ID, dave.ID); !errors.Is(err, ErrInviteNotFound) {
		t.Errorf("twice: %v", err)
	}
}
