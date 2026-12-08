package sessionchange

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// contactDB answers the three reads of ResolveContact: an event without a
// promoter, the organization's contact, and whether a channel hides the number.
type contactDB struct {
	DB
	phone  string
	hidden bool
}

type rowFunc func(dest ...any) error

func (f rowFunc) Scan(dest ...any) error { return f(dest...) }

func (d contactDB) QueryRow(_ context.Context, sql string, _ ...any) pgx.Row {
	return rowFunc(func(dest ...any) error {
		switch sql {
		case promoterContactSQL:
			return pgx.ErrNoRows
		case orgContactSQL:
			*dest[2].(*string) = "o@example.com"
			*dest[3].(*string) = d.phone
		case channelHidesPhoneSQL:
			*dest[0].(*bool) = d.hidden
		}
		return nil
	})
}

func TestResolveContact_ChannelHidesThePhone(t *testing.T) {
	db := contactDB{phone: "+34 600 000 000", hidden: true}
	c, err := ResolveContact(context.Background(), db, uuid.New(), uuid.New())
	if err != nil {
		t.Fatal(err)
	}
	// The preview clients read PhoneHidden; the number itself stays.
	if !c.PhoneHidden || c.PublicPhone() != "" || c.Phone != db.phone {
		t.Fatalf("contact = %+v, want a hidden phone", c)
	}

	db.hidden = false
	if c, err = ResolveContact(context.Background(), db, uuid.New(), uuid.New()); err != nil || c.PublicPhone() != db.phone {
		t.Fatalf("shown phone = %q %v", c.PublicPhone(), err)
	}
}
