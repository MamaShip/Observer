// Package auth verifies email ownership with login codes and registration
// invitations, and issues sessions (docs/design.md §6.1).
// Session tokens are 256-bit random values; only their sha256 is stored.
package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"net/mail"
	"net/netip"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/MamaShip/Observer/internal/store/db"
)

// Registration modes.
const (
	ModeOpen   = "open"   // anyone can sign up by logging in
	ModeInvite = "invite" // only provisioned accounts can log in; others need an invitation link
)

// Lifetimes and limits.
const (
	CodeTTL           = 10 * time.Minute
	CodesPerDay       = 2 // per address and Beijing calendar day
	ResendAfter       = 60 * time.Second
	codeAttempts      = 5 // guesses per code
	SessionTTL        = 60 * 24 * time.Hour
	sessionTouchEvery = time.Hour
	codesPerIPPerDay  = 10 // Beijing calendar day; IPv6 counts by /64
)

// Beijing is where "today" is counted for the daily code limit; users are
// told to try again tomorrow, which should mean after their midnight.
var Beijing = time.FixedZone("UTC+8", 8*60*60)

// CookieName is the session cookie. The __Host- prefix makes browsers
// require Secure, Path=/ and no Domain, so subdomains cannot set or read it.
const CookieName = "__Host-session"

// Errors.
var (
	ErrInvalidEmail = errors.New("invalid email address")
	ErrRateLimited  = errors.New("too many login requests from this network address today")
	ErrTooSoon      = errors.New("a code was requested less than a minute ago")
	ErrTryTomorrow  = errors.New("no more codes for this email today")
	ErrInvalidCode  = errors.New("login code is wrong, expired or already used")
	ErrDisabled     = errors.New("account disabled")
	ErrNoSession    = errors.New("not logged in")
)

// CodeKind says which daily budget a login code is sent from (docs/design.md §5.6).
type CodeKind string

// Kinds of login code.
const (
	CodeLogin  CodeKind = "login"  // to an address with an account
	CodeJoin   CodeKind = "join"   // through a public invitation link, account or not
	CodeSignup CodeKind = "signup" // to an address without an account, in open mode
)

// ErrSignupLimit is the MailSender's answer when today's budget for
// CodeSignup is used up; other email still goes out.
var ErrSignupLimit = errors.New("daily email budget for new accounts reached")

// ErrCodeDelivery marks a transport failure after the local budget check.
// Only actual deliveries can fail this way, so it must stay private.
var ErrCodeDelivery = errors.New("code delivery failed")

// MailSender delivers credentials to their intended mailbox.
type MailSender interface {
	SendCode(ctx context.Context, kind CodeKind, to, code string, userID *uuid.UUID, valid time.Duration) error
	// CheckCodeBudget returns the error SendCode would return now for
	// today's budget being used up, or nil.
	CheckCodeBudget(ctx context.Context, kind CodeKind) error
	SendInvite(ctx context.Context, to, token string, valid time.Duration) error
}

// Config configures the service.
type Config struct {
	Mode string
	// ManagedDomains: the mailbox domains that may sign up without an
	// admin's invitation are those in the database (AddDomain), and
	// SignupDomains is unused.
	ManagedDomains bool
	// SignupDomains fixes these domains instead (SIGNUP_EMAIL_DOMAINS), in
	// lower case; nil means any.
	SignupDomains []string
	// LinkKey signs public invitation links (SIGNING_KEY). Without it a
	// random key is used, and links stop working after a restart.
	LinkKey []byte
}

// Service implements login and sessions.
type Service struct {
	pool    *pgxpool.Pool
	q       *db.Queries
	sender  MailSender
	cfg     Config
	log     *slog.Logger
	now     func() time.Time
	jobs    JobInserter
	ips     *ipLimiter
	linkKey []byte
}

// New builds the service.
func New(pool *pgxpool.Pool, sender MailSender, cfg Config, log *slog.Logger) *Service {
	secret := cfg.LinkKey
	if len(secret) == 0 {
		secret = make([]byte, 32)
		_, _ = rand.Read(secret) // never fails
	}
	return &Service{
		pool: pool, q: db.New(pool), sender: sender, cfg: cfg, log: log.With("component", "auth"), now: time.Now,
		ips:     newIPLimiter(codesPerIPPerDay),
		linkKey: deriveLinkKey(secret),
	}
}

// NormalizeEmail validates an address and returns its canonical form.
func NormalizeEmail(s string) (string, error) {
	s = strings.TrimSpace(s)
	a, err := mail.ParseAddress(s)
	if err != nil || a.Address != s || a.Name != "" || len(s) > 254 || !strings.Contains(s[strings.LastIndex(s, "@"):], ".") {
		return "", ErrInvalidEmail
	}
	return strings.ToLower(s), nil
}

// CodeQuota is what the login page shows after a request.
type CodeQuota struct {
	Remaining int           // codes this address can still request today
	ResendIn  time.Duration // wait before requesting another; 0 if none left
	// Signup says what an address without an account can expect in open
	// mode; empty in invite mode and through an invitation link. It depends
	// only on the address's domain and the day's budget, never on whether
	// the address has an account.
	Signup SignupState
}

// SignupState is whether new accounts are being opened for an address's domain.
type SignupState string

// Signup states. In the last two only addresses with an account get a code.
const (
	SignupOpen   SignupState = "open"
	SignupDomain SignupState = "domain" // the domain may not sign up by itself
	SignupPaused SignupState = "paused" // today's budget for new accounts is used up
)

// signupState is the state for a request without an invitation link.
func (s *Service) signupState(ctx context.Context, email string) (SignupState, error) {
	if s.cfg.Mode != ModeOpen {
		return "", nil
	}
	allowed, err := s.domainAllowed(ctx, email, s.q.IsSignupDomain)
	if err != nil {
		return "", err
	}
	if !allowed {
		return SignupDomain, nil
	}
	err = s.sender.CheckCodeBudget(ctx, CodeSignup)
	if errors.Is(err, ErrSignupLimit) {
		return SignupPaused, nil
	}
	return SignupOpen, err
}

// today is the Beijing calendar day of t, as a date value.
func today(t time.Time) time.Time {
	y, m, d := t.In(Beijing).Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}

// RequestCode emails a login code. Every mailbox gets CodesPerDay a day
// (aliases count together), at least ResendAfter apart; past that it returns ErrTryTomorrow or
// ErrTooSoon (with the quota filled in). The limit is counted the same way
// for every address, and the request succeeds silently when no email is sent
// (unknown address in invite mode, disabled account), so the answers do not
// reveal which addresses have accounts; for the same reason, a request that
// sends nothing still fails like the others when today's email budget is
// used up.
//
// A local budget refusal gives back the claims and the code. A transport
// failure counts like a silent request, including on retries. Only the
// unsent code is removed so the previous code stays usable.
//
// In open mode an address without an account receives a code too, from the
// budget for new accounts, if its domain may sign up; CodeQuota.Signup tells
// everyone alike when it may not or that budget is used up.
//
// link is a public invitation link's token (or ""): with an open link, any
// address without an account receives a code, in either mode. Every request
// through a link counts towards its cap, whoever it is for, and a closed link
// is ErrInviteLink before anything is counted for the address. An open link
// that has sent all its codes is ErrLinkCodes: the codes it sent still work.
func (s *Service) RequestCode(ctx context.Context, email, link string, ip netip.Addr) (CodeQuota, error) {
	email, err := NormalizeEmail(email)
	if err != nil {
		return CodeQuota{}, err
	}
	now := s.now()
	if ip.IsValid() && !s.ips.allow(ip, now) {
		return CodeQuota{}, ErrRateLimited
	}
	log := s.log.With("email_domain", emailDomain(email))
	mailbox, day := mailboxKey(email), today(now)

	var inviteLink *db.InviteLink
	if link != "" {
		l, err := s.openLink(ctx, s.q, link, false)
		if err != nil {
			return CodeQuota{}, err
		}
		if l.CodesSent >= linkCodeCap(l.MaxUses) {
			return CodeQuota{}, ErrLinkCodes
		}
		inviteLink = &l
	}
	// What requests that send nothing answer by: codes through a link use its
	// own budget, account or not, so running out of it says nothing about the
	// address.
	var (
		signup SignupState
		kind   = CodeJoin
	)
	if inviteLink == nil {
		kind = CodeLogin
		if signup, err = s.signupState(ctx, email); err != nil {
			return CodeQuota{}, err
		}
	}

	var (
		quota  CodeQuota
		userID *uuid.UUID
		send   = kind
		code   string
		codeID uuid.UUID
		skip   string // why no email goes out, if none does
	)
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := s.q.WithTx(tx)
		sent, err := q.ClaimLoginRequest(ctx, db.ClaimLoginRequestParams{
			Email: mailbox, Day: day, Now: now, PerDay: CodesPerDay, ResendBefore: now.Add(-ResendAfter),
		})
		if errors.Is(err, pgx.ErrNoRows) {
			r, err := q.GetLoginRequest(ctx, db.GetLoginRequestParams{Email: mailbox, Day: day})
			if err != nil {
				return err
			}
			if r.Sent >= CodesPerDay {
				return ErrTryTomorrow
			}
			quota = CodeQuota{Remaining: CodesPerDay - int(r.Sent), ResendIn: r.LastAt.Add(ResendAfter).Sub(now)}
			return ErrTooSoon
		}
		if err != nil {
			return err
		}
		if inviteLink != nil {
			n, err := q.ClaimInviteLinkCode(ctx, db.ClaimInviteLinkCodeParams{
				ID: inviteLink.ID, Now: now, MaxCodes: linkCodeCap(inviteLink.MaxUses),
			})
			if err != nil {
				return err
			}
			if n == 0 {
				// Rolling back also gives the address's claim back.
				log.Info("login code not sent: invitation link closed or at its cap", "link", inviteLink.ID)
				return s.closedLinkError(ctx, q, inviteLink.ID)
			}
		}
		quota = CodeQuota{Remaining: CodesPerDay - int(sent), Signup: signup}
		if quota.Remaining > 0 {
			quota.ResendIn = ResendAfter
		}

		user, err := q.GetUserByEmail(ctx, email)
		switch {
		case err == nil:
			if user.Status != "active" {
				skip = "account disabled"
				return nil
			}
			userID = &user.ID
		case errors.Is(err, pgx.ErrNoRows):
			switch {
			case inviteLink != nil:
			case signup == SignupOpen:
				send = CodeSignup
			case signup == "":
				skip = "not invited"
				return nil
			default:
				skip = "no new account: " + string(signup)
				return nil
			}
		default:
			return err
		}

		if code, err = newCode(); err != nil {
			return err
		}
		p := db.CreateLoginCodeParams{Email: email, CodeHash: hashCode(email, code), ExpiresAt: now.Add(CodeTTL)}
		if ip.IsValid() {
			p.RequestIp = &ip
		}
		codeID, err = q.CreateLoginCode(ctx, p)
		return err
	})
	if errors.Is(err, ErrTooSoon) {
		return quota, err
	}
	if err != nil {
		return CodeQuota{}, err
	}

	if skip == "" {
		err := s.sender.SendCode(ctx, send, email, code, userID, CodeTTL)
		if err == nil {
			return quota, nil
		}
		switch {
		case errors.Is(err, ErrCodeDelivery):
			// A refund would reveal the failure via the next request's
			// remaining count or the invitation link's cap.
			skip = "delivery failed"
		case send == CodeSignup && errors.Is(err, ErrSignupLimit):
			// Another request took the last place while we were sending.
			quota.Signup, skip = SignupPaused, "no new account: "+string(SignupPaused)
		default:
			s.giveBack(ctx, log, mailbox, day, inviteLink, &codeID)
			return CodeQuota{}, err
		}
		if err := s.q.DeleteLoginCode(context.WithoutCancel(ctx), codeID); err != nil {
			log.Error("could not delete an unsent login code", "err", err)
		}
	}
	// Answer as if an email were sent, including when none could be.
	if err := s.sender.CheckCodeBudget(ctx, kind); err != nil {
		s.giveBack(ctx, log, mailbox, day, inviteLink, nil)
		return CodeQuota{}, err
	}
	log.Info("login code not sent: " + skip)
	return quota, nil
}

// giveBack undoes what a code request counted when its email could not be
// sent: the address's claim, the link's (if any) and the code made for it
// (if any), so the address's previous code is its latest again.
func (s *Service) giveBack(ctx context.Context, log *slog.Logger, mailbox string, day time.Time, link *db.InviteLink, codeID *uuid.UUID) {
	ctx = context.WithoutCancel(ctx)
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := s.q.WithTx(tx)
		if err := q.ReleaseLoginRequest(ctx, db.ReleaseLoginRequestParams{Email: mailbox, Day: day}); err != nil {
			return err
		}
		if link != nil {
			if err := q.ReleaseInviteLinkCode(ctx, link.ID); err != nil {
				return err
			}
		}
		if codeID != nil {
			return q.DeleteLoginCode(ctx, *codeID)
		}
		return nil
	})
	if err != nil {
		log.Error("could not give back a code request", "err", err)
	}
}

// Session is a newly created session.
type Session struct {
	Token string // give to the client; it is not stored
	User  db.User
	TTL   time.Duration
}

// Verify checks the latest code sent to email and starts a session. Each
// call uses up one of the code's guesses. The first login creates the
// account (see signUp). An existing account just logs in, link or not.
func (s *Service) Verify(ctx context.Context, email, code, link, userAgent string) (Session, error) {
	email, err := NormalizeEmail(email)
	if err != nil {
		return Session{}, ErrInvalidCode
	}
	code = strings.TrimSpace(code)
	if !validCode(code) {
		return Session{}, ErrInvalidCode
	}
	now := s.now()
	c, err := s.q.AttemptLoginCode(ctx, db.AttemptLoginCodeParams{Email: email, Now: now, MaxAttempts: codeAttempts})
	if errors.Is(err, pgx.ErrNoRows) {
		return Session{}, ErrInvalidCode
	}
	if err != nil {
		return Session{}, err
	}
	if subtle.ConstantTimeCompare(c.CodeHash, hashCode(email, code)) != 1 {
		return Session{}, ErrInvalidCode
	}

	var out Session
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := s.q.WithTx(tx)
		n, err := q.ConsumeLoginCode(ctx, db.ConsumeLoginCodeParams{ID: c.ID, Now: now})
		if err != nil {
			return err
		}
		if n == 0 {
			return ErrInvalidCode // used concurrently
		}
		user, err := q.GetUserByEmailForUpdate(ctx, email)
		if errors.Is(err, pgx.ErrNoRows) {
			user, err = s.signUp(ctx, q, email, link)
		}
		if err != nil {
			return err
		}
		if user.Status != "active" {
			return ErrDisabled
		}
		out, err = s.login(ctx, q, user.ID, userAgent)
		return err
	})
	return out, err
}

// signUp creates the account of an address that proved its mailbox, inside
// Verify's transaction: on a place of the public invitation link (token link)
// if there is one, else by itself in open mode when its domain may sign up.
// When the link has closed since the code was sent, open mode still lets such
// an address in; otherwise that is ErrInviteLink. Without either way in,
// the account was removed, or registration closed, after the code was sent.
func (s *Service) signUp(ctx context.Context, q *db.Queries, email, link string) (db.User, error) {
	denied := ErrInvalidCode
	if link != "" {
		user, err := s.signUpThroughLink(ctx, q, email, link)
		if !errors.Is(err, ErrInviteLink) {
			return user, err
		}
		denied = err
	}
	if s.cfg.Mode != ModeOpen {
		return db.User{}, denied
	}
	allowed, err := s.domainAllowed(ctx, email, q.LockSignupDomain)
	if err != nil {
		return db.User{}, err
	}
	if !allowed {
		return db.User{}, denied
	}
	return q.CreateUser(ctx, email)
}

// login records the first and latest successful login in the session's
// transaction. Operator-issued sessions do not establish mailbox ownership.
func (s *Service) login(ctx context.Context, q *db.Queries, id uuid.UUID, userAgent string) (Session, error) {
	user, err := q.TouchUserLogin(ctx, db.TouchUserLoginParams{ID: id, Now: s.now()})
	if err != nil {
		return Session{}, err
	}
	return s.newSession(ctx, q, user, userAgent)
}

// IssueSession starts a session for an active user without a login code.
// It is for operators (observer admin session), e.g. to smoke-test the
// production site.
func (s *Service) IssueSession(ctx context.Context, email, userAgent string) (Session, error) {
	email, err := NormalizeEmail(email)
	if err != nil {
		return Session{}, err
	}
	user, err := s.q.GetUserByEmail(ctx, email)
	if err != nil {
		return Session{}, err
	}
	if user.Status != "active" {
		return Session{}, ErrDisabled
	}
	return s.newSession(ctx, s.q, user, userAgent)
}

func (s *Service) newSession(ctx context.Context, q *db.Queries, user db.User, userAgent string) (Session, error) {
	token, hash, err := newToken()
	if err != nil {
		return Session{}, err
	}
	if err := q.CreateSession(ctx, db.CreateSessionParams{
		UserID: user.ID, TokenHash: hash, UserAgent: nonEmpty(truncate(userAgent, 300)), ExpiresAt: s.now().Add(SessionTTL),
	}); err != nil {
		return Session{}, err
	}
	return Session{Token: token, User: user, TTL: SessionTTL}, nil
}

// Authenticate returns the user of a session token, extending the session
// (sliding expiry) at most once an hour.
func (s *Service) Authenticate(ctx context.Context, token string) (db.User, error) {
	u, _, err := s.Resume(ctx, token)
	return u, err
}

// Resume is Authenticate that also reports whether the session was just
// extended, so the caller can renew the browser cookie to match.
func (s *Service) Resume(ctx context.Context, token string) (user db.User, renewed bool, err error) {
	hash, ok := hashToken(token)
	if !ok {
		return db.User{}, false, ErrNoSession
	}
	now := s.now()
	row, err := s.q.GetSession(ctx, db.GetSessionParams{TokenHash: hash, Now: now})
	if errors.Is(err, pgx.ErrNoRows) {
		return db.User{}, false, ErrNoSession
	}
	if err != nil {
		return db.User{}, false, err
	}
	if row.User.Status != "active" {
		return db.User{}, false, ErrDisabled
	}
	if now.Sub(row.Session.LastSeenAt) > sessionTouchEvery {
		if err := s.q.TouchSession(ctx, db.TouchSessionParams{ID: row.Session.ID, Now: now, ExpiresAt: now.Add(SessionTTL)}); err != nil {
			s.log.Warn("could not extend session", "err", err)
		} else {
			renewed = true
		}
	}
	return row.User, renewed, nil
}

// Logout ends one session.
func (s *Service) Logout(ctx context.Context, token string) error {
	hash, ok := hashToken(token)
	if !ok {
		return nil
	}
	return s.q.DeleteSession(ctx, hash)
}

// LogoutAll ends every session of a user.
func (s *Service) LogoutAll(ctx context.Context, userID uuid.UUID) (int64, error) {
	return s.q.DeleteUserSessions(ctx, userID)
}

// DeleteAccount removes a user with their sessions and watches, and the
// address from login codes, the email log and invitations. Per-day code counts stay
// until Cleanup (two days), so deleting an account does not reset the limit.
func (s *Service) DeleteAccount(ctx context.Context, userID uuid.UUID) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := s.q.WithTx(tx)
		u, err := q.LockUser(ctx, userID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := q.DeleteLoginCodesFor(ctx, u.Email); err != nil {
			return err
		}
		if err := q.ScrubEmailLog(ctx, db.ScrubEmailLogParams{UserID: &u.ID, Email: u.Email}); err != nil {
			return err
		}
		if err := q.ForgetInvites(ctx, db.ForgetInvitesParams{Email: u.Email, UserID: &u.ID}); err != nil {
			return err
		}
		// The binding and login links go with the user; bind links carry
		// only the OpenID.
		if b, err := q.GetWechatBindingByUser(ctx, u.ID); err == nil {
			// The OpenID before its rows, as in useWechatToken.
			if err := q.LockWechatOpenID(ctx, b.Openid); err != nil {
				return err
			}
			if err := q.DeleteWechatTokensByOpenID(ctx, b.Openid); err != nil {
				return err
			}
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		return q.DeleteUser(ctx, u.ID)
	})
}

// EmailLogRetention is how long sent-email records (with addresses) are kept.
const EmailLogRetention = 90 * 24 * time.Hour

// Cleanup deletes expired login codes, old request counts, sessions, WeChat
// links and email records older than EmailLogRetention.
func (s *Service) Cleanup(ctx context.Context) error {
	now := s.now()
	codes, err := s.q.DeleteExpiredLoginCodes(ctx, now.Add(-24*time.Hour))
	if err != nil {
		return err
	}
	mails, err := s.q.DeleteOldEmailLog(ctx, now.Add(-EmailLogRetention))
	if err != nil {
		return err
	}
	reqs, err := s.q.DeleteOldLoginRequests(ctx, today(now).AddDate(0, 0, -2))
	if err != nil {
		return err
	}
	sess, err := s.q.DeleteExpiredSessions(ctx, now)
	if err != nil {
		return err
	}
	links, err := s.q.DeleteExpiredWechatTokens(ctx, now)
	if err == nil && codes+reqs+sess+mails+links > 0 {
		s.log.Info("expired records cleaned up", "login_codes", codes, "login_requests", reqs, "sessions", sess, "email_log", mails, "wechat_links", links)
	}
	return err
}

// newCode returns a uniformly random 6-digit code.
func newCode() (string, error) {
	n, err := rand.Int(rand.Reader, big.NewInt(1_000_000))
	if err != nil {
		return "", fmt.Errorf("random code: %w", err)
	}
	return fmt.Sprintf("%06d", n.Int64()), nil
}

func validCode(c string) bool {
	if len(c) != 6 {
		return false
	}
	for _, r := range c {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// hashCode is the stored form of a code. Six digits are no secret from
// anyone holding the table; the hash only keeps them out of plain sight
// for the ten minutes a code lives.
func hashCode(email, code string) []byte {
	h := sha256.Sum256([]byte(email + "\x00" + code))
	return h[:]
}

// newToken returns a random session token and its stored hash.
func newToken() (string, []byte, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", nil, fmt.Errorf("random token: %w", err)
	}
	t := base64.RawURLEncoding.EncodeToString(b)
	h := sha256.Sum256([]byte(t))
	return t, h[:], nil
}

// hashToken hashes a client-supplied token, rejecting anything that is not
// the shape newToken produces.
func hashToken(t string) ([]byte, bool) {
	if len(t) != 43 {
		return nil, false
	}
	if _, err := base64.RawURLEncoding.DecodeString(t); err != nil {
		return nil, false
	}
	h := sha256.Sum256([]byte(t))
	return h[:], true
}

// maxTrackedIPs bounds the limiter's memory. Past it the counts start over:
// the daily email budgets still hold.
const maxTrackedIPs = 50000

// ipLimiter counts code requests per network address and Beijing day, in
// memory: a restart forgets them.
type ipLimiter struct {
	mu     sync.Mutex
	perDay int
	day    time.Time
	count  map[netip.Addr]int
}

func newIPLimiter(perDay int) *ipLimiter {
	return &ipLimiter{perDay: perDay, count: map[netip.Addr]int{}}
}

func (l *ipLimiter) allow(ip netip.Addr, now time.Time) bool {
	if ip.Is6() && !ip.Is4In6() {
		// One subscriber holds at least a /64 and can use any address in it.
		if p, err := ip.Prefix(64); err == nil {
			ip = p.Addr()
		}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if d := today(now); !d.Equal(l.day) || (len(l.count) >= maxTrackedIPs && l.count[ip] == 0) {
		l.day = d
		clear(l.count)
	}
	if l.count[ip] >= l.perDay {
		return false
	}
	l.count[ip]++
	return true
}

func nonEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return strings.ToValidUTF8(s[:n], "")
}
