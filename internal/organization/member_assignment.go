package organization

import (
	"context"
	"errors"

	"github.com/Sociaro-Research/open-media-gateway/internal/money"
)

var ErrAlreadyMember = errors.New("This user is already a member of this company. Change their role in the member list.")

// ErrUnknownUser is still an ErrNotFound (HTTP 404 not_found) for callers. It also
// covers existing accounts that cannot join (client managers), so it does not say "no account".
var ErrUnknownUser error = diagnostic{ErrNotFound, "User not found or unavailable for this organization."}

// ErrMemberNotFound is an ErrNotFound for a member change aimed at someone outside
// the company. It reads the same whether or not the account exists.
var ErrMemberNotFound error = diagnostic{ErrNotFound, "Member not found in this company."}

// MemberAssigner separates adding/restoring membership from intentional role
// updates. Implementations must reject active members atomically with the write.
type MemberAssigner interface {
	AssignOrganizationMember(ctx context.Context, actor, organization, user, role string, limit *money.USD, limitProvided bool) error
}
