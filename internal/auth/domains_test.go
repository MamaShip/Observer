package auth

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"testing"
	"time"
)

func TestDomainAllowed(t *testing.T) {
	s := &Service{cfg: Config{SignupDomains: DefaultSignupDomains}}
	for email, want := range map[string]bool{
		"a@qq.com": true, "a@vip.qq.com": true, "A@Gmail.COM": true, "a+b@outlook.com": true,
		"a@evil-qq.com": false, "a@qq.com.evil.com": false, "a@mail.qq.com": false, "a@example.com": false,
	} {
		e, err := NormalizeEmail(email)
		if err != nil {
			t.Fatal(err)
		}
		if got := s.domainAllowed(e); got != want {
			t.Errorf("domainAllowed(%q) = %v, want %v", email, got, want)
		}
	}
	if !(&Service{}).domainAllowed("a@example.com") {
		t.Error("no list should allow every domain")
	}
	if (&Service{cfg: Config{SignupDomains: []string{}}}).domainAllowed("a@qq.com") {
		t.Error("an empty list should allow none")
	}
	if d := slices.Compact(slices.Sorted(slices.Values(DefaultSignupDomains))); len(d) != len(DefaultSignupDomains) {
		t.Error("DefaultSignupDomains has duplicates")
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
