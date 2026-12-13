package eventbot

// arena_client_event_offers.go — the shop products an event sells with its
// tickets (spec 71 section 5): the list with its version, the replace of the
// whole list guarded by If-Match, and the shop's active products to pick from.

import (
	"context"
	"net/http"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/http/openapi"
)

func eventOffersPath(orgID, eventID uuid.UUID) string {
	return "/v1/organizations/" + orgID.String() + "/events/" + eventID.String() + "/shop-offers"
}

// EventShopOffers reads the offers of an event with the version of the list.
func (c *ArenaClient) EventShopOffers(ctx context.Context, jwt string, orgID, eventID uuid.UUID) (openapi.EventShopOffers, error) {
	var out openapi.EventShopOffers
	err := c.do(ctx, http.MethodGet, eventOffersPath(orgID, eventID), jwt, nil, &out)
	return out, err
}

// ReplaceEventShopOffers stores the whole list. version is the one read with
// the list; the server answers 409 event_shop.changed when it moved on.
func (c *ArenaClient) ReplaceEventShopOffers(ctx context.Context, jwt string, orgID, eventID uuid.UUID, version string, offers []openapi.EventShopOfferInput) (openapi.EventShopOffers, error) {
	var out openapi.EventShopOffers
	if offers == nil {
		offers = []openapi.EventShopOfferInput{}
	}
	err := c.do(withIfMatch(ctx, `"`+version+`"`), http.MethodPut, eventOffersPath(orgID, eventID), jwt,
		openapi.EventShopOffersReplaceRequest{Offers: offers}, &out)
	return out, err
}

// ActiveShopProducts reads the products of the organization's shop that are on
// sale; the caller keeps the physical ones.
func (c *ArenaClient) ActiveShopProducts(ctx context.Context, jwt string, orgID uuid.UUID) (openapi.ShopProductList, error) {
	var out openapi.ShopProductList
	err := c.do(ctx, http.MethodGet, shopBase(orgID)+"/products?status=active", jwt, nil, &out)
	return out, err
}
