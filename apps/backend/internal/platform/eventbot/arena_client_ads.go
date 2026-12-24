package eventbot

import (
	"context"
	"net/http"
	"strconv"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/http/openapi"
)

// MetaAdsSummary reads the weekly summary of the organization's Meta ad account.
func (c *ArenaClient) MetaAdsSummary(ctx context.Context, jwt string, orgID uuid.UUID) (openapi.MetaAdsSummary, error) {
	var out openapi.MetaAdsSummary
	err := c.do(ctx, http.MethodGet, "/v1/organizations/"+orgID.String()+"/integrations/meta/ads/summary", jwt, nil, &out)
	return out, err
}

// MetaAds reads the campaigns, ad sets and ads of the last days (7, 14, 30, 90).
func (c *ArenaClient) MetaAds(ctx context.Context, jwt string, orgID uuid.UUID, days int) (openapi.MetaAdsReport, error) {
	var out openapi.MetaAdsReport
	err := c.do(ctx, http.MethodGet, "/v1/organizations/"+orgID.String()+"/integrations/meta/ads?days="+strconv.Itoa(days), jwt, nil, &out)
	return out, err
}
