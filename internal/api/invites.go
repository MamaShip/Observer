package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/google/uuid"

	"github.com/MamaShip/Observer/internal/auth"
	"github.com/MamaShip/Observer/internal/store/db"
)

// Invitations by users (docs/design.md §6.1). Answers are the same whether or not
// the address already had an account.

// Invitation is one address a user invited.
type Invitation struct {
	ID        uuid.UUID `json:"id"`
	Email     string    `json:"email"`
	CreatedAt time.Time `json:"created_at"`
	Status    string    `json:"status" enum:"pending,accepted" doc:"accepted once the account this invitation created has logged in; it can no longer be revoked"`
}

// Invitations are the user's invitations and this month's allowance.
type Invitations struct {
	Items         []Invitation `json:"items" doc:"Newest first, at most 100"`
	CanInvite     bool         `json:"can_invite" doc:"False when invitations are only for admins or the user has never signed in"`
	InviteFrom    *time.Time   `json:"invite_from,omitempty" doc:"When the user may start inviting, during the wait after first login"`
	UsedThisMonth int          `json:"used_this_month" doc:"Invitations sent this month (Beijing time)"`
	MonthlyLimit  int          `json:"monthly_limit" doc:"Invitations per month; 0 means no limit"`
}

type invitationsOutput struct{ Body Invitations }

type inviteInput struct {
	Body struct {
		Email string `json:"email" maxLength:"254"`
	}
}

type inviteOutput struct {
	Body struct {
		Invitation    Invitation `json:"invitation"`
		UsedThisMonth int        `json:"used_this_month"`
		MonthlyLimit  int        `json:"monthly_limit" doc:"0 means no limit"`
	}
}

// inviteLimit is the user's allowance: 0 for no limit, -1 when they may not
// invite at all.
func (h *handlers) inviteLimit(u db.User) int {
	switch {
	case u.Role == "admin":
		return 0
	case h.d.Limits.MonthlyInvites <= 0:
		return -1
	}
	return h.d.Limits.MonthlyInvites
}

func (h *handlers) registerInvites(g huma.API) {
	tags := []string{"invites"}
	huma.Register(g, huma.Operation{
		OperationID: "list-invites", Method: http.MethodGet, Path: "/invites",
		Summary: "My invitations", Tags: tags, Security: loggedIn,
	}, func(ctx context.Context, _ *struct{}) (*invitationsOutput, error) {
		u := principalFrom(ctx).User
		limit := h.inviteLimit(u)
		quota, err := h.d.Auth.InviteQuotaOf(ctx, u.ID, max(limit, 0))
		if err != nil {
			return nil, err
		}
		rows, err := h.d.Queries.ListInvitesByInviter(ctx, &u.ID)
		if err != nil {
			return nil, err
		}
		out := &invitationsOutput{Body: Invitations{
			Items: []Invitation{}, CanInvite: limit >= 0 && (u.Role == "admin" || u.FirstLoginAt != nil),
			UsedThisMonth: quota.Used, MonthlyLimit: max(limit, 0),
		}}
		if from := auth.InviteFrom(u); time.Now().Before(from) {
			out.Body.InviteFrom = &from
		}
		for _, r := range rows {
			status := "pending"
			if r.Accepted {
				status = "accepted"
			}
			out.Body.Items = append(out.Body.Items, Invitation{ID: r.ID, Email: r.Email, CreatedAt: r.CreatedAt, Status: status})
		}
		return out, nil
	})

	huma.Register(g, huma.Operation{
		OperationID: "create-invite", Method: http.MethodPost, Path: "/invites",
		Summary: "Invite an email address", Tags: tags, Security: loggedIn, DefaultStatus: http.StatusCreated,
		Description: "Queues a one-time email link for first-time registration. " +
			"Every invitation counts toward the monthly allowance, except repeating one of your own. " +
			"Non-admins must wait a week after first login to invite (403). Only admins can invite addresses " +
			"whose domain may not sign up by itself (422).",
	}, func(ctx context.Context, in *inviteInput) (*inviteOutput, error) {
		u := principalFrom(ctx).User
		limit := h.inviteLimit(u)
		if limit < 0 {
			return nil, huma.Error403Forbidden("目前只有管理员可以邀请。")
		}
		return h.invite(ctx, in.Body.Email, limit)
	})

	huma.Register(g, huma.Operation{
		OperationID: "revoke-invite", Method: http.MethodDelete, Path: "/invites/{id}",
		Summary: "Revoke an invitation", Tags: tags, Security: loggedIn, DefaultStatus: http.StatusNoContent,
		Description: "Withdraws an invitation that has not been accepted. Its place in this month's allowance " +
			"comes back only if it never queued an email. " +
			"The address can no longer log in unless someone else invited it too.",
	}, func(ctx context.Context, in *idInput) (*struct{}, error) {
		err := h.d.Auth.RevokeInvite(ctx, principalFrom(ctx).User.ID, in.ID)
		switch {
		case errors.Is(err, auth.ErrInviteNotFound):
			return nil, huma.Error404NotFound("没有找到这个邀请。")
		case errors.Is(err, auth.ErrInviteAccepted):
			return nil, huma.Error409Conflict("对方已经登录，不能撤回这个邀请。")
		case err != nil:
			return nil, err
		}
		return nil, nil
	})
}

func (h *handlers) invite(ctx context.Context, email string, limit int) (*inviteOutput, error) {
	inv, quota, err := h.d.Auth.Invite(ctx, principalFrom(ctx).User.ID, email, limit)
	switch {
	case errors.Is(err, auth.ErrInvalidEmail):
		return nil, huma.Error422UnprocessableEntity("邮箱地址格式不正确。")
	case errors.Is(err, auth.ErrInviteSelf):
		return nil, huma.Error422UnprocessableEntity("这是你自己的邮箱。")
	case errors.Is(err, auth.ErrInviteTooNew):
		from := auth.InviteFrom(principalFrom(ctx).User)
		if from.IsZero() {
			return nil, huma.Error403Forbidden("请先完成首次登录。")
		}
		return nil, huma.Error403Forbidden(fmt.Sprintf("首次登录满 %d 天后才能邀请朋友，你从 %s（北京时间）起可以邀请。",
			int(auth.InviteMinAge.Hours()/24), from.In(auth.Beijing).Format("1 月 2 日 15:04")))
	case errors.Is(err, auth.ErrInviteDomain):
		return nil, huma.Error422UnprocessableEntity("暂不支持邀请这个域名的邮箱。企业、学校等邮箱，请联系管理员邀请。")
	case errors.Is(err, auth.ErrNoInvitesLeft):
		return nil, huma.Error429TooManyRequests("本月的 " + strconv.Itoa(limit) + " 个邀请名额已用完，下月 1 日（北京时间）恢复。")
	case err != nil:
		return nil, err
	}
	out := &inviteOutput{}
	out.Body.Invitation = Invitation{ID: inv.ID, Email: inv.Email, CreatedAt: inv.CreatedAt, Status: "pending"}
	if inv.Accepted {
		out.Body.Invitation.Status = "accepted"
	}
	out.Body.UsedThisMonth, out.Body.MonthlyLimit = quota.Used, quota.Limit
	return out, nil
}
