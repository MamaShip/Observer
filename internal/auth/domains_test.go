package auth

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestDomainAllowed(t *testing.T) {
	ctx := context.Background()
	allowed := func(s *Service, email string) bool {
		t.Helper()
		e, err := NormalizeEmail(email)
		if err != nil {
			t.Fatal(err)
		}
		ok, err := s.domainAllowed(ctx, e, s.q.IsSignupDomain)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	managed, _, _, _ := newService(t, ModeOpen)
	managed.cfg.ManagedDomains = true
	for name, s := range map[string]*Service{
		"managed": managed,
		"config":  {cfg: Config{SignupDomains: []string{"qq.com", "vip.qq.com", "gmail.com", "outlook.com"}}},
	} {
		for email, want := range map[string]bool{
			"a@qq.com": true, "a@vip.qq.com": true, "A@Gmail.COM": true, "a+b@outlook.com": true,
			"a@evil-qq.com": false, "a@qq.com.evil.com": false, "a@mail.qq.com": false, "a@example.com": false,
		} {
			if got := allowed(s, email); got != want {
				t.Errorf("%s: domainAllowed(%q) = %v, want %v", name, email, got, want)
			}
		}
	}
	if !allowed(&Service{}, "a@example.com") {
		t.Error("no list should allow every domain")
	}
}

func TestNormalizeDomain(t *testing.T) {
	for in, want := range map[string]string{
		" Corp.Example ": "corp.example", "xn--fiqs8s.cn": "xn--fiqs8s.cn", "a-b.co.uk": "a-b.co.uk",
		"": "", "*": "", "localhost": "", "a@corp.example": "", "@corp.example": "", "-a.com": "", "a..com": "",
		"corp.example.": "", "https://corp.example": "", "公司.cn": "", strings.Repeat("a.", 130) + "com": "",
	} {
		got, err := NormalizeDomain(in)
		if got != want || (want == "") != errors.Is(err, ErrInvalidDomain) {
			t.Errorf("NormalizeDomain(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
}

// Changes to the managed list apply at once, to new accounts and ordinary
// users' invitations only.
func TestManagedDomains(t *testing.T) {
	ctx := context.Background()
	s, sender, q, clk := newService(t, ModeOpen)
	s.cfg.ManagedDomains = true
	admin, err := q.CreateUser(ctx, "admin@qq.com")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.pool.Exec(ctx, `UPDATE users SET role = 'admin' WHERE id = $1`, admin.ID); err != nil {
		t.Fatal(err)
	}
	state := func(email string) SignupState {
		t.Helper()
		got, err := s.RequestCode(ctx, email, "", noIP)
		if err != nil {
			t.Fatal(err)
		}
		return got.Signup
	}

	if got := state("a@corp.example"); got != SignupDomain {
		t.Errorf("before adding: %q", got)
	}
	if name, err := s.AddDomain(ctx, admin.ID, " @Corp.Example "); err != nil || name != "corp.example" {
		t.Fatalf("add = %q, %v", name, err)
	}
	if _, err := s.AddDomain(ctx, admin.ID, "corp.example"); !errors.Is(err, ErrDomainExists) {
		t.Errorf("adding twice: %v", err)
	}
	if _, err := s.AddDomain(ctx, admin.ID, "*"); !errors.Is(err, ErrInvalidDomain) {
		t.Errorf("adding *: %v", err)
	}
	member, err := signUp(t, s, sender, "member@corp.example", "")
	if err != nil {
		t.Fatalf("after adding: %v", err)
	}
	clk.advance(InviteMinAge)
	if _, _, err := s.Invite(ctx, member.User.ID, "friend@corp.example", 5); err != nil {
		t.Errorf("inviting a listed domain: %v", err)
	}
	if got := state("late@corp.example"); got != SignupOpen {
		t.Errorf("after adding: %q", got)
	}
	_, code := sender.last(t)

	if err := s.RemoveDomain(ctx, admin.ID, "Corp.Example"); err != nil {
		t.Fatal(err)
	}
	if err := s.RemoveDomain(ctx, admin.ID, "corp.example"); !errors.Is(err, ErrDomainNotFound) {
		t.Errorf("removing twice: %v", err)
	}
	if _, err := s.Verify(ctx, "late@corp.example", code, "", ""); !errors.Is(err, ErrInvalidCode) {
		t.Errorf("code sent before removal: %v", err)
	}
	if got := state("other@corp.example"); got != SignupDomain {
		t.Errorf("after removing: %q", got)
	}
	if _, err := signUp(t, s, sender, "member@corp.example", ""); err != nil {
		t.Errorf("existing account after removal: %v", err)
	}
	if _, _, err := s.Invite(ctx, member.User.ID, "new@corp.example", 5); !errors.Is(err, ErrInviteDomain) {
		t.Errorf("inviting after removal: %v", err)
	}
	if _, _, err := s.Invite(ctx, admin.ID, "new@corp.example", 0); err != nil {
		t.Errorf("admin inviting after removal: %v", err)
	}

	src, list, err := s.ListDomains(ctx)
	if err != nil || src != DomainsManaged || len(list) != 30 {
		t.Fatalf("list = %s, %d domains, %v", src, len(list), err)
	}
	if d := list[0]; d.Name != "corp.example" || d.Listed || d.Registered != 1 || d.Pending != 2 {
		t.Errorf("unlisted domain with accounts = %+v", d)
	}
	if ex, more := s.SignupDomainExamples(ctx); !more || !slices.Equal(ex, []string{"qq.com", "163.com", "126.com", "gmail.com", "outlook.com"}) {
		t.Errorf("examples = %v, %v", ex, more)
	}

	// An empty list is allowed: nobody signs up by themselves.
	if _, err := s.pool.Exec(ctx, `DELETE FROM signup_domains`); err != nil {
		t.Fatal(err)
	}
	if ex, more := s.SignupDomainExamples(ctx); len(ex) != 0 || more {
		t.Errorf("examples of an empty list = %v, %v", ex, more)
	}
	if got := state("someone@qq.com"); got != SignupDomain {
		t.Errorf("empty list: %q", got)
	}
}

// A removal that has deleted the rows but not committed yet must hold up
// both ways of creating accounts until the new policy is visible.
func TestPendingDomainRemoval(t *testing.T) {
	s, sender, _, clk := newService(t, ModeOpen)
	s.cfg.ManagedDomains = true
	member, err := signUp(t, s, sender, "member@gmail.com", "")
	if err != nil {
		t.Fatal(err)
	}
	clk.advance(InviteMinAge)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if _, err := s.RequestCode(ctx, "new@qq.com", "", noIP); err != nil {
		t.Fatal(err)
	}
	_, code := sender.last(t)

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())
	if _, err := tx.Exec(ctx, `DELETE FROM signup_domains WHERE domain IN ('qq.com', '163.com')`); err != nil {
		t.Fatal(err)
	}
	verify, invite := make(chan error, 1), make(chan error, 1)
	go func() {
		_, err := s.Verify(ctx, "new@qq.com", code, "", "")
		verify <- err
	}()
	go func() {
		_, _, err := s.Invite(ctx, member.User.ID, "friend@163.com", 5)
		invite <- err
	}()
	// Wait for both transactions to reach the deleted rows, regardless of
	// how long the scheduler takes to start them.
	for {
		var waiting int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM pg_locks
			WHERE transactionid = pg_current_xact_id()::xid AND NOT granted`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting == 2 {
			break
		}
		select {
		case err := <-verify:
			t.Fatalf("verification finished during removal: %v", err)
		case err := <-invite:
			t.Fatalf("invitation finished during removal: %v", err)
		case <-time.After(5 * time.Millisecond):
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-verify; !errors.Is(err, ErrInvalidCode) {
		t.Errorf("verification after removal: %v", err)
	}
	if err := <-invite; !errors.Is(err, ErrInviteDomain) {
		t.Errorf("invitation after removal: %v", err)
	}
}

// A list fixed by the configuration is shown but cannot be changed.
func TestFixedDomains(t *testing.T) {
	ctx := context.Background()
	s, _, q, _ := newService(t, ModeOpen)
	u, err := q.CreateUser(ctx, "a@corp.example")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		domains []string
		source  DomainSource
		want    []Domain
	}{
		{nil, DomainsAny, []Domain{{Name: "corp.example", Pending: 1}}},
		{[]string{"qq.com", "corp.example"}, DomainsConfig, []Domain{{Name: "qq.com", Listed: true}, {Name: "corp.example", Listed: true, Pending: 1}}},
	} {
		s.cfg.SignupDomains = tc.domains
		if src, got, err := s.ListDomains(ctx); err != nil || src != tc.source || !slices.Equal(got, tc.want) {
			t.Errorf("list = %s, %+v, %v; want %s, %+v", src, got, err, tc.source, tc.want)
		}
		if _, err := s.AddDomain(ctx, u.ID, "new.example"); !errors.Is(err, ErrDomainsFixed) {
			t.Errorf("%s: add: %v", tc.source, err)
		}
		if err := s.RemoveDomain(ctx, u.ID, "qq.com"); !errors.Is(err, ErrDomainsFixed) {
			t.Errorf("%s: remove: %v", tc.source, err)
		}
	}
}

func TestMailboxKey(t *testing.T) {
	for in, want := range map[string]string{
		"a@qq.com": "a@qq.com", "a+1@qq.com": "a@qq.com", "a.b+x+y@outlook.com": "a.b@outlook.com",
		"a.b.c+x@gmail.com": "abc@gmail.com", "a.b@googlemail.com": "ab@gmail.com", "+x@example.com": "+x@example.com",
	} {
		if got := mailboxKey(in); got != want {
			t.Errorf("mailboxKey(%q) = %q, want %q", in, got, want)
		}
	}
}

// Aliases share the daily limit. A local refusal gives the claim back
// whichever alias asked.
func TestAliasesShareDailyLimit(t *testing.T) {
	ctx := context.Background()
	s, sender, _, clk := newService(t, ModeOpen)
	sender.budgetFail = errors.New("daily budget")
	if _, err := s.RequestCode(ctx, "someone+0@gmail.com", "", ip); err == nil {
		t.Fatal("budget refusal not reported")
	}
	sender.budgetFail = nil
	clk.advance(ResendAfter)
	if q, err := s.RequestCode(ctx, "some.one+1@gmail.com", "", ip); err != nil || q.Remaining != 1 {
		t.Fatalf("first alias: %+v, %v", q, err)
	}
	if to, _ := sender.last(t); to != "some.one+1@gmail.com" {
		t.Errorf("sent to %q, want the address as typed", to)
	}
	if _, err := s.RequestCode(ctx, "someone@googlemail.com", "", ip); !errors.Is(err, ErrTooSoon) {
		t.Errorf("another alias at once: %v, want ErrTooSoon", err)
	}
	clk.advance(ResendAfter)
	if _, err := s.RequestCode(ctx, "someone+2@gmail.com", "", ip); err != nil {
		t.Fatal(err)
	}
	clk.advance(ResendAfter)
	if _, err := s.RequestCode(ctx, "someone@gmail.com", "", ip); !errors.Is(err, ErrTryTomorrow) {
		t.Errorf("third alias: %v, want ErrTryTomorrow", err)
	}
}

func TestIPLimiter(t *testing.T) {
	l := newIPLimiter(2)
	day := time.Date(2026, 11, 20, 15, 0, 0, 0, time.UTC) // 23:00 in Beijing
	a := netip.MustParseAddr("2001:db8:1:2::1")
	for i, tc := range []struct {
		ip   string
		at   time.Time
		want bool
	}{
		{"2001:db8:1:2::1", day, true},
		{"2001:db8:1:2:ffff::9", day, true}, // the same /64
		{"2001:db8:1:2::3", day, false},
		{"2001:db8:1:3::1", day, true}, // another one
		{"203.0.113.7", day, true},
		{"203.0.113.8", day, true},
		{"203.0.113.7", day, true},
		{"203.0.113.7", day.Add(59 * time.Minute), false},
		{"203.0.113.7", day.Add(time.Hour), true}, // midnight in Beijing
	} {
		if got := l.allow(netip.MustParseAddr(tc.ip), tc.at); got != tc.want {
			t.Errorf("step %d: allow(%s) = %v, want %v", i, tc.ip, got, tc.want)
		}
	}
	// Full: start over rather than grow without bound.
	for i := range maxTrackedIPs + 5 {
		l.allow(netip.AddrFrom4([4]byte{10, byte(i >> 16), byte(i >> 8), byte(i)}), day)
	}
	if len(l.count) > maxTrackedIPs {
		t.Errorf("%d addresses tracked, want at most %d", len(l.count), maxTrackedIPs)
	}
	if !l.allow(a, day) {
		t.Error("limiter closed when full")
	}
}
