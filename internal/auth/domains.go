package auth

import (
	"slices"
	"strings"
)

// DefaultSignupDomains are the mailbox providers whose addresses may sign up
// by themselves (docs/design.md §6.1): large ones, where a mailbox costs some
// effort, so throwaway addresses and catch-all domains cannot make accounts by
// the dozen. The most common come first: the login page names a few of them.
// SIGNUP_EMAIL_DOMAINS replaces the list.
var DefaultSignupDomains = []string{
	"qq.com", "163.com", "126.com", "gmail.com", "outlook.com",
	"foxmail.com", "vip.qq.com", "yeah.net", "vip.163.com", "vip.126.com", "188.com",
	"sina.com", "sina.cn", "vip.sina.com", "sohu.com", "139.com", "189.cn", "wo.cn", "aliyun.com",
	"googlemail.com", "hotmail.com", "live.com", "msn.com", "icloud.com", "me.com", "mac.com",
	"yahoo.com", "proton.me", "protonmail.com",
}

// emailDomain is the part of a normalized address after the @.
func emailDomain(email string) string { return email[strings.LastIndex(email, "@")+1:] }

// domainAllowed reports whether a normalized address may sign up without an
// admin's invitation. Domains match exactly: a subdomain is another provider.
func (s *Service) domainAllowed(email string) bool {
	return s.cfg.SignupDomains == nil || slices.Contains(s.cfg.SignupDomains, emailDomain(email))
}

// SignupDomainExamples are a few domains to suggest to someone whose own may
// not sign up, and whether there are more.
func (s *Service) SignupDomainExamples() (domains []string, more bool) {
	const n = 5
	d := s.cfg.SignupDomains
	return d[:min(n, len(d))], len(d) > n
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
