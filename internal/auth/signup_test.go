package auth

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/MamaShip/Observer/internal/store/db"
)

// Whatever keeps an address from signing up, the answers and the codes left
// are the same for an active account, a disabled one and a stranger.
func TestSignupAnswersAlike(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name   string
		domain string
		paused bool
		want   SignupState
		sent   []CodeKind // to the active account, then the stranger
	}{
		{"open", "qq.com", false, SignupOpen, []CodeKind{CodeLogin, CodeSignup}},
		{"domain", "corp.example", false, SignupDomain, []CodeKind{CodeLogin}},
		{"paused", "qq.com", true, SignupPaused, []CodeKind{CodeLogin}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, sender, q, clk := newService(t, ModeOpen)
			s.cfg.SignupDomains = []string{"qq.com"}
			if tc.paused {
				sender.signupFail = ErrSignupLimit
			}
			emails := []string{"member@" + tc.domain, "off@" + tc.domain, "stranger@" + tc.domain}
			for _, e := range emails[:2] {
				if _, err := q.CreateUser(ctx, e); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := q.SetUserStatus(ctx, db.SetUserStatusParams{Email: emails[1], Status: "disabled"}); err != nil {
				t.Fatal(err)
			}
			errBudget := errors.New("daily budget")
			for i, want := range []struct {
				quota CodeQuota
				err   error
			}{
				{CodeQuota{Remaining: 1, ResendIn: ResendAfter, Signup: tc.want}, nil},
				{CodeQuota{Remaining: 1, ResendIn: ResendAfter}, ErrTooSoon},
				{CodeQuota{}, errBudget}, // given back
				{CodeQuota{Signup: tc.want}, nil},
				{CodeQuota{}, ErrTryTomorrow},
			} {
				if i != 1 {
					clk.advance(ResendAfter)
				}
				sender.budgetFail = nil
				if errors.Is(want.err, errBudget) {
					sender.budgetFail = errBudget
				}
				for _, e := range emails {
					if got, err := s.RequestCode(ctx, e, "", noIP); got != want.quota || !errors.Is(err, want.err) {
						t.Errorf("request %d for %s = %+v, %v; want %+v, %v", i+1, e, got, err, want.quota, want.err)
					}
				}
				if i == 0 {
					var kinds []CodeKind
					for _, c := range sender.codes {
						kinds = append(kinds, c.kind)
					}
					if len(kinds) != len(tc.sent) || kinds[0] != tc.sent[0] || kinds[len(kinds)-1] != tc.sent[len(tc.sent)-1] {
						t.Errorf("sent %v, want %v", kinds, tc.sent)
					}
				}
			}
		})
	}
}

// racingSender finds the budget for new accounts used up only when sending.
type racingSender struct{ *fakeSender }

func (r racingSender) SendCode(ctx context.Context, kind CodeKind, to, code string, id *uuid.UUID, valid time.Duration) error {
	if kind == CodeSignup {
		return ErrSignupLimit
	}
	return r.fakeSender.SendCode(ctx, kind, to, code, id, valid)
}

func TestSignupPausedWhileSending(t *testing.T) {
	ctx := context.Background()
	s, sender, _, _ := newService(t, ModeOpen)
	s.sender = racingSender{sender}
	got, err := s.RequestCode(ctx, "new@qq.com", "", noIP)
	if want := (CodeQuota{Remaining: 1, ResendIn: ResendAfter, Signup: SignupPaused}); err != nil || got != want {
		t.Errorf("RequestCode = %+v, %v; want %+v", got, err, want)
	}
	var codes int
	if err := s.pool.QueryRow(ctx, `SELECT count(*) FROM login_codes`).Scan(&codes); err != nil || codes != 0 {
		t.Errorf("%d unsent codes kept, %v", codes, err)
	}
}

// Domains are checked again when the account is created, and never for an
// account that exists.
func TestVerifyChecksDomain(t *testing.T) {
	ctx := context.Background()
	s, sender, q, _ := newService(t, ModeOpen)
	if _, err := s.RequestCode(ctx, "new@corp.example", "", noIP); err != nil {
		t.Fatal(err)
	}
	_, code := sender.last(t)
	s.cfg.SignupDomains = []string{"qq.com"}
	if _, err := s.Verify(ctx, "new@corp.example", code, "", ""); !errors.Is(err, ErrInvalidCode) {
		t.Errorf("new account of another domain: %v", err)
	}
	if _, err := q.CreateUser(ctx, "member@corp.example"); err != nil {
		t.Fatal(err)
	}
	if _, err := signUp(t, s, sender, "member@corp.example", ""); err != nil {
		t.Errorf("existing account: %v", err)
	}
}

func TestInviteRules(t *testing.T) {
	ctx := context.Background()
	s, _, q, clk := newService(t, ModeOpen)
	s.cfg.SignupDomains = []string{"qq.com"}
	alice, err := q.CreateUser(ctx, "alice@qq.com")
	if err != nil {
		t.Fatal(err)
	}
	joined := func(at time.Time) {
		t.Helper()
		if _, err := s.pool.Exec(ctx, `UPDATE users SET first_login_at = $1, last_login_at = $1 WHERE id = $2`, at, alice.ID); err != nil {
			t.Fatal(err)
		}
	}
	const limit = 5

	joined(clk.now().Add(-InviteMinAge + time.Second))
	if _, _, err := s.Invite(ctx, alice.ID, "bob@qq.com", limit); !errors.Is(err, ErrInviteTooNew) {
		t.Errorf("a second too early: %v, want ErrInviteTooNew", err)
	}
	joined(clk.now().Add(-InviteMinAge))
	if _, quota, err := s.Invite(ctx, alice.ID, "bob@qq.com", limit); err != nil || quota.Used != 1 {
		t.Errorf("after a week: %+v, %v", quota, err)
	}

	// Another domain is refused whether or not the address has an account,
	// and takes no place.
	if _, err := q.CreateUser(ctx, "member@corp.example"); err != nil {
		t.Fatal(err)
	}
	for _, email := range []string{"member@corp.example", "stranger@corp.example"} {
		if _, _, err := s.Invite(ctx, alice.ID, email, limit); !errors.Is(err, ErrInviteDomain) {
			t.Errorf("%s: %v, want ErrInviteDomain", email, err)
		}
	}
	if quota, err := s.InviteQuotaOf(ctx, alice.ID, limit); err != nil || quota.Used != 1 {
		t.Errorf("after refusals: %+v, %v", quota, err)
	}
	if _, err := q.GetUserByEmail(ctx, "stranger@corp.example"); err == nil {
		t.Error("a refused invitation made an account")
	}

	// An invitation from before the list may be repeated.
	if _, err := q.CreateInvite(ctx, db.CreateInviteParams{InviterID: &alice.ID, Email: "early@corp.example"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Invite(ctx, alice.ID, "early@corp.example", limit); err != nil {
		t.Errorf("repeating an earlier invitation: %v", err)
	}

	// Admins are exempt from both.
	joined(clk.now())
	if _, err := q.SetUserRole(ctx, db.SetUserRoleParams{Email: "alice@qq.com", Role: "admin"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Invite(ctx, alice.ID, "stranger@corp.example", 0); err != nil {
		t.Errorf("admin: %v", err)
	}
}

func TestFailedDeliveryMatchesSilentRequest(t *testing.T) {
	ctx := context.Background()
	s, sender, q, clk := newService(t, ModeInvite)
	if _, err := q.CreateUser(ctx, "member@example.com"); err != nil {
		t.Fatal(err)
	}
	const member = "member@example.com"
	const other = "other@example.com"
	askBoth := func(want CodeQuota, wantErr error) {
		t.Helper()
		for _, email := range []string{member, other} {
			got, err := s.RequestCode(ctx, email, "", noIP)
			if got != want || !errors.Is(err, wantErr) {
				t.Errorf("got %+v, %v; want %+v, %v", got, err, want, wantErr)
			}
		}
	}
	askBoth(CodeQuota{Remaining: 1, ResendIn: ResendAfter}, nil)
	_, previous := sender.last(t)
	clk.advance(ResendAfter)
	sender.fail = errors.New("temporary SMTP failure")
	askBoth(CodeQuota{}, nil)
	clk.advance(ResendAfter)
	askBoth(CodeQuota{}, ErrTryTomorrow)
	if _, err := s.Verify(ctx, member, previous, "", ""); err != nil {
		t.Fatalf("previous code after delivery failure: %v", err)
	}
}
