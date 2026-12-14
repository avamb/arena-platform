package eventbot

import (
	"context"
	"net/http"
	"net/url"
	"slices"
	"strconv"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/http/openapi"
)

func (c *ArenaClient) canListHandovers(ctx context.Context, jwt string, orgID uuid.UUID) bool {
	var out openapi.OrgMeResponse
	err := c.do(ctx, http.MethodGet, "/v1/organizations/"+orgID.String()+"/me", jwt, nil, &out)
	return err == nil && slices.Contains(out.Permissions, "shop.handover")
}

type handoverScope struct {
	org, event, session uuid.UUID
}

func (s handoverScope) path() string {
	return "/v1/organizations/" + s.org.String() + "/events/" + s.event.String() +
		"/sessions/" + s.session.String() + "/handovers"
}

func (c *ArenaClient) sessionHandovers(ctx context.Context, jwt string, scope handoverScope, query string, limit, offset int) (openapi.SessionHandoverList, error) {
	var out openapi.SessionHandoverList
	params := url.Values{"limit": {strconv.Itoa(limit)}, "offset": {strconv.Itoa(offset)}}
	path := scope.path()
	suffix := "?" + params.Encode()
	if query != "" {
		err := c.do(ctx, http.MethodPost, path+"/search"+suffix, jwt, openapi.SessionHandoverSearch{Query: &query}, &out)
		return out, err
	}
	err := c.do(ctx, http.MethodGet, path+suffix, jwt, nil, &out)
	return out, err
}

func (c *ArenaClient) markSessionHandover(ctx context.Context, jwt string, scope handoverScope, target handoverTarget) error {
	return c.do(ctx, http.MethodPut, scope.path()+target.path(), jwt, nil, nil)
}

func (c *ArenaClient) unmarkSessionHandover(ctx context.Context, jwt string, scope handoverScope, target handoverTarget, reason string) error {
	return c.do(ctx, http.MethodPost, scope.path()+target.path()+"/unmark", jwt, openapi.SessionHandoverUnmark{Reason: reason}, nil)
}
