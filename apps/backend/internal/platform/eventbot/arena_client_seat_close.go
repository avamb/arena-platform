package eventbot

// arena_client_seat_close.go — the read behind the bot's "Closed seats"
// screens (seat_close.go): every seat of a date with its section, row,
// number and status. Closing and opening go through the seat batches of
// arena_client_seat_layout.go (CreateSeatBatch, RevertSeatBatch).

import (
	"context"
	"net/http"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/http/openapi"
)

// SessionSeatsAdmin lists every seat of a session (GET
// /v1/event-sessions/{id}/seats/admin), standing places included.
func (c *ArenaClient) SessionSeatsAdmin(ctx context.Context, jwt string, sessionID uuid.UUID) (openapi.AdminSeatsResponse, error) {
	var out openapi.AdminSeatsResponse
	err := c.do(ctx, http.MethodGet, "/v1/event-sessions/"+sessionID.String()+"/seats/admin", jwt, nil, &out)
	return out, err
}
