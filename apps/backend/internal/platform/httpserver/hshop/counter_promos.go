package hshop

// counter_promos.go - the shop's counter promo (spec 08_architecture/74,
// shop/counter_promo.go, migration 0256). Every route needs shop.manage: the
// partner's codes are money.
//
//	GET   /v1/organizations/{org_id}/shop/counter-promos
//	POST  /v1/organizations/{org_id}/shop/counter-promos
//	GET   /v1/organizations/{org_id}/shop/counter-promos/{counter_promo_id}
//	PATCH /v1/organizations/{org_id}/shop/counter-promos/{counter_promo_id}
//	POST  /v1/organizations/{org_id}/shop/counter-promos/{counter_promo_id}/codes/preview
//	POST  /v1/organizations/{org_id}/shop/counter-promos/{counter_promo_id}/codes
//	GET   /v1/organizations/{org_id}/shop/counter-promos/{counter_promo_id}/codes/issued
//
// The codes arrive as JSON (`text`, `file_base64` or, for a save, `codes`) or
// as multipart/form-data with a `file` part; the server normalizes them
// itself (shop.NormalizeCounterCodes) whatever the client showed.

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/auth"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/csvexport"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/httputil"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/shop"
)

// counterCodesBodyBytes bounds a code upload (the platform's body limit is
// the same 1 MiB): 20000 codes of a usual length fit several times over.
const counterCodesBodyBytes = 1 << 20

func counterPromoIDs(w http.ResponseWriter, r *http.Request) (uuid.UUID, uuid.UUID, bool) {
	org, ok := orgID(w, r)
	if !ok {
		return org, uuid.Nil, false
	}
	id, ok := pathID(w, r, "counter_promo_id", shop.ErrCounterPromoNotFound)
	return org, id, ok
}

// HandleListCounterPromos serves GET .../shop/counter-promos.
func (h *Handler) HandleListCounterPromos(w http.ResponseWriter, r *http.Request) {
	org, ok := orgID(w, r)
	if !ok {
		return
	}
	items, now, err := h.o.Service.ListCounterPromos(r.Context(), org)
	if err != nil {
		h.fail(w, r, "list counter promos", err)
		return
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{"items": items, "server_now": now})
}

// HandleCreateCounterPromo serves POST .../shop/counter-promos: a draft.
func (h *Handler) HandleCreateCounterPromo(w http.ResponseWriter, r *http.Request) {
	org, ok := orgID(w, r)
	if !ok {
		return
	}
	var in shop.CounterPromoInput
	if !readBody(w, r, &in, false) {
		return
	}
	var createdBy *uuid.UUID
	if actor, ok := auth.ActorFromContext(r.Context()); ok && actor.Type == auth.ActorTypeUser {
		if id, err := uuid.Parse(actor.ID); err == nil {
			createdBy = &id
		}
	}
	p, err := h.o.Service.CreateCounterPromo(r.Context(), org, createdBy, in)
	if err != nil {
		h.fail(w, r, "create counter promo", err)
		return
	}
	h.writeAudit(r, "v1.shop.counter_promo.create", "shop_counter_promo", p.ID.String(), org, map[string]any{
		"excluded_batches": len(p.ExcludedBatchIDs), "has_valid_until": p.ValidUntil != nil, "has_partner_url": p.PartnerURL != nil,
	})
	httputil.WriteJSON(w, http.StatusCreated, p)
}

// HandleGetCounterPromo serves GET .../shop/counter-promos/{counter_promo_id}.
func (h *Handler) HandleGetCounterPromo(w http.ResponseWriter, r *http.Request) {
	org, id, ok := counterPromoIDs(w, r)
	if !ok {
		return
	}
	p, err := h.o.Service.GetCounterPromo(r.Context(), org, id)
	if err != nil {
		h.fail(w, r, "get counter promo", err)
		return
	}
	httputil.WriteJSON(w, http.StatusOK, p)
}

// HandlePatchCounterPromo serves PATCH .../shop/counter-promos/{counter_promo_id}.
func (h *Handler) HandlePatchCounterPromo(w http.ResponseWriter, r *http.Request) {
	org, id, ok := counterPromoIDs(w, r)
	if !ok {
		return
	}
	var in shop.CounterPromoPatch
	if !readBody(w, r, &in, false) {
		return
	}
	p, err := h.o.Service.PatchCounterPromo(r.Context(), org, id, in)
	if err != nil {
		h.fail(w, r, "patch counter promo", err)
		return
	}
	meta := map[string]any{"status": p.Status}
	if in.Status != nil {
		meta["status_changed"] = true
	}
	h.writeAudit(r, "v1.shop.counter_promo.update", "shop_counter_promo", p.ID.String(), org, meta)
	httputil.WriteJSON(w, http.StatusOK, p)
}

// counterCodesBody is the JSON form of a code upload: exactly one field.
type counterCodesBody struct {
	Text       *string  `json:"text"`
	FileBase64 *string  `json:"file_base64"`
	Codes      []string `json:"codes"`
}

func badCodesBody(w http.ResponseWriter, r *http.Request, msg string) {
	writeErr(w, r, http.StatusBadRequest, "shop.invalid_body", msg)
}

// readCounterCodes reads the codes of an upload as text: a JSON body with
// `text`, `file_base64` or (allowList) `codes`, or a multipart `file` part.
// A file is decoded by shop.DecodeCodesFile (UTF-8, UTF-16, Windows-1251).
func readCounterCodes(w http.ResponseWriter, r *http.Request, allowList bool) (string, bool) {
	mt, params, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if mt == "multipart/form-data" {
		return readCounterCodesFile(w, r, params["boundary"])
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, counterCodesBodyBytes+1))
	if err != nil || len(raw) > counterCodesBodyBytes {
		writeErr(w, r, http.StatusRequestEntityTooLarge, "shop.codes_too_large",
			"the codes are larger than 1 MiB; split the file and upload it in parts")
		return "", false
	}
	var in counterCodesBody
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil || dec.More() {
		badCodesBody(w, r, "the request body is not valid JSON for this route, send {\"text\": \"...\"} or a file")
		return "", false
	}
	n := 0
	if in.Text != nil {
		n++
	}
	if in.FileBase64 != nil {
		n++
	}
	if in.Codes != nil {
		if !allowList {
			badCodesBody(w, r, "send the codes as text or file_base64")
			return "", false
		}
		n++
	}
	if n != 1 {
		badCodesBody(w, r, "send exactly one of text, file_base64 or codes")
		return "", false
	}
	switch {
	case in.Text != nil:
		return *in.Text, true
	case in.FileBase64 != nil:
		b, err := base64.StdEncoding.DecodeString(strings.TrimSpace(*in.FileBase64))
		if err != nil {
			badCodesBody(w, r, "file_base64 is not valid base64")
			return "", false
		}
		return shop.DecodeCodesFile(b), true
	}
	if len(in.Codes) > shop.MaxCounterPromoUpload {
		h := shop.ErrCounterPromoTooManyCodes
		httputil.WriteJSON(w, h.Status, httputil.ErrorEnvelopeWithDetails(h.Code, h.Message, r, h.Details))
		return "", false
	}
	return strings.Join(in.Codes, "\n"), true
}

func readCounterCodesFile(w http.ResponseWriter, r *http.Request, boundary string) (string, bool) {
	if boundary == "" {
		badCodesBody(w, r, "the multipart body has no boundary")
		return "", false
	}
	r.Body = http.MaxBytesReader(w, r.Body, counterCodesBodyBytes+64<<10)
	//nolint:gosec // G120 false positive: the body is capped by MaxBytesReader above.
	if err := r.ParseMultipartForm(counterCodesBodyBytes + 64<<10); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeErr(w, r, http.StatusRequestEntityTooLarge, "shop.codes_too_large",
				"the file is larger than 1 MiB; split it and upload it in parts")
			return "", false
		}
		badCodesBody(w, r, "the multipart body could not be read")
		return "", false
	}
	defer func() { _ = r.MultipartForm.RemoveAll() }()
	f, _, err := r.FormFile("file")
	if err != nil {
		badCodesBody(w, r, "the multipart body has no `file` part")
		return "", false
	}
	defer func() { _ = f.Close() }()
	raw, err := io.ReadAll(io.LimitReader(f, counterCodesBodyBytes+1))
	if err != nil || len(raw) > counterCodesBodyBytes {
		writeErr(w, r, http.StatusRequestEntityTooLarge, "shop.codes_too_large",
			"the file is larger than 1 MiB; split it and upload it in parts")
		return "", false
	}
	return shop.DecodeCodesFile(raw), true
}

// HandlePreviewCounterPromoCodes serves POST .../codes/preview: the result of
// the normalization, nothing written.
func (h *Handler) HandlePreviewCounterPromoCodes(w http.ResponseWriter, r *http.Request) {
	org, id, ok := counterPromoIDs(w, r)
	if !ok {
		return
	}
	text, ok := readCounterCodes(w, r, false)
	if !ok {
		return
	}
	res, err := h.o.Service.PreviewCounterPromoCodes(r.Context(), org, id, text)
	if err != nil {
		h.fail(w, r, "preview counter promo codes", err)
		return
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{
		"accepted": res.Accepted, "rejected": res.Rejected,
		"accepted_count": len(res.Accepted), "rejected_count": len(res.Rejected),
	})
}

// HandleSaveCounterPromoCodes serves POST .../codes: the accepted codes are
// stored, the rest answered with their reason.
func (h *Handler) HandleSaveCounterPromoCodes(w http.ResponseWriter, r *http.Request) {
	org, id, ok := counterPromoIDs(w, r)
	if !ok {
		return
	}
	text, ok := readCounterCodes(w, r, true)
	if !ok {
		return
	}
	res, err := h.o.Service.SaveCounterPromoCodes(r.Context(), org, id, text)
	if err != nil {
		h.fail(w, r, "save counter promo codes", err)
		return
	}
	// The audit row never carries the codes themselves.
	h.writeAudit(r, "v1.shop.counter_promo.codes_upload", "shop_counter_promo", id.String(), org, map[string]any{
		"saved_count": res.SavedCount, "rejected_count": len(res.Rejected), "code_count": res.Promo.CodeCount,
	})
	httputil.WriteJSON(w, http.StatusOK, res)
}

// HandleCounterPromoIssuedCSV serves GET .../codes/issued: order number, code
// and when it was issued, in the shop's time zone (platform CSV rules: UTF-8
// with a BOM, `;`, formula protection).
func (h *Handler) HandleCounterPromoIssuedCSV(w http.ResponseWriter, r *http.Request) {
	org, id, ok := counterPromoIDs(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	p, lines, err := h.o.Service.IssuedCounterPromoCodes(ctx, org, id)
	if err != nil {
		h.fail(w, r, "counter promo csv", err)
		return
	}
	loc := time.UTC
	if st, err := h.o.Service.GetSettings(ctx, org); err == nil {
		if l, err := time.LoadLocation(shop.Timezone(st.ShopSettingsRow)); err == nil {
			loc = l
		}
	}
	locale := csvexport.LocaleFromRequest(r)
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="counter-promo-codes-%s.csv"`, p.ID.String()[:8]))
	w.Header().Set("Cache-Control", "no-store")
	cw := csvexport.NewWriter(w)
	if err := cw.WriteHeader(csvexport.Header(locale, csvexport.ColOrderNumber, csvexport.ColPromoCode, csvexport.ColDate)); err != nil {
		return
	}
	for _, l := range lines {
		order := csvexport.Cell{}
		if l.OrderNumber != nil {
			order = csvexport.Number(*l.OrderNumber)
		}
		if err := cw.WriteRow(order, csvexport.Text(l.Code), csvexport.DateTime(l.IssuedAt, loc)); err != nil {
			return
		}
	}
	h.writeAudit(r, "v1.shop.counter_promo.export", "shop_counter_promo", p.ID.String(), org, map[string]any{"rows": len(lines)})
	_ = cw.Flush()
}
