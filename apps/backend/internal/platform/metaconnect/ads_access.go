package metaconnect

// ads_access.go - the connection checks every ads read shares (connection
// exists and is active, ads_read granted, an ad account selected, the token
// opens), and the campaign-name refresher the sales funnel calls.

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/secretbox"
)

var (
	// ErrNotActive means the connection is not active or has no token.
	ErrNotActive = errors.New("metaconnect: the Meta connection is not active")
	// ErrAdsReadMissing means ads_read was not granted.
	ErrAdsReadMissing = errors.New("metaconnect: ads_read is not granted")
	// ErrNoAdAccount means no usable ad account is selected.
	ErrNoAdAccount = errors.New("metaconnect: no Meta ad account is selected")
	// ErrTokenUnopenable means the stored token does not open.
	ErrTokenUnopenable = errors.New("metaconnect: the stored token does not open")
)

// AdsAccess is what an ads read needs after the connection checks: the opened
// token, the normalized ad account id and the selected ad account.
type AdsAccess struct {
	Token string
	ActID string
	Acct  *Asset
}

// OpenAdsAccess runs the checks. Errors: ErrNotConnected, ErrNotActive,
// ErrAdsReadMissing, ErrNoAdAccount, ErrTokenUnopenable, or a database error.
func OpenAdsAccess(ctx context.Context, q Querier, box *secretbox.Box, orgID uuid.UUID) (AdsAccess, error) {
	conn, assets, err := Load(ctx, q, orgID)
	if err != nil {
		return AdsAccess{}, err
	}
	sealed, _, err := SealedToken(ctx, q, orgID)
	if err != nil {
		return AdsAccess{}, err
	}
	if conn.Status != StatusActive || sealed == "" {
		return AdsAccess{}, ErrNotActive
	}
	hasAdsRead := false
	for _, s := range conn.Scopes {
		if s == "ads_read" {
			hasAdsRead = true
		}
	}
	if !hasAdsRead {
		return AdsAccess{}, ErrAdsReadMissing
	}
	var acct *Asset
	for i := range assets {
		if assets[i].Kind == KindAdAccount && assets[i].Selected && !assets[i].Hidden {
			acct = &assets[i].Asset
			break
		}
	}
	if acct == nil {
		return AdsAccess{}, ErrNoAdAccount
	}
	actID, err := NormalizeAdAccountID(acct.MetaID)
	if err != nil {
		return AdsAccess{}, ErrNoAdAccount
	}
	if box == nil {
		return AdsAccess{}, ErrTokenUnopenable
	}
	tok, err := OpenToken(box, orgID, sealed)
	if err != nil {
		return AdsAccess{}, ErrTokenUnopenable
	}
	return AdsAccess{Token: tok, ActID: actID, Acct: acct}, nil
}

// campaignNameRefreshTimeout bounds the one Graph call of a refresh.
const campaignNameRefreshTimeout = 5 * time.Second

// CampaignNameRefresher reads the campaign names of an organization's selected
// ad account from Meta and stores them, so the funnel can name a numeric
// utm_campaign. It writes nothing else and never changes the connection.
type CampaignNameRefresher struct {
	Pool   Querier
	Box    *secretbox.Box
	Graph  *Client
	Logger *slog.Logger
}

// Refresh does nothing, silently, when the organization has no usable Meta
// connection with ads_read and a selected ad account. Any other failure is
// returned (the caller logs it and carries on).
func (f *CampaignNameRefresher) Refresh(ctx context.Context, orgID uuid.UUID) error {
	return f.refresh(ctx, orgID, "campaigns", MaxAdCampaigns)
}

// RefreshAds is Refresh for the ad names, stored in the same table (Meta ids
// of campaigns and ads do not collide).
func (f *CampaignNameRefresher) RefreshAds(ctx context.Context, orgID uuid.UUID) error {
	return f.refresh(ctx, orgID, "ads", MaxAds)
}

func (f *CampaignNameRefresher) refresh(ctx context.Context, orgID uuid.UUID, edge string, max int) error {
	if f == nil || f.Pool == nil || f.Graph == nil || f.Box == nil {
		return nil
	}
	acc, err := OpenAdsAccess(ctx, f.Pool, f.Box, orgID)
	switch {
	case err == nil:
	case errors.Is(err, ErrNotConnected), errors.Is(err, ErrNotActive),
		errors.Is(err, ErrAdsReadMissing), errors.Is(err, ErrNoAdAccount):
		return nil
	default:
		return err
	}
	gctx, cancel := context.WithTimeout(ctx, campaignNameRefreshTimeout)
	defer cancel()
	objs, _, err := f.Graph.AdObjects(gctx, acc.Token, acc.ActID, edge, max)
	if err != nil {
		return errors.New("graph error " + ErrorCode(err))
	}
	if len(objs) == 0 {
		return nil
	}
	ids := make([]string, 0, len(objs))
	names := make([]string, 0, len(objs))
	for _, c := range objs {
		ids = append(ids, c.ID)
		names = append(names, c.Name)
	}
	return gen.New(f.Pool).UpsertMetaCampaignNames(ctx, orgID, ids, names)
}
