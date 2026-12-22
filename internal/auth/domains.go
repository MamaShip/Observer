package auth

import (
	"cmp"
	"context"
	"errors"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/MamaShip/Observer/internal/store/db"
)

// The mailbox domains that may sign up by themselves (docs/design.md §6.1)
// are in the signup_domains table, where admins manage them, unless the
// configuration fixes them (Config.ManagedDomains).

// Errors from AddDomain and RemoveDomain.
var (
	ErrInvalidDomain  = errors.New("not a domain like example.com")
	ErrDomainExists   = errors.New("the domain is already listed")
	ErrDomainNotFound = errors.New("the domain is not listed")
	ErrDomainsFixed   = errors.New("the domains are fixed by SIGNUP_EMAIL_DOMAINS")
)

var reDomain = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]*[a-z0-9])?\.)+[a-z0-9-]*[a-z0-9]$`)

// NormalizeDomain validates a mailbox domain and returns its lower-case form.
func NormalizeDomain(s string) (string, error) {
	s = strings.ToLower(strings.TrimSpace(s))
	if len(s) > 253 || !reDomain.MatchString(s) {
		return "", ErrInvalidDomain
	}
	return s, nil
}

// emailDomain is the part of a normalized address after the @.
func emailDomain(email string) string { return email[strings.LastIndex(email, "@")+1:] }

// domainAllowed reports whether a normalized address may sign up without an
// admin's invitation. Domains match exactly: a subdomain is another provider.
// Use LockSignupDomain for decisions that create an account or invitation.
func (s *Service) domainAllowed(ctx context.Context, email string, lookup func(context.Context, string) (bool, error)) (bool, error) {
	if s.cfg.ManagedDomains {
		return lookup(ctx, emailDomain(email))
	}
	return s.cfg.SignupDomains == nil || slices.Contains(s.cfg.SignupDomains, emailDomain(email)), nil
}

// SignupDomainExamples are a few domains to suggest to someone whose own may
// not sign up, and whether there are more. There are none when the list is
// empty or cannot be read: by then a code may have been sent, so that is no
// reason to fail the request.
func (s *Service) SignupDomainExamples(ctx context.Context) (domains []string, more bool) {
	const n = 5
	d := s.cfg.SignupDomains
	if s.cfg.ManagedDomains {
		var err error
		if d, err = s.q.SignupDomainExamples(ctx, n+1); err != nil {
			s.log.Error("could not read the signup domains", "err", err)
			return nil, false
		}
	}
	return d[:min(n, len(d))], len(d) > n
}

// DomainSource says where the list of domains comes from.
type DomainSource string

// Domain sources.
const (
	DomainsManaged DomainSource = "managed" // the database; admins can change it
	DomainsConfig  DomainSource = "config"  // SIGNUP_EMAIL_DOMAINS
	DomainsAny     DomainSource = "any"     // no limit
)

// Domain is a mailbox domain that is listed, or that has accounts.
type Domain struct {
	Name       string
	Listed     bool
	Registered int        // accounts that have logged in
	Pending    int        // accounts reserved by an invitation, never logged in
	AddedBy    string     // the admin's email, if known
	AddedAt    *time.Time // only for managed domains
}

func (s *Service) domainSource() DomainSource {
	switch {
	case s.cfg.ManagedDomains:
		return DomainsManaged
	case s.cfg.SignupDomains != nil:
		return DomainsConfig
	}
	return DomainsAny
}

// ListDomains returns every listed domain, and the others that have
// accounts, with the most registered accounts first.
func (s *Service) ListDomains(ctx context.Context) (DomainSource, []Domain, error) {
	var out []Domain
	src := s.domainSource()
	if src == DomainsManaged {
		rows, err := s.q.ListSignupDomains(ctx)
		if err != nil {
			return "", nil, err
		}
		for _, r := range rows {
			out = append(out, Domain{Name: r.Domain, Listed: true, AddedBy: r.AddedByEmail, AddedAt: &r.CreatedAt})
		}
	} else {
		for _, d := range s.cfg.SignupDomains {
			out = append(out, Domain{Name: d, Listed: true})
		}
	}
	counts, err := s.q.CountAccountsByDomain(ctx)
	if err != nil {
		return "", nil, err
	}
	for _, c := range counts {
		i := slices.IndexFunc(out, func(d Domain) bool { return d.Name == c.Domain })
		if i < 0 {
			i = len(out)
			out = append(out, Domain{Name: c.Domain})
		}
		out[i].Registered, out[i].Pending = int(c.Registered), int(c.Pending)
	}
	slices.SortStableFunc(out, func(a, b Domain) int { return cmp.Compare(b.Registered, a.Registered) })
	return src, out, nil
}

// AddDomain lets addresses of a domain (a leading @ is ignored) sign up by
// themselves, from now on. It returns the domain's normalized name.
func (s *Service) AddDomain(ctx context.Context, adminID uuid.UUID, domain string) (string, error) {
	if !s.cfg.ManagedDomains {
		return "", ErrDomainsFixed
	}
	name, err := NormalizeDomain(strings.TrimPrefix(strings.TrimSpace(domain), "@"))
	if err != nil {
		return "", err
	}
	n, err := s.q.AddSignupDomain(ctx, db.AddSignupDomainParams{Domain: name, AddedBy: &adminID})
	if err != nil {
		return "", err
	}
	if n == 0 {
		return "", ErrDomainExists
	}
	s.log.Info("signup domain added", "domain", name, "admin", adminID)
	return name, nil
}

// RemoveDomain stops new accounts of a domain, including those whose code is
// already out. Existing accounts and invitations are not affected.
func (s *Service) RemoveDomain(ctx context.Context, adminID uuid.UUID, domain string) error {
	if !s.cfg.ManagedDomains {
		return ErrDomainsFixed
	}
	name, err := NormalizeDomain(domain)
	if err != nil {
		return ErrDomainNotFound
	}
	n, err := s.q.RemoveSignupDomain(ctx, name)
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrDomainNotFound
	}
	s.log.Info("signup domain removed", "domain", name, "admin", adminID)
	return nil
}

// mailboxKey names the mailbox behind a normalized address, so that aliases
// share one daily code limit: the part after a + is dropped, and so are the
// dots Gmail ignores. Accounts and emails keep the address as typed.
func mailboxKey(email string) string {
	at := strings.LastIndex(email, "@")
	local, domain := email[:at], email[at+1:]
	if i := strings.Index(local, "+"); i > 0 {
		local = local[:i]
	}
	if domain == "googlemail.com" {
		domain = "gmail.com"
	}
	if domain == "gmail.com" {
		local = strings.ReplaceAll(local, ".", "")
	}
	return local + "@" + domain
}
