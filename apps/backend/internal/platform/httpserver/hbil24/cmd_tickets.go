// cmd_tickets.go — Bil24-compatible ticket commands: SCAN_TICKET (barcode
// validation + scan recording). Extracted from bil24_compat.go by feature
// #476 so per-command files stay well under 700 lines. Feature #472
// (W1-A1c, spec §5 item 3 + §7.14) rewired SCAN_TICKET to the unified
// authenticateCommand path (fid → display_number → channel) and to search
// barcodes across ALL authorities (platform EAN-13 + legacy_bil24 imports),
// then enforce tickets → sessions → events.org_id == channel.OrgID with
// resultCode=-3 on any cross-tenant match.
package hbil24

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/refunds"
)

// ─────────────────────────────────────────────────────────────────────────────
// SCAN_TICKET — validate and record a barcode scan (ScanTicket)
// ─────────────────────────────────────────────────────────────────────────────

// handleBil24ScanTicket maps SCAN_TICKET to the barcode scan validation flow.
//
// Bil24 request fields used:
//   - fid      : sales_channels.display_number (spec §5.2)
//   - token    : bcrypt-verified against channel gateway_token_hash (spec §5)
//   - ticketId : barcode external_ref (any authority — spec §7.14)
//   - locale   : optional wire locale for description localization (spec §6)
//
// Resolution (spec §5 / §7.14):
//  1. authenticateCommand() resolves fid → channel, checks the token.
//  2. barcodeQueries.GetBarcodeByExternalRefAny() looks up the barcode
//     across every authority (WordPress-side clients don't know which one
//     minted the ticket).
//  3. If the barcode is linked to a platform ticket (barcode.TicketID != nil),
//     the handler walks tickets → sessions → events.org_id and rejects any
//     match whose owning org differs from the fid channel's org
//     (resultCode=-3 / bil24.not_found).
//  4. active → mark scanned; scanned/revoked → resultCode=-2.
//
// Response on success:
//
//	{ "resultCode": 0, "command": "SCAN_TICKET", "scanStatus": "OK", "ticketId": "..." }
func (h *Handler) handleBil24ScanTicket(w http.ResponseWriter, r *http.Request, req bil24Request) {
	sq := h.scanQuerier()
	if sq == nil {
		writeBil24JSON(w, http.StatusOK, bil24Error(
			req.Command, ResultCodeInternalError,
			h.localizeDesc(req.Locale, "", "bil24.internal",
				"scan service unavailable", nil),
		))
		return
	}

	ctx := r.Context()

	// Feature #472 (W1-A1c, spec §5 item 3): SCAN_TICKET runs through the
	// unified authenticate path. When requireToken=false and no fid
	// resolves, the pre-W1 unauthenticated code path is preserved for the
	// unit-test suites that don't wire channelQ; production wiring always
	// sets channelQ so the credential gate always runs.
	channel, authed := h.authenticateCommand(ctx, w, req)
	if h.requireToken && !authed {
		return // envelope already written
	}

	if strings.TrimSpace(req.TicketID) == "" {
		writeBil24JSON(w, http.StatusOK, bil24Error(
			req.Command, ResultCodeInvalidRequest,
			h.localizeDesc(req.Locale, gwDefaultLocale(channel),
				"bil24.invalid_request", "ticketId is required", nil),
		))
		return
	}

	// Feature #472 (spec §7.14): look up the barcode across all authorities
	// in a single round-trip. The WordPress clients pass whatever string
	// they received on issuance (an EAN-13 for platform tickets, a
	// legacy_bil24 external ref for imported batches) and do not know which
	// authority minted it.
	barcode, err := sq.GetBarcodeByExternalRefAny(ctx, req.TicketID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			writeBil24JSON(w, http.StatusOK, bil24Error(
				req.Command, ResultCodeNotFound,
				h.localizeDesc(req.Locale, gwDefaultLocale(channel),
					"bil24.not_found", "ticket not found", nil),
			))
			return
		}
		h.logger.Error("bil24_compat: SCAN_TICKET: barcode lookup failed",
			slog.String("ticket_id", req.TicketID),
			slog.String("error", err.Error()),
		)
		writeBil24JSON(w, http.StatusOK, bil24Error(
			req.Command, ResultCodeInternalError,
			h.localizeDesc(req.Locale, gwDefaultLocale(channel),
				"bil24.internal", "failed to look up ticket", nil),
		))
		return
	}

	// A sample e-ticket (migration 0119) carries a real code in the 'sample'
	// authority and never a ticket: the gate must say so and admit nobody,
	// and the code must stay scannable for the next demonstration — so it
	// is never marked scanned. Only a querier that can name the authority
	// (the real one) makes the call; the pre-#472 fakes cannot and skip it.
	if barcode.TicketID == nil {
		if aq, ok := sq.(barcodeAuthorityQuerier); ok {
			authority, aErr := aq.GetBarcodeAuthorityByID(ctx, barcode.AuthorityID)
			if aErr == nil && authority.Type == sampleAuthorityType {
				writeBil24JSON(w, http.StatusOK, bil24Error(
					req.Command, ResultCodeInvalidRequest,
					h.localizeDesc(req.Locale, gwDefaultLocale(channel),
						"bil24.sample_ticket", "sample ticket, not valid for entry", nil),
				))
				return
			}
		}
	}

	// Feature #472 (spec §5 item 3 + §7.14): org-scope enforcement. When
	// the caller was authenticated (authed=true, so channel is known) and
	// the barcode is linked to a platform ticket, walk tickets → sessions
	// → events.org_id and reject any match owned by a different tenant.
	// The check is skipped for unauthenticated legacy dev-mode calls
	// (authed=false, requireToken=false) since there is no channel to
	// scope against.
	if authed && barcode.TicketID != nil && h.resDeps.CtxQ != nil {
		ticket, tErr := sq.GetTicketByID(ctx, *barcode.TicketID)
		if tErr != nil {
			// A dangling barcode.ticket_id is a data-integrity bug we log
			// but do not surface — treat as not-found for the caller.
			if errors.Is(tErr, pgx.ErrNoRows) {
				writeBil24JSON(w, http.StatusOK, bil24Error(
					req.Command, ResultCodeNotFound,
					h.localizeDesc(req.Locale, gwDefaultLocale(channel),
						"bil24.not_found", "ticket not found", nil),
				))
				return
			}
			h.logger.Error("bil24_compat: SCAN_TICKET: ticket lookup for org check failed",
				slog.String("ticket_id", barcode.TicketID.String()),
				slog.String("error", tErr.Error()),
			)
			writeBil24JSON(w, http.StatusOK, bil24Error(
				req.Command, ResultCodeInternalError,
				h.localizeDesc(req.Locale, gwDefaultLocale(channel),
					"bil24.internal", "failed to resolve ticket", nil),
			))
			return
		}
		sessCtx, sErr := h.resDeps.CtxQ.GetSessionOrgContext(ctx, ticket.SessionID)
		if sErr != nil {
			if errors.Is(sErr, pgx.ErrNoRows) {
				writeBil24JSON(w, http.StatusOK, bil24Error(
					req.Command, ResultCodeNotFound,
					h.localizeDesc(req.Locale, gwDefaultLocale(channel),
						"bil24.not_found", "ticket not found", nil),
				))
				return
			}
			h.logger.Error("bil24_compat: SCAN_TICKET: session org lookup failed",
				slog.String("session_id", ticket.SessionID.String()),
				slog.String("error", sErr.Error()),
			)
			writeBil24JSON(w, http.StatusOK, bil24Error(
				req.Command, ResultCodeInternalError,
				h.localizeDesc(req.Locale, gwDefaultLocale(channel),
					"bil24.internal", "failed to resolve session", nil),
			))
			return
		}
		if sessCtx.OrgID != channel.OrgID {
			h.logger.Warn("bil24_compat: SCAN_TICKET: cross-tenant scan rejected",
				slog.String("ticket_id", barcode.TicketID.String()),
				slog.String("channel_org", channel.OrgID.String()),
				slog.String("ticket_org", sessCtx.OrgID.String()),
				slog.Int64("fid_display_number", channel.DisplayNumber),
			)
			writeBil24JSON(w, http.StatusOK, bil24Error(
				req.Command, ResultCodeNotFound,
				h.localizeDesc(req.Locale, gwDefaultLocale(channel),
					"bil24.not_found",
					"ticket not found in this channel's organization", nil),
			))
			return
		}
	}

	// From here the ticket row is locked: its status, the barcode and the mark
	// are one transaction, so a cancellation or a refund of the ticket is
	// either seen below or waits for this scan and sees it.
	commit := func() error { return nil }
	if barcode.TicketID != nil {
		tx, locked, lErr := h.lockScanTicket(ctx, barcode.ID, *barcode.TicketID)
		if tx != nil {
			defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
		}
		if lErr != nil {
			h.logger.Error("bil24_compat: SCAN_TICKET: ticket lock failed",
				slog.String("ticket_id", barcode.TicketID.String()),
				slog.String("error", lErr.Error()),
			)
			writeBil24JSON(w, http.StatusOK, bil24Error(
				req.Command, ResultCodeInternalError,
				h.localizeDesc(req.Locale, gwDefaultLocale(channel),
					"bil24.internal", "failed to resolve ticket", nil),
			))
			return
		}
		if tx != nil {
			sq, barcode = h.barcodeQueries.WithTx(tx), locked
			commit = func() error { return tx.Commit(ctx) }
		}
	}

	// A cancelled or transferred ticket is not admitted even when its barcode
	// row is still 'active' (the barcode revoke is a separate step and can lag
	// or fail). The ticket status is the authority. A review_hold is a flag on
	// an ACTIVE ticket and stays valid.
	if barcode.TicketID != nil {
		tk, tkErr := sq.GetTicketByID(ctx, *barcode.TicketID)
		switch {
		case tkErr == nil:
			if tk.Status != "active" {
				writeBil24JSON(w, http.StatusOK, bil24Error(
					req.Command, ResultCodeInvalidRequest,
					h.localizeDesc(req.Locale, gwDefaultLocale(channel),
						"bil24.invalid_request", "ticket is not active", nil),
				))
				return
			}
		case errors.Is(tkErr, pgx.ErrNoRows):
			// Dangling link: handled like the org check above does.
			writeBil24JSON(w, http.StatusOK, bil24Error(
				req.Command, ResultCodeNotFound,
				h.localizeDesc(req.Locale, gwDefaultLocale(channel),
					"bil24.not_found", "ticket not found", nil),
			))
			return
		default:
			h.logger.Error("bil24_compat: SCAN_TICKET: ticket status lookup failed",
				slog.String("ticket_id", barcode.TicketID.String()),
				slog.String("error", tkErr.Error()),
			)
			writeBil24JSON(w, http.StatusOK, bil24Error(
				req.Command, ResultCodeInternalError,
				h.localizeDesc(req.Locale, gwDefaultLocale(channel),
					"bil24.internal", "failed to resolve ticket", nil),
			))
			return
		}
	}

	// A ticket of a category whose tickets do not admit (migration 0238) is
	// goods handed over by its barcode: the gate admits nobody with it and
	// the code is not marked scanned. Only a querier that can read the flag
	// (the real one) makes the call; the pre-0238 fakes cannot and skip it.
	// When the flag cannot be read nobody is admitted: -99, so the gate
	// scans again, and the barcode stays unscanned.
	if barcode.TicketID != nil {
		goods, gErr := h.scanTicketIsGoods(ctx, sq, *barcode.TicketID)
		switch {
		case errors.Is(gErr, pgx.ErrNoRows):
			writeBil24JSON(w, http.StatusOK, bil24Error(
				req.Command, ResultCodeNotFound,
				h.localizeDesc(req.Locale, gwDefaultLocale(channel),
					"bil24.not_found", "ticket not found", nil),
			))
			return
		case gErr != nil:
			h.logger.Error("bil24_compat: SCAN_TICKET: admits lookup failed",
				slog.String("ticket_id", barcode.TicketID.String()),
				slog.String("error", gErr.Error()),
			)
			writeBil24JSON(w, http.StatusOK, bil24Error(
				req.Command, ResultCodeInternalError,
				h.localizeDesc(req.Locale, gwDefaultLocale(channel),
					"bil24.internal", "failed to resolve ticket", nil),
			))
			return
		case goods:
			writeBil24JSON(w, http.StatusOK, bil24Error(
				req.Command, ResultCodeInvalidRequest,
				h.localizeDesc(req.Locale, gwDefaultLocale(channel),
					"bil24.ticket_not_admitting", "not an entry ticket: goods to hand over", nil),
			))
			return
		}
	}

	// Guard against already-scanned barcodes (spec §7.14: keep the
	// existing -2 semantic for double-scan detection).
	if barcode.Status == "scanned" {
		writeBil24JSON(w, http.StatusOK, bil24Error(
			req.Command, ResultCodeInvalidRequest,
			h.localizeDesc(req.Locale, gwDefaultLocale(channel),
				"bil24.invalid_request", "ticket already scanned", nil),
		))
		return
	}

	// Guard against revoked barcodes.
	if barcode.Status == "revoked" {
		writeBil24JSON(w, http.StatusOK, bil24Error(
			req.Command, ResultCodeInvalidRequest,
			h.localizeDesc(req.Locale, gwDefaultLocale(channel),
				"bil24.invalid_request", "ticket has been revoked", nil),
		))
		return
	}

	// Atomically mark as scanned.
	scanned, err := sq.MarkBarcodeScanned(ctx, barcode.ID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			writeBil24JSON(w, http.StatusOK, bil24Error(
				req.Command, ResultCodeInvalidRequest,
				h.localizeDesc(req.Locale, gwDefaultLocale(channel),
					"bil24.invalid_request", "ticket already scanned", nil),
			))
			return
		}
		h.scanNotRecorded(w, req, channel, barcode.ID, err)
		return
	}
	if err := commit(); err != nil {
		h.scanNotRecorded(w, req, channel, barcode.ID, err)
		return
	}
	sq = h.scanQuerier()

	h.logger.Info("bil24_compat: SCAN_TICKET: scan recorded",
		slog.String("barcode_id", scanned.ID.String()),
		slog.String("external_ref", scanned.ExternalRef),
	)

	scanResult := map[string]any{
		"scanStatus": "OK",
		"ticketId":   req.TicketID,
	}
	if scanned.TicketID != nil {
		// Spec §4 / §7.14: platformTicketId on the wire is the int64
		// tickets.system_ticket_id (migration 0088), not the internal UUID.
		// Load the ticket row so we can emit the stable bigint identity that
		// legacy Bil24 clients expect. Fall back to the UUID string when the
		// ticket queries handle is absent (unit tests) or the row cannot be
		// read (rare — the barcode.TicketID FK guarantees it exists on the
		// production path) so a hiccup never black-holes an otherwise
		// successful scan.
		if trow, terr := sq.GetTicketByID(ctx, *scanned.TicketID); terr == nil {
			scanResult["platformTicketId"] = trow.SystemTicketID
		} else {
			h.logger.Warn("bil24_compat: SCAN_TICKET: ticket lookup for platformTicketId failed; falling back to UUID string",
				slog.String("ticket_id", scanned.TicketID.String()),
				slog.String("error", terr.Error()),
			)
			scanResult["platformTicketId"] = TranslatePlatformID(*scanned.TicketID)
		}
	}
	if scanned.ScannedAt != nil {
		scanResult["scannedAt"] = scanned.ScannedAt.UTC().Format(time.RFC3339)
	}

	writeBil24JSON(w, http.StatusOK, bil24OK(req.Command, scanResult))
}

// scanNotRecorded answers a scan whose mark was not written: nobody is let in.
func (h *Handler) scanNotRecorded(w http.ResponseWriter, req bil24Request, channel gen.SalesChannelRow, barcodeID uuid.UUID, err error) {
	h.logger.Error("bil24_compat: SCAN_TICKET: mark scanned failed",
		slog.String("barcode_id", barcodeID.String()),
		slog.String("error", err.Error()),
	)
	writeBil24JSON(w, http.StatusOK, bil24Error(
		req.Command, ResultCodeInternalError,
		h.localizeDesc(req.Locale, gwDefaultLocale(channel),
			"bil24.internal", "failed to record scan", nil),
	))
}

// lockScanTicket opens the scan's transaction, locks the ticket row
// (refunds.LockTicketTx, the lock every money decision takes) and re-reads
// the barcode under it. tx is nil for a handler without a database (an
// injected querier); the caller rolls back a tx it gets, with an error too.
func (h *Handler) lockScanTicket(ctx context.Context, barcodeID, ticketID uuid.UUID) (pgx.Tx, gen.BarcodeRow, error) {
	if h.scanQ != nil || h.barcodeQueries == nil || h.orderDeps.Pool == nil {
		return nil, gen.BarcodeRow{}, nil
	}
	tx, err := h.orderDeps.Pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return nil, gen.BarcodeRow{}, err
	}
	if err := refunds.LockTicketTx(ctx, tx, ticketID); err != nil {
		return tx, gen.BarcodeRow{}, err
	}
	barcode, err := h.barcodeQueries.WithTx(tx).GetBarcodeByID(ctx, barcodeID)
	return tx, barcode, err
}

// scanQuerier returns the ScanQuerier used by handleBil24ScanTicket. The
// injected h.scanQ wins so unit tests can substitute a deterministic fake;
// otherwise the handler falls back to the concrete *gen.Queries that
// production wiring passes via New()/bil24_shims.go. Returns nil only when
// neither is set, in which case the handler self-gates with a -99
// "scan service unavailable" envelope.
// sampleAuthorityType is barcode_authorities.type of a sample e-ticket's
// code (migration 0119, hsample.SampleAuthorityType).
const sampleAuthorityType = "sample"

// barcodeAuthorityQuerier is the optional extension of ScanQuerier the
// sample check needs; *gen.Queries satisfies it.
type barcodeAuthorityQuerier interface {
	GetBarcodeAuthorityByID(ctx context.Context, id uuid.UUID) (gen.BarcodeAuthorityRow, error)
}

// nonAdmittingTierQuerier is the optional extension of ScanQuerier the
// goods check needs; *gen.Queries satisfies it.
type nonAdmittingTierQuerier interface {
	ListNonAdmittingTierIDs(ctx context.Context, tierIDs []uuid.UUID) (map[uuid.UUID]bool, error)
}

// scanTicketIsGoods reports whether a ticket belongs to a category whose
// tickets do not admit. A failed read is an error: the gate cannot tell, so
// the caller admits nobody and leaves the barcode unscanned. A ticket row
// that does not exist is pgx.ErrNoRows, for the caller to answer as unknown.
func (h *Handler) scanTicketIsGoods(ctx context.Context, sq ScanQuerier, ticketID uuid.UUID) (bool, error) {
	nq, ok := sq.(nonAdmittingTierQuerier)
	if !ok {
		return false, nil
	}
	ticket, err := sq.GetTicketByID(ctx, ticketID)
	if err != nil {
		return false, err
	}
	if ticket.TierID == nil {
		return false, nil
	}
	goods, err := nq.ListNonAdmittingTierIDs(ctx, []uuid.UUID{*ticket.TierID})
	if err != nil {
		return false, err
	}
	return goods[*ticket.TierID], nil
}

func (h *Handler) scanQuerier() ScanQuerier {
	if h.scanQ != nil {
		return h.scanQ
	}
	if h.barcodeQueries != nil {
		return h.barcodeQueries
	}
	return nil
}

// gwDefaultLocale extracts the channel's default_locale (spec §5.1) from a
// SalesChannelRow when authentication resolved one, or returns "" when the
// caller is in the unauthenticated pre-W1 pass-through branch. Split out
// so every localizeDesc callsite in the SCAN_TICKET handler stays a
// single line.
func gwDefaultLocale(ch gen.SalesChannelRow) string {
	if ch.ID == uuid.Nil {
		return ""
	}
	return parseGatewaySettings(ch.Settings).DefaultLocale
}
