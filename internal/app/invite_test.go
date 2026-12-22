package app

import (
	"context"
	"net"
	"net/http"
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

// Invitations in invite mode: a user invites within a monthly allowance,
// the invitee can log in, and the admin console shows who invited whom.
func TestInvitations(t *testing.T) {
	web := watchtest.NewWeb()
	mailer := mail.NewMemory(nil)
	cfg := config.Config{
		DatabaseURL: storetest.EmptyDB(t), DBMaxConns: 8, BlobDir: t.TempDir(),
		WatchDays: 60, FetchMinInterval: time.Second,
		BaseURL: "http://" + site, SnapBaseURL: "http://" + snap, SigningKey: strings.Repeat("s", 32),
		RegistrationMode: auth.ModeInvite, ServiceName: "折光观察者", DailyEmailLimit: 100, MonthlyEmailLimit: 20,
		MaxOpenWatches: 50, MaxDailySubmissions: 30, MonthlyInviteLimit: 2,
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	a, err := New(ctx, cfg, storetest.Logger(), "test", Overrides{
		NewSession: func() watch.Session { return web.Session() }, Mailer: mailer,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx, ln) }()

	if _, err := a.pool.Exec(ctx, `INSERT INTO users (email, role, first_login_at) VALUES
		('alice@example.com', 'user', now() - interval '8 days'), ('member@example.com', 'user', NULL), ('ops@example.com', 'admin', NULL)`); err != nil {
		t.Fatal(err)
	}
	alice := &client{t: t, addr: ln.Addr().String()}
	alice.login(mailer, "alice@example.com")

	var invs api.Invitations
	alice.api(http.MethodGet, "/invites", nil, 200, &invs)
	if !invs.CanInvite || invs.MonthlyLimit != 2 || invs.UsedThisMonth != 0 || len(invs.Items) != 0 {
		t.Errorf("before = %+v", invs)
	}
	type answer struct {
		Invitation    api.Invitation `json:"invitation"`
		UsedThisMonth int            `json:"used_this_month"`
		MonthlyLimit  int            `json:"monthly_limit"`
	}
	var got answer
	alice.api(http.MethodPost, "/invites", map[string]string{"email": "Bob@Example.com"}, http.StatusCreated, &got)
	if got.Invitation.Email != "bob@example.com" || got.UsedThisMonth != 1 || got.MonthlyLimit != 2 {
		t.Errorf("invite = %+v", got)
	}
	alice.api(http.MethodPost, "/invites", map[string]string{"email": "alice@example.com"}, http.StatusUnprocessableEntity, nil)
	// An address that already has an account gets the same answer.
	alice.api(http.MethodPost, "/invites", map[string]string{"email": "member@example.com"}, http.StatusCreated, &got)
	if got.Invitation.Email != "member@example.com" || got.UsedThisMonth != 2 {
		t.Errorf("existing account = %+v", got)
	}
	alice.api(http.MethodPost, "/invites", map[string]string{"email": "carol@example.com"}, http.StatusTooManyRequests, nil)
	alice.api(http.MethodPost, "/invites", map[string]string{"email": "bob@example.com"}, http.StatusCreated, &got) // a repeat is free
	alice.api(http.MethodGet, "/invites", nil, 200, &invs)
	if invs.UsedThisMonth != 2 || len(invs.Items) != 2 || invs.Items[0].Email != "member@example.com" {
		t.Errorf("after = %+v", invs)
	}

	// Bob can log in now; Carol cannot.
	bob := &client{t: t, addr: alice.addr}
	token := awaitInviteEmail(t, mailer, "bob@example.com")
	resp, _ := bob.do(http.MethodPost, site, api.Prefix+"/auth/accept-invite", map[string]string{"token": token})
	if resp.StatusCode != http.StatusOK || len(resp.Cookies()) != 1 || !resp.Cookies()[0].HttpOnly || !resp.Cookies()[0].Secure {
		t.Fatalf("accepting invitation: status %d, session cookie missing or insecure", resp.StatusCode)
	}
	bob.cookie = resp.Cookies()[0].Value
	var me api.Me
	bob.api(http.MethodGet, "/me", nil, 200, &me)
	if me.Email != "bob@example.com" {
		t.Fatalf("accepted as %s", me.Email)
	}
	bob.api(http.MethodPost, "/auth/accept-invite", map[string]string{"token": token}, http.StatusGone, nil)
	awaitInviteEmail(t, mailer, "member@example.com")
	before := len(mailer.Sent())
	(&client{t: t, addr: alice.addr}).api(http.MethodPost, "/auth/code", map[string]string{"email": "carol@example.com"}, http.StatusAccepted, nil)
	if len(mailer.Sent()) != before {
		t.Error("an address nobody invited got a login code")
	}

	// The admin console: who invited whom. Admins invite without a limit.
	ops := &client{t: t, addr: alice.addr}
	ops.login(mailer, "ops@example.com")
	ops.api(http.MethodGet, "/invites", nil, 200, &invs)
	if !invs.CanInvite || invs.MonthlyLimit != 0 {
		t.Errorf("admin's allowance = %+v", invs)
	}
	var users struct {
		Items []api.AdminUser `json:"items"`
	}
	ops.api(http.MethodGet, "/admin/users?search=alice", nil, 200, &users)
	if len(users.Items) != 1 || users.Items[0].Invitees != 1 || users.Items[0].InvitesThisMonth != 2 || users.Items[0].Invited {
		t.Fatalf("alice = %+v", users.Items)
	}
	aliceID := users.Items[0].ID
	users.Items = nil
	ops.api(http.MethodGet, "/admin/users?invited_by="+aliceID.String(), nil, 200, &users)
	if len(users.Items) != 1 || users.Items[0].Email != "bob@example.com" || !users.Items[0].Invited ||
		users.Items[0].InvitedBy != "alice@example.com" || users.Items[0].InvitedByID == nil || *users.Items[0].InvitedByID != aliceID {
		t.Errorf("alice's invitees = %+v", users.Items)
	}
	ops.api(http.MethodGet, "/admin/users?invited_by=nope", nil, http.StatusBadRequest, nil)
	ops.api(http.MethodPost, "/admin/users", map[string]string{"email": "dave@example.com"}, http.StatusCreated, nil)
	awaitInviteEmail(t, mailer, "dave@example.com")
	users.Items = nil
	ops.api(http.MethodGet, "/admin/users?search=dave", nil, 200, &users)
	if len(users.Items) != 1 || users.Items[0].InvitedBy != "ops@example.com" {
		t.Fatalf("admin's invitee = %+v", users.Items)
	}

	// Bob has logged in, so his invitation is accepted and stays; the one to
	// the existing account is pending and can be withdrawn. Its email was
	// queued, so its place stays used.
	alice.api(http.MethodGet, "/invites", nil, 200, &invs)
	status := map[string]api.Invitation{}
	for _, i := range invs.Items {
		status[i.Email] = i
	}
	if status["bob@example.com"].Status != "accepted" || status["member@example.com"].Status != "pending" {
		t.Errorf("statuses = %+v", invs.Items)
	}
	alice.api(http.MethodDelete, "/invites/"+status["bob@example.com"].ID.String(), nil, http.StatusConflict, nil)
	ops.api(http.MethodDelete, "/invites/"+status["member@example.com"].ID.String(), nil, http.StatusNotFound, nil)
	alice.api(http.MethodDelete, "/invites/"+status["member@example.com"].ID.String(), nil, http.StatusNoContent, nil)
	invs.Items = nil
	alice.api(http.MethodGet, "/invites", nil, 200, &invs)
	if invs.UsedThisMonth != 2 || len(invs.Items) != 1 {
		t.Errorf("after revoking = %+v", invs)
	}
	users.Items = nil
	ops.api(http.MethodGet, "/admin/users?search=alice", nil, 200, &users)
	if len(users.Items) != 1 || users.Items[0].InvitesThisMonth != 2 {
		t.Errorf("alice after revoking = %+v", users.Items)
	}

	// Alice deletes her account: Bob is still marked as invited, by nobody
	// who still exists.
	alice.api(http.MethodDelete, "/me", nil, http.StatusNoContent, nil)
	users.Items = nil // fields absent from a response keep their old values
	ops.api(http.MethodGet, "/admin/users?search=bob", nil, 200, &users)
	if len(users.Items) != 1 || !users.Items[0].Invited || users.Items[0].InvitedBy != "" || users.Items[0].InvitedByID != nil {
		t.Errorf("bob after alice left = %+v", users.Items)
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run: %v", err)
	}
}

func awaitInviteEmail(t *testing.T, mailer *mail.Memory, to string) string {
	t.Helper()
	link := regexp.MustCompile(regexp.QuoteMeta("http://"+site+"/invite#t=") + `([A-Za-z0-9_-]{43})`)
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		for _, m := range mailer.Sent() {
			if m.To != to {
				continue
			}
			match := link.FindStringSubmatch(m.Text)
			if match != nil && strings.Contains(m.HTML, `href="`+match[0]+`"`) {
				return match[1]
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("no matching HTML and text invitation for %s", to)
	return ""
}
