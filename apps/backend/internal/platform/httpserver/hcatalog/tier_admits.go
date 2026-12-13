package hcatalog

// tier_admits.go — a category whose tickets do not admit (migration 0238,
// ticket_tiers.admits = false; spec 08_architecture/71 §4.3, §12): goods
// handed over by the ticket's barcode, such as a bottle of wine sold next to
// the entry ticket. Only an add-on category may be one, so a cart always
// keeps an entry ticket.
//
// A change of the flag on a category with sold tickets changes what those
// tickets do at the gate, so it is audited with the number of tickets it
// affects. Tickets already sent to MACS stay in MACS: the MACS export's
// revoked list names them from the moment of the change, and the MACS
// operator strikes them by hand. The clients (event center, bot) say so
// before the change.

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/audit"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/auth"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/httputil"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/logging"
)

// ErrCodeAdmitsRequiresAddon refuses a category that does not admit without
// being an add-on.
const ErrCodeAdmitsRequiresAddon = "tier.admits_requires_addon"

func writeAdmitsRequiresAddon(w http.ResponseWriter, r *http.Request) {
	httputil.WriteJSON(w, http.StatusUnprocessableEntity, httputil.ErrorEnvelopeWithDetails(
		ErrCodeAdmitsRequiresAddon,
		"only an add-on category can be one whose tickets do not admit: "+
			"a main category must keep an entry ticket in every cart", r,
		map[string]any{"field": "admits"},
	))
}

// newTierAddonFlag is the add-on flag of a new category for
// SetTicketTierFlags: nil (keep the default) unless it is an add-on.
func newTierAddonFlag(isAddon bool) *bool {
	if !isAddon {
		return nil
	}
	return &isAddon
}

// tierAdmits reads whether a category admits now, before a change of the
// flag: nil when the request does not touch it or the read fails (the change
// is then not audited, and a failed read is logged).
func (h *Handler) tierAdmits(ctx context.Context, tierID uuid.UUID, requested *bool) *bool {
	if requested == nil {
		return nil
	}
	goods, err := h.tierQueries.ListNonAdmittingTierIDs(ctx, []uuid.UUID{tierID})
	if err != nil {
		h.logger.Warn("tier: admits flag read failed (non-fatal)",
			slog.String("tier_id", tierID.String()), slog.String("error", err.Error()))
		return nil
	}
	admits := !goods[tierID]
	return &admits
}

// auditAdmitsChange records who changed whether a category's tickets admit,
// and how many sold tickets the change affects. Post-commit and best effort,
// like the price audit: a lost row is logged loudly.
func (h *Handler) auditAdmitsChange(ctx context.Context, r *http.Request, sessionID uuid.UUID, tier gen.TicketTierRow, from, to bool) {
	sold, err := h.tierQueries.CountActiveTierTickets(ctx, tier.ID)
	if err != nil {
		h.logger.Warn("tier: sold ticket count failed (non-fatal)",
			slog.String("tier_id", tier.ID.String()), slog.String("error", err.Error()))
		sold = -1
	}
	h.logger.Info("tier: admits changed",
		slog.String("tier_id", tier.ID.String()), slog.Bool("admits", to), slog.Int64("sold_tickets", sold))
	if h.audit == nil {
		return
	}
	actor, _ := auth.ActorFromContext(ctx)
	ev := audit.Event{
		OccurredAt:   time.Now().UTC(),
		ActorType:    "user",
		ActorID:      actor.ID,
		Action:       "v1.tier.admits.update",
		ResourceType: "ticket_tier",
		ResourceID:   tier.ID.String(),
		RequestID:    logging.RequestID(ctx),
		TraceID:      logging.TraceID(ctx),
		IP:           httputil.ExtractClientIP(r),
		Metadata: map[string]any{
			"session_id":   sessionID.String(),
			"tier_name":    tier.Name,
			"admits_from":  from,
			"admits_to":    to,
			"sold_tickets": sold,
		},
	}
	if err := h.audit.Write(ctx, ev); err != nil {
		h.logger.Error("tier: admits audit write failed — the change is NOT in the audit log",
			slog.String("tier_id", tier.ID.String()), slog.String("error", err.Error()))
	}
}
