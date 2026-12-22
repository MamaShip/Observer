package api

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/MamaShip/Observer/internal/auth"
)

// The mailbox domains that may sign up by themselves (docs/design.md §6.1).

// SignupDomain is a mailbox domain as the admin console shows it.
type SignupDomain struct {
	Domain     string     `json:"domain"`
	Listed     bool       `json:"listed" doc:"Addresses of this domain may sign up by themselves, or be invited by ordinary users"`
	Registered int        `json:"registered" doc:"Existing accounts that have logged in"`
	Pending    int        `json:"pending" doc:"Accounts that never logged in, such as invitations not yet accepted"`
	AddedBy    string     `json:"added_by,omitempty" doc:"The admin's email; absent for the initial list or once that account is deleted"`
	AddedAt    *time.Time `json:"added_at,omitempty" doc:"Absent unless the list is managed here"`
}

type signupDomainsOutput struct {
	Body struct {
		Source string         `json:"source" enum:"managed,config,any" doc:"managed: admins change the list here; config: SIGNUP_EMAIL_DOMAINS fixes it; any: SIGNUP_EMAIL_DOMAINS allows every domain"`
		Items  []SignupDomain `json:"items" doc:"Listed domains and others that have accounts, most registered accounts first"`
	}
}

type addSignupDomainInput struct {
	Body struct {
		Domain string `json:"domain" maxLength:"254" doc:"Such as example.com; a leading @ is ignored"`
	}
}

type signupDomainOutput struct{ Body SignupDomain }

type signupDomainInput struct {
	Domain string `path:"domain" maxLength:"253"`
}

func signupDomain(d auth.Domain) SignupDomain {
	return SignupDomain{Domain: d.Name, Listed: d.Listed, Registered: d.Registered, Pending: d.Pending, AddedBy: d.AddedBy, AddedAt: d.AddedAt}
}

func domainError(err error) error {
	switch {
	case errors.Is(err, auth.ErrInvalidDomain):
		return huma.Error422UnprocessableEntity("域名格式不正确，应类似 example.com。")
	case errors.Is(err, auth.ErrDomainExists):
		return huma.Error409Conflict("这个域名已经在名单里。")
	case errors.Is(err, auth.ErrDomainNotFound):
		return huma.Error404NotFound("名单里没有这个域名。")
	case errors.Is(err, auth.ErrDomainsFixed):
		return huma.Error409Conflict("名单由服务器配置 SIGNUP_EMAIL_DOMAINS 决定，不能在后台修改。")
	}
	return err
}

func (h *handlers) registerDomains(g huma.API) {
	tags := []string{"admin"}
	huma.Register(g, huma.Operation{
		OperationID: "admin-list-signup-domains", Method: http.MethodGet, Path: "/admin/signup-domains",
		Summary: "Mailbox domains with their accounts", Tags: tags, Security: loggedIn,
	}, func(ctx context.Context, _ *struct{}) (*signupDomainsOutput, error) {
		if err := requireAdmin(ctx); err != nil {
			return nil, err
		}
		src, domains, err := h.d.Auth.ListDomains(ctx)
		if err != nil {
			return nil, err
		}
		out := &signupDomainsOutput{}
		out.Body.Source, out.Body.Items = string(src), []SignupDomain{}
		for _, d := range domains {
			out.Body.Items = append(out.Body.Items, signupDomain(d))
		}
		return out, nil
	})

	huma.Register(g, huma.Operation{
		OperationID: "admin-add-signup-domain", Method: http.MethodPost, Path: "/admin/signup-domains",
		Summary: "Let a mailbox domain sign up", Tags: tags, Security: loggedIn, DefaultStatus: http.StatusCreated,
		Description: "Takes effect at once. Domains match exactly; subdomains are listed separately.",
	}, func(ctx context.Context, in *addSignupDomainInput) (*signupDomainOutput, error) {
		if err := requireAdmin(ctx); err != nil {
			return nil, err
		}
		name, err := h.d.Auth.AddDomain(ctx, principalFrom(ctx).User.ID, in.Body.Domain)
		if err != nil {
			return nil, domainError(err)
		}
		_, domains, err := h.d.Auth.ListDomains(ctx)
		if err != nil {
			return nil, err
		}
		for _, d := range domains {
			if d.Name == name {
				return &signupDomainOutput{Body: signupDomain(d)}, nil
			}
		}
		return nil, domainError(auth.ErrDomainNotFound) // removed meanwhile
	})

	huma.Register(g, huma.Operation{
		OperationID: "admin-remove-signup-domain", Method: http.MethodDelete, Path: "/admin/signup-domains/{domain}",
		Summary: "Stop new accounts of a mailbox domain", Tags: tags, Security: loggedIn, DefaultStatus: http.StatusNoContent,
		Description: "Takes effect at once, also for login codes already sent to addresses without an account. " +
			"Existing accounts and invitations are not affected.",
	}, func(ctx context.Context, in *signupDomainInput) (*struct{}, error) {
		if err := requireAdmin(ctx); err != nil {
			return nil, err
		}
		return nil, domainError(h.d.Auth.RemoveDomain(ctx, principalFrom(ctx).User.ID, in.Domain))
	})
}
