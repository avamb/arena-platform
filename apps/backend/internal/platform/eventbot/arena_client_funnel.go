package eventbot

import (
	"context"
	"net/http"
	"net/url"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/http/openapi"
)

// SalesFunnel reads the funnel of one event, or of the whole organization when
// eventID is nil. An empty query is the server's default window (30 days).
func (c *ArenaClient) SalesFunnel(ctx context.Context, jwt string, orgID uuid.UUID, eventID *uuid.UUID, q url.Values) (openapi.SalesFunnelResponse, error) {
	var out openapi.SalesFunnelResponse
	path := "/v1/organizations/" + orgID.String()
	if eventID != nil {
		path += "/events/" + eventID.String()
	}
	path += "/funnel"
	if len(q) > 0 {
		path += "?" + q.Encode()
	}
	err := c.do(ctx, http.MethodGet, path, jwt, nil, &out)
	return out, err
}

// OutboundClicks reads the event's "Clicks to box offices" for a window.
func (c *ArenaClient) OutboundClicks(ctx context.Context, jwt string, orgID, eventID uuid.UUID, q url.Values) (openapi.OutboundClicksResponse, error) {
	var out openapi.OutboundClicksResponse
	path := "/v1/organizations/" + orgID.String() + "/events/" + eventID.String() + "/outbound-clicks"
	if len(q) > 0 {
		path += "?" + q.Encode()
	}
	err := c.do(ctx, http.MethodGet, path, jwt, nil, &out)
	return out, err
}
