package postgres

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/Sociaro-Research/open-media-gateway/internal/identity"
	org "github.com/Sociaro-Research/open-media-gateway/internal/organization"
	"github.com/google/uuid"
)

// A member change for someone outside the company must say so, not mention
// invitations, and must read the same for unknown and existing accounts.
func TestOrganizationMemberChangeNamesAMissingMember(t *testing.T) {
	dsn := os.Getenv("GATEWAY_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("requires an isolated PostgreSQL database")
	}
	ctx := context.Background()
	db, err := Open(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err = Migrate(db); err != nil {
		t.Fatal(err)
	}
	auth := NewAuthRepository(db)
	users := make([]identity.User, 3)
	for i := range users {
		if users[i], err = auth.UpsertGoogleUser(ctx, uuid.NewString(), uuid.NewString()+"@example.test", "Member lookup test", ""); err != nil {
			t.Fatal(err)
		}
	}
	admin, owner, outsider := users[0], users[1], users[2]
	if _, err = db.Exec(`UPDATE users SET is_system_admin=TRUE WHERE id=$1`, admin.ID); err != nil {
		t.Fatal(err)
	}
	repo := NewSystemRepository(db)
	o, err := repo.CreateOrganization(ctx, admin.ID, "Member lookup test", owner.ID, uuid.NewString()+".fixture.test")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, q := range []string{`DELETE FROM organization_invites WHERE organization_id=$1`, `DELETE FROM organization_members WHERE organization_id=$1`, `DELETE FROM organizations WHERE id=$1`} {
			if _, err := db.Exec(q, o.ID); err != nil {
				t.Error(err)
			}
		}
		for _, u := range users {
			if _, err := db.Exec(`DELETE FROM users WHERE id=$1`, u.ID); err != nil {
				t.Error(err)
			}
		}
	})
	const want = "Member not found in this company."
	for _, tc := range []struct {
		actor, target string
		remove        bool
	}{
		{owner.ID, "nobody-" + uuid.NewString() + "@example.test", false},
		{owner.ID, outsider.Email, false},
		{owner.ID, outsider.ID, true},
		{admin.ID, outsider.ID, true},
	} {
		err = repo.SetOrganizationMember(ctx, tc.actor, o.ID, tc.target, org.MemberRole, nil, false, tc.remove)
		if !errors.Is(err, org.ErrNotFound) || err.Error() != want {
			t.Fatalf("%+v: got %v, want %q", tc, err, want)
		}
	}
}
