package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/MamaShip/Observer/internal/api"
	"github.com/MamaShip/Observer/internal/auth"
	"github.com/MamaShip/Observer/internal/config"
	"github.com/MamaShip/Observer/internal/mail"
	"github.com/MamaShip/Observer/internal/store/storetest"
)

// Admins see how many accounts each mailbox domain has, and change which
// domains may sign up.
func TestAdminSignupDomains(t *testing.T) {
	ctx := context.Background()
	cfg := config.Config{
		DatabaseURL: storetest.EmptyDB(t), DBMaxConns: 4, BlobDir: t.TempDir(), WatchDays: 60, FetchMinInterval: time.Second,
		BaseURL: "http://" + site, SnapBaseURL: "http://" + snap, RegistrationMode: auth.ModeOpen,
		ManagedSignupDomains: true, DailyEmailLimit: 100,
	}
	open := func() *App {
		t.Helper()
		a, err := New(ctx, cfg, storetest.Logger(), "test", Overrides{Mailer: mail.NewMemory(nil)})
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	a := open()
	defer func() { a.Close() }()
	if _, err := a.pool.Exec(ctx, `INSERT INTO users (email, role, status, first_login_at) VALUES
		('ops@qq.com', 'admin', 'active', now()), ('off@qq.com', 'user', 'disabled', now()), ('user@163.com', 'user', 'active', now()),
		('member@corp.example', 'user', 'active', now()), ('invited@corp.example', 'user', 'active', NULL),
		('x@mail.corp.example', 'user', 'active', now()), ('x@corp.example.net', 'user', 'active', now())`); err != nil {
		t.Fatal(err)
	}
	token := func(email string) string {
		t.Helper()
		s, err := a.Auth.IssueSession(ctx, email, "test")
		if err != nil {
			t.Fatal(err)
		}
		return s.Token
	}
	ops, user := token("ops@qq.com"), token("user@163.com")
	do := func(token, method, path, body string, status int, out any) string {
		t.Helper()
		req := httptest.NewRequest(method, cfg.BaseURL+api.Prefix+path, strings.NewReader(body))
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		a.Handler().ServeHTTP(rec, req)
		if rec.Code != status {
			t.Fatalf("%s %s %s: %d %s, want %d", method, path, body, rec.Code, rec.Body, status)
		}
		if out != nil {
			if err := json.Unmarshal(rec.Body.Bytes(), out); err != nil {
				t.Fatal(err)
			}
		}
		return rec.Body.String()
	}
	const path = "/admin/signup-domains"
	type list struct {
		Source string             `json:"source"`
		Items  []api.SignupDomain `json:"items"`
	}
	get := func() (string, map[string]api.SignupDomain) {
		t.Helper()
		var l list
		do(ops, http.MethodGet, path, "", http.StatusOK, &l)
		m := map[string]api.SignupDomain{}
		for _, d := range l.Items {
			m[d.Domain] = d
		}
		return l.Source, m
	}

	do("", http.MethodGet, path, "", http.StatusUnauthorized, nil)
	do(user, http.MethodGet, path, "", http.StatusForbidden, nil)
	do(user, http.MethodPost, path, `{"domain":"corp.example"}`, http.StatusForbidden, nil)
	do(user, http.MethodDelete, path+"/qq.com", "", http.StatusForbidden, nil)

	src, m := get()
	if src != "managed" || len(m) != 32 {
		t.Errorf("%s, %d domains; want managed, 32", src, len(m))
	}
	if d := m["qq.com"]; !d.Listed || d.Registered != 2 || d.Pending != 0 || d.AddedAt == nil || d.AddedBy != "" {
		t.Errorf("qq.com = %+v", d)
	}
	if d := m["corp.example"]; d.Listed || d.Registered != 1 || d.Pending != 1 {
		t.Errorf("corp.example = %+v", d)
	}
	var users struct {
		Items []api.AdminUser `json:"items"`
	}
	do(ops, http.MethodGet, "/admin/users?domain=Corp.example", "", http.StatusOK, &users)
	if len(users.Items) != 2 {
		t.Errorf("accounts at corp.example = %+v", users.Items)
	}

	// Member and stranger get the same answer, before and after.
	ask := func(domain, want string) {
		t.Helper()
		x := do("", http.MethodPost, "/auth/code", `{"email":"member@`+domain+`"}`, http.StatusAccepted, nil)
		y := do("", http.MethodPost, "/auth/code", `{"email":"stranger@`+domain+`"}`, http.StatusAccepted, nil)
		if x != y || !strings.Contains(x, want) {
			t.Errorf("answers for %s differ or lack %q:\n%s\n%s", domain, want, x, y)
		}
		if _, err := a.pool.Exec(ctx, `DELETE FROM login_requests`); err != nil {
			t.Fatal(err)
		}
	}
	ask("corp.example", `"signup":"domain"`)
	var added api.SignupDomain
	do(ops, http.MethodPost, path, `{"domain":"@Corp.Example"}`, http.StatusCreated, &added)
	if added.Domain != "corp.example" || !added.Listed || added.Registered != 1 || added.AddedBy != "ops@qq.com" || added.AddedAt == nil {
		t.Errorf("added = %+v", added)
	}
	ask("corp.example", `"signup":"open"`)
	do(ops, http.MethodPost, path, `{"domain":"corp.example"}`, http.StatusConflict, nil)
	do(ops, http.MethodPost, path, `{"domain":"nope"}`, http.StatusUnprocessableEntity, nil)
	do(ops, http.MethodDelete, path+"/corp.example", "", http.StatusNoContent, nil)
	do(ops, http.MethodDelete, path+"/corp.example", "", http.StatusNotFound, nil)
	ask("corp.example", `"signup":"domain"`)

	// Emptied: the hint has no domain to suggest.
	if _, err := a.pool.Exec(ctx, `DELETE FROM signup_domains`); err != nil {
		t.Fatal(err)
	}
	ask("corp.example", "暂不支持直接注册，请联系管理员邀请")

	// The server's configuration wins, and the console cannot change it.
	a.Close()
	cfg.ManagedSignupDomains, cfg.SignupEmailDomains = false, []string{"corp.example"}
	a = open()
	if src, m = get(); src != "config" || !m["corp.example"].Listed || m["qq.com"].Listed || m["corp.example"].AddedAt != nil {
		t.Errorf("fixed list = %s, %+v", src, m)
	}
	do(ops, http.MethodPost, path, `{"domain":"new.example"}`, http.StatusConflict, nil)
	do(ops, http.MethodDelete, path+"/corp.example", "", http.StatusConflict, nil)
}
