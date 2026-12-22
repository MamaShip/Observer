package app

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/MamaShip/Observer/internal/api"
	"github.com/MamaShip/Observer/internal/auth"
	"github.com/MamaShip/Observer/internal/config"
	"github.com/MamaShip/Observer/internal/mail"
	"github.com/MamaShip/Observer/internal/store/storetest"
	"github.com/MamaShip/Observer/internal/watch"
	"github.com/MamaShip/Observer/internal/watch/watchtest"
)

var inviteRe = regexp.MustCompile(`/invite#t=([\w-]+)`)

// Opening registration on a running site: invitations made before go on
// working, listed domains sign up by themselves within the day's budget, and
// the answers do not tell who has an account.
func TestOpenRegistration(t *testing.T) {
	web := watchtest.NewWeb()
	mailer := mail.NewMemory(nil)
	cfg := config.Config{
		DatabaseURL: storetest.EmptyDB(t), DBMaxConns: 8, BlobDir: t.TempDir(),
		WatchDays: 60, FetchMinInterval: time.Second,
		BaseURL: "http://" + site, SnapBaseURL: "http://" + snap, SigningKey: strings.Repeat("s", 32),
		RegistrationMode: auth.ModeInvite, SignupEmailDomains: auth.DefaultSignupDomains, ServiceName: "折光观察者",
		DailyEmailLimit: 10, MonthlyEmailLimit: 20, // 3 for new accounts, 3 for links, 2 for invitations
		MaxOpenWatches: 50, MaxDailySubmissions: 30, MonthlyInviteLimit: 5, TrustProxyHeaders: true,
	}
	start := func() (a *App, addr string, stop func()) {
		ctx, cancel := context.WithCancel(context.Background())
		a, err := New(ctx, cfg, storetest.Logger(), "test", Overrides{
			NewSession: func() watch.Session { return web.Session() }, Mailer: mailer,
		})
		if err != nil {
			t.Fatal(err)
		}
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- a.Run(ctx, ln) }()
		return a, ln.Addr().String(), func() {
			cancel()
			if err := <-done; err != nil {
				t.Errorf("Run: %v", err)
			}
			a.Close()
		}
	}

	// Invite mode, as before.
	a, addr, stop := start()
	if _, err := a.pool.Exec(context.Background(), `INSERT INTO users (email, role, created_at) VALUES
		('ops@corp.example', 'admin', now()), ('old@qq.com', 'user', now() - interval '8 days'),
		('member@corp.example', 'user', now()), ('member@qq.com', 'user', now())`); err != nil {
		t.Fatal(err)
	}
	ops := &client{t: t, addr: addr}
	ops.login(mailer, "ops@corp.example")
	var link api.InviteLink
	ops.api(http.MethodPost, "/admin/invite-links", map[string]any{"max_uses": 1, "valid_hours": 24}, http.StatusCreated, &link)
	ops.api(http.MethodPost, "/invites", map[string]string{"email": "guest@school.example"}, http.StatusCreated, nil)
	var inviteToken string
	for deadline := time.Now().Add(15 * time.Second); inviteToken == ""; time.Sleep(50 * time.Millisecond) {
		for _, m := range mailer.Sent() {
			if f := inviteRe.FindStringSubmatch(m.Text); m.To == "guest@school.example" && f != nil {
				inviteToken = f[1]
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("invitation not emailed")
		}
	}
	stop()

	// Registration opens.
	cfg.RegistrationMode = auth.ModeOpen
	a, addr, stop = start()
	defer func() { stop() }()
	visitor := &client{t: t, addr: addr}
	visitor.joinWith(mailer, "reader@school.example", link.URL[strings.Index(link.URL, "#t=")+3:])
	(&client{t: t, addr: addr}).api(http.MethodPost, "/auth/accept-invite", map[string]string{"token": inviteToken}, http.StatusOK, nil)

	// Another domain: member and stranger get the same answer, and only the
	// member a code.
	ask := func(email string) string {
		t.Helper()
		resp, b := visitor.do(http.MethodPost, site, api.Prefix+"/auth/code", map[string]string{"email": email})
		return fmt.Sprint(resp.StatusCode, " ", string(b))
	}
	alike := func(member, stranger, state, text string) {
		t.Helper()
		before := len(mailer.Sent())
		x, y := ask(member), ask(stranger)
		if x != y || !strings.HasPrefix(x, "202 ") || !strings.Contains(x, `"signup":"`+state+`"`) || !strings.Contains(x, text) {
			t.Errorf("answers differ or lack %q:\n%s\n%s", text, x, y)
		}
		if n := len(mailer.Sent()) - before; n != 1 || mailer.Sent()[before].To != member {
			t.Errorf("%s: %d emails sent, want only the member's", state, n)
		}
	}
	alike("member@corp.example", "stranger@corp.example", "domain", "qq.com、163.com、126.com、gmail.com、outlook.com 等邮箱，或联系管理员邀请")

	// New accounts, until the day's budget for them is used up.
	fresh := &client{t: t, addr: addr}
	fresh.login(mailer, "new1@qq.com")
	for _, e := range []string{"new2@qq.com", "new3@qq.com"} {
		if got := ask(e); !strings.Contains(got, `"signup":"open"`) {
			t.Errorf("%s: %s", e, got)
		}
	}
	alike("member@qq.com", "new4@qq.com", "paused", "今天的新注册名额已满")

	// Inviting: not in the first week, then only listed domains.
	var invs api.Invitations
	fresh.api(http.MethodGet, "/invites", nil, http.StatusOK, &invs)
	if !invs.CanInvite || invs.InviteFrom == nil || time.Until(*invs.InviteFrom) < 6*24*time.Hour {
		t.Errorf("new account's invitations = %+v", invs)
	}
	refused := func(email string, status int, text string) {
		t.Helper()
		resp, b := fresh.do(http.MethodPost, site, api.Prefix+"/invites", map[string]string{"email": email})
		if resp.StatusCode != status || !strings.Contains(string(b), text) {
			t.Errorf("inviting %s: %d %s", email, resp.StatusCode, b)
		}
	}
	refused("friend@qq.com", http.StatusForbidden, "首次登录满 7 天")
	if _, err := a.pool.Exec(context.Background(), `UPDATE users SET first_login_at = first_login_at - interval '8 days' WHERE email = 'new1@qq.com'`); err != nil {
		t.Fatal(err)
	}
	refused("friend@corp.example", http.StatusUnprocessableEntity, "联系管理员邀请")
	fresh.api(http.MethodPost, "/invites", map[string]string{"email": "friend@qq.com"}, http.StatusCreated, nil)
	invs = api.Invitations{}
	fresh.api(http.MethodGet, "/invites", nil, http.StatusOK, &invs)
	if invs.InviteFrom != nil || invs.UsedThisMonth != 1 {
		t.Errorf("after a week = %+v", invs)
	}
}

// A provider can reject mail even though the local counter has room.
// Compare the complete HTTP answers and the following request's quota.
func TestCodeProviderQuota(t *testing.T) {
	ctx := context.Background()
	mailer := mail.NewMemory(nil)
	mailer.FailWith(mail.ErrQuota)
	cfg := config.Config{
		DatabaseURL: storetest.EmptyDB(t), DBMaxConns: 4, BlobDir: t.TempDir(), WatchDays: 60, FetchMinInterval: time.Second,
		BaseURL: "http://" + site, SnapBaseURL: "http://" + snap, RegistrationMode: auth.ModeOpen,
		SignupEmailDomains: []string{"qq.com"}, DailyEmailLimit: 10,
	}
	a, err := New(ctx, cfg, storetest.Logger(), "test", Overrides{Mailer: mailer})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if _, err := a.pool.Exec(ctx, `INSERT INTO users (email) VALUES ('member@corp.example'), ('member@qq.com');
		INSERT INTO email_log (kind, to_email, subject, status, sent_at)
		SELECT 'signup', 'test@qq.com', 'test', 'sent', now() FROM generate_series(1, 3)`); err != nil {
		t.Fatal(err)
	}
	ask := func(email string) string {
		t.Helper()
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, cfg.BaseURL+api.Prefix+"/auth/code", strings.NewReader(fmt.Sprintf(`{"email":%q}`, email)))
		req.Header.Set("Content-Type", "application/json")
		a.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusAccepted {
			t.Fatalf("code request: %d %s", rec.Code, rec.Body)
		}
		return rec.Body.String()
	}
	for _, remaining := range []int{1, 0} {
		for domain, state := range map[string]string{"corp.example": "domain", "qq.com": "paused"} {
			x, y := ask("member@"+domain), ask("other@"+domain)
			if x != y || !strings.Contains(x, `"signup":"`+state+`"`) || !strings.Contains(x, fmt.Sprintf(`"remaining":%d`, remaining)) {
				t.Errorf("provider failure in %s: %s vs %s", state, x, y)
			}
		}
		if _, err := a.pool.Exec(ctx, `UPDATE login_requests SET last_at = last_at - interval '2 minutes'`); err != nil {
			t.Fatal(err)
		}
	}
	var failed, codes int
	if err := a.pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM email_log WHERE status='failed'), (SELECT count(*) FROM login_codes)`).Scan(&failed, &codes); err != nil || failed != 4 || codes != 0 {
		t.Errorf("provider errors: %d failures, %d unsent codes, %v", failed, codes, err)
	}
}
