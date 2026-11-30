package postgres

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/Sociaro-Research/open-media-gateway/internal/money"
	org "github.com/Sociaro-Research/open-media-gateway/internal/organization"
	"github.com/google/uuid"
)

// Balances are summed as bigint micros, so two huge credits used to make every
// organization list fail with a 503 for the whole installation.
func TestOrganizationCreditKeepsTheBalanceReadable(t *testing.T) {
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
	admin, err := NewAuthRepository(db).UpsertGoogleUser(ctx, uuid.NewString(), uuid.NewString()+"@example.test", "Credit balance test", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(`UPDATE users SET is_system_admin=TRUE WHERE id=$1`, admin.ID); err != nil {
		t.Fatal(err)
	}
	repo := NewSystemRepository(db)
	o, err := repo.CreateOrganization(ctx, admin.ID, "Credit balance test", admin.ID, uuid.NewString()+".fixture.test")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, q := range []string{`DELETE FROM organization_credits WHERE organization_id=$1`, `DELETE FROM organization_invites WHERE organization_id=$1`, `DELETE FROM organization_members WHERE organization_id=$1`, `DELETE FROM organizations WHERE id=$1`} {
			if _, err := db.Exec(q, o.ID); err != nil {
				t.Error(err)
			}
		}
		if _, err := db.Exec(`DELETE FROM users WHERE id=$1`, admin.ID); err != nil {
			t.Error(err)
		}
	})
	add := func(amount money.USD) error {
		_, err := repo.AddOrganizationCredit(ctx, admin.ID, o.ID, org.Credit{Amount: amount, Kind: "promo", Reason: "typo", ExternalID: uuid.NewString()})
		return err
	}
	for i := 0; i < 2; i++ {
		if err = add(9_000_000_000_000 * money.USD(money.Scale)); !errors.Is(err, org.InvalidCreditBalance) {
			t.Fatalf("huge credit %d: got %v, want InvalidCreditBalance", i+1, err)
		}
	}
	// Large payments stay allowed up to the readable balance range.
	limit := 1_000_000_000_000 * money.USD(money.Scale)
	if err = add(limit); err != nil {
		t.Fatal("credit up to the balance range refused", err)
	}
	if err = add(1); !errors.Is(err, org.InvalidCreditBalance) {
		t.Fatalf("credit past the balance range: got %v", err)
	}
	if _, err = repo.Organizations(ctx, admin.ID, true); err != nil {
		t.Fatalf("organization list after refused credits: %v", err)
	}
}
