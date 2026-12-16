package shopsub

// links.go — the signed "my subscription" link of the letters (spec 73 §8.2,
// stage S6b).
//
// A letter carries https://<storefront>/subscription#s=<id>&e=<epoch>&m=<mac>,
// mac = hex HMAC-SHA256(SHOP_SUBSCRIPTION_LINK_KEY, "<id>:<epoch>"). The page
// sends the fragment back as the X-Subscription-Link header (a fragment never
// reaches a server log). The server recomputes the signature; a link signed
// for an older link_epoch answers 410, so "revoke links" (link_epoch + 1)
// switches off every link sent before. A link alone may look, skip and cancel;
// money and the address need the e-mailed code too (codes.go) or a session
// (login.go).

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
)

// Link refusals.
var (
	ErrUnauthorized = newErr(http.StatusUnauthorized, "shop_subscription.unauthorized",
		"open the link from a subscription letter again, or sign in with your e-mail")
	ErrLinkRevoked = newErr(http.StatusGone, "shop_subscription.link_revoked",
		"this link was replaced by a newer one; open the link from the latest letter or sign in with your e-mail")
	ErrLinksUnavailable = newErr(http.StatusServiceUnavailable, "shop_subscription.links_unavailable",
		"subscription links cannot be checked right now; try again later")
)

// EventLinksRevoked is the journal entry of "revoke links".
const EventLinksRevoked = "links_revoked"

// LinkSigner signs and checks the letter links. The zero value (no key)
// refuses every link.
type LinkSigner struct {
	key []byte
}

// NewLinkSigner builds a signer over SHOP_SUBSCRIPTION_LINK_KEY ("" gives a
// signer that refuses every link).
func NewLinkSigner(key string) LinkSigner {
	key = strings.TrimSpace(key)
	if key == "" {
		return LinkSigner{}
	}
	return LinkSigner{key: []byte(key)}
}

// Enabled tells whether links can be signed and checked.
func (s LinkSigner) Enabled() bool { return len(s.key) > 0 }

func (s LinkSigner) mac(id uuid.UUID, epoch int32) string {
	m := hmac.New(sha256.New, s.key)
	m.Write([]byte(id.String() + ":" + strconv.FormatInt(int64(epoch), 10)))
	return hex.EncodeToString(m.Sum(nil))
}

// Value is the link's fragment (and header value): s=<id>&e=<epoch>&m=<mac>.
// "" without a key.
func (s LinkSigner) Value(id uuid.UUID, epoch int32) string {
	if !s.Enabled() {
		return ""
	}
	return "s=" + id.String() + "&e=" + strconv.FormatInt(int64(epoch), 10) + "&m=" + s.mac(id, epoch)
}

// URL is the page address a letter links to: base (the storefront origin,
// no trailing slash) + /subscription#<value>.
func (s LinkSigner) URL(base string, id uuid.UUID, epoch int32) string {
	v := s.Value(id, epoch)
	if v == "" {
		return ""
	}
	return strings.TrimRight(base, "/") + "/subscription#" + v
}

// SignedLink is a parsed link whose signature checked out.
type SignedLink struct {
	SubscriptionID uuid.UUID
	Epoch          int32
}

// Parse checks a link value (with or without a leading "#"). A malformed or
// forged value is ErrUnauthorized; the epoch is NOT compared with the
// subscription here (Resolve does).
func (s LinkSigner) Parse(raw string) (SignedLink, error) {
	if !s.Enabled() {
		return SignedLink{}, ErrLinksUnavailable
	}
	raw = strings.TrimPrefix(strings.TrimSpace(raw), "#")
	if raw == "" || len(raw) > 512 {
		return SignedLink{}, ErrUnauthorized
	}
	v, err := url.ParseQuery(raw)
	if err != nil {
		return SignedLink{}, ErrUnauthorized
	}
	id, err := uuid.Parse(v.Get("s"))
	if err != nil {
		return SignedLink{}, ErrUnauthorized
	}
	epoch, err := strconv.ParseInt(v.Get("e"), 10, 32)
	if err != nil || epoch < 1 {
		return SignedLink{}, ErrUnauthorized
	}
	got, err := hex.DecodeString(v.Get("m"))
	if err != nil {
		return SignedLink{}, ErrUnauthorized
	}
	want, _ := hex.DecodeString(s.mac(id, int32(epoch)))
	if !hmac.Equal(got, want) {
		return SignedLink{}, ErrUnauthorized
	}
	return SignedLink{SubscriptionID: id, Epoch: int32(epoch)}, nil
}

const getShopSubscriptionAnyOrg = `SELECT org_id FROM shop_subscriptions WHERE id = $1`

// SubscriptionByLink loads the subscription a checked link names. A link of
// an older epoch is ErrLinkRevoked; an unknown subscription ErrUnauthorized
// (a valid signature over a deleted row).
func SubscriptionByLink(ctx context.Context, db gen.DBTX, l SignedLink) (gen.ShopSubscriptionRow, error) {
	var org uuid.UUID
	err := db.QueryRow(ctx, getShopSubscriptionAnyOrg, l.SubscriptionID).Scan(&org)
	if errors.Is(err, pgx.ErrNoRows) {
		return gen.ShopSubscriptionRow{}, ErrUnauthorized
	}
	if err != nil {
		return gen.ShopSubscriptionRow{}, err
	}
	sub, err := gen.New(db).GetShopSubscription(ctx, l.SubscriptionID, org)
	if err != nil {
		if isNoRows(err) {
			return gen.ShopSubscriptionRow{}, ErrUnauthorized
		}
		return gen.ShopSubscriptionRow{}, err
	}
	if l.Epoch != sub.LinkEpoch {
		return gen.ShopSubscriptionRow{}, ErrLinkRevoked
	}
	return sub, nil
}

const bumpShopSubscriptionLinkEpoch = `UPDATE shop_subscriptions
SET    link_epoch = link_epoch + 1, updated_at = now()
WHERE  id = $1
RETURNING link_epoch`

const burnShopSubscriptionCodes = `UPDATE shop_subscription_codes SET burned_at = now()
WHERE subscription_id = $1 AND burned_at IS NULL`

const revokeShopSubscriptionSessions = `UPDATE shop_subscription_sessions SET revoked_at = now()
WHERE org_id = $1 AND email_norm = $2 AND revoked_at IS NULL`

// RevokeLinks switches off every letter link sent so far (link_epoch + 1),
// burns the codes asked for through them and ends every signed-in session of
// the subscriber's address in this organization (the caller's own included):
// "someone else has my letters" must leave no way in but a new letter. It
// answers the new epoch.
func (s *Service) RevokeLinks(ctx context.Context, orgID, subscriptionID uuid.UUID, actor Actor, channel string) (int32, error) {
	if s == nil || s.o.DB == nil {
		return 0, errors.New("shopsub: the subscription service is not wired")
	}
	var epoch int32
	var sessions int64
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		q := gen.New(tx)
		sub, err := lockSubscription(ctx, q, subscriptionID, orgID)
		if err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, bumpShopSubscriptionLinkEpoch, sub.ID).Scan(&epoch); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, burnShopSubscriptionCodes, sub.ID); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, revokeShopSubscriptionSessions, sub.OrgID, sub.BuyerEmailNorm)
		if err != nil {
			return err
		}
		sessions = tag.RowsAffected()
		return Append(ctx, q, Event{SubscriptionID: sub.ID, Kind: EventLinksRevoked, Actor: actor, Channel: channel,
			Data: map[string]any{"from_epoch": sub.LinkEpoch, "to_epoch": epoch, "sessions_revoked": sessions}})
	})
	return epoch, err
}
