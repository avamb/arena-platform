// media.go implements the /v1/media endpoints (feature #286, G-2):
//
//	POST   /v1/media               — multipart upload, returns media_object (media.write)
//	GET    /v1/media/{id}          — metadata + signed download URL          (media.read)
//	DELETE /v1/media/{id}          — soft-delete                             (media.delete)
//	GET    /v1/media-files/{id}    — signature-gated download stream         (no auth)
package hmedia

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/storage"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/httputil"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/mediastore"
)

// DefaultUploadMaxBytes is the body cap of POST /v1/media when
// MEDIA_UPLOAD_MAX_BYTES is not set (32 MiB).
const DefaultUploadMaxBytes int64 = 32 * 1024 * 1024

const signedURLTTL = 7 * time.Minute

type mediaObjectResponse struct {
	ID             string  `json:"id"`
	OrgID          *string `json:"org_id"`
	OwnerType      string  `json:"owner_type"`
	OwnerID        *string `json:"owner_id"`
	StorageBackend string  `json:"storage_backend"`
	StorageKey     string  `json:"storage_key"`
	ContentType    string  `json:"content_type"`
	ByteSize       int64   `json:"byte_size"`
	ChecksumSHA256 string  `json:"checksum_sha256"`
	Width          *int32  `json:"width"`
	Height         *int32  `json:"height"`
	CreatedAt      string  `json:"created_at"`
	SignedURL      string  `json:"signed_url,omitempty"`
	SignedURLTTLs  int64   `json:"signed_url_ttl_seconds,omitempty"`
}

func mediaObjectFromRow(obj mediastore.Object) mediaObjectResponse {
	var orgID, ownerID *string
	if obj.OrgID != nil {
		s := obj.OrgID.String()
		orgID = &s
	}
	if obj.OwnerID != nil {
		s := obj.OwnerID.String()
		ownerID = &s
	}
	return mediaObjectResponse{
		ID:             obj.ID.String(),
		OrgID:          orgID,
		OwnerType:      obj.OwnerType,
		OwnerID:        ownerID,
		StorageBackend: obj.StorageBackend,
		StorageKey:     obj.StorageKey,
		ContentType:    obj.ContentType,
		ByteSize:       obj.ByteSize,
		ChecksumSHA256: obj.ChecksumSHA256,
		Width:          obj.Width,
		Height:         obj.Height,
		CreatedAt:      obj.CreatedAt.UTC().Format(time.RFC3339Nano),
	}
}

// CreateMedia serves POST /v1/media.
func (h *Handler) CreateMedia(w http.ResponseWriter, r *http.Request) {
	if h.media == nil {
		httputil.WriteJSON(w, http.StatusServiceUnavailable, httputil.ErrorEnvelope(
			"media.storage_unavailable", "media storage backend is not configured", r,
		))
		return
	}
	ctx := r.Context()

	limit := h.uploadLimit()
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	//nolint:gosec // G120 false positive: the body is capped by MaxBytesReader above.
	if err := r.ParseMultipartForm(8 * 1024 * 1024); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			httputil.WriteJSON(w, http.StatusRequestEntityTooLarge, httputil.ErrorEnvelope(
				"http.payload_too_large", fmt.Sprintf("request body exceeds the %d-byte limit", limit), r,
			))
			return
		}
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope(
			"media.invalid_multipart", "cannot parse multipart form: "+err.Error(), r,
		))
		return
	}

	ownerType := strings.TrimSpace(r.FormValue("owner_type"))
	if _, ok := mediastore.AllowedOwnerTypes[ownerType]; !ok {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope(
			"media.invalid_owner_type",
			fmt.Sprintf("owner_type must be one of org_logo, event_poster, artist_photo, seating_plan_svg, session_poster, event_gallery, event_report, shop_product, shop_digital, event_series; got %q", ownerType),
			r,
		))
		return
	}

	var ownerID *uuid.UUID
	if raw := strings.TrimSpace(r.FormValue("owner_id")); raw != "" {
		id, err := uuid.Parse(raw)
		if err != nil {
			httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope(
				"media.invalid_owner_id", "owner_id must be a valid UUID", r,
			))
			return
		}
		ownerID = &id
	}

	var orgID *uuid.UUID
	if raw := strings.TrimSpace(r.FormValue("org_id")); raw != "" {
		id, err := uuid.Parse(raw)
		if err != nil {
			httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope(
				"media.invalid_org_id", "org_id must be a valid UUID", r,
			))
			return
		}
		orgID = &id
		// The upload is filed under that organization: only its members
		// may do so. Checked before any byte reaches storage.
		if h.rowOrgAccess == nil {
			httputil.WriteJSON(w, http.StatusServiceUnavailable, httputil.ErrorEnvelope(
				"dependency.org_access_unavailable", "organization access guard is not configured", r,
			))
			return
		}
		if !h.rowOrgAccess(w, r, id, false, "media.org_not_found", "organization not found") {
			return
		}
	}

	file, header, err := r.FormFile("file")
	if err != nil {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope(
			"media.missing_file", "request must include a multipart 'file' part", r,
		))
		return
	}
	defer func() { _ = file.Close() }()

	contentType := strings.TrimSpace(r.FormValue("content_type"))
	if contentType == "" {
		contentType = header.Header.Get("Content-Type")
	}
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	if mt, _, perr := mime.ParseMediaType(contentType); perr == nil {
		contentType = mt
	}
	// A client that names no type (Go's multipart CreateFormFile always
	// writes application/octet-stream) still uploads a real PNG or JPEG;
	// the stored type then drives every later "is it an image" check — the
	// import's poster side-load, the signed download's Content-Type — so
	// it is sniffed from the bytes rather than recorded as unknown.
	body := bufio.NewReader(file)
	if contentType == "application/octet-stream" {
		if head, _ := body.Peek(512); len(head) > 0 {
			if sniffed := http.DetectContentType(head); sniffed != "application/octet-stream" {
				contentType, _, _ = mime.ParseMediaType(sniffed)
			}
		}
	}

	key, err := mediastore.NewStorageKey(ownerType)
	if err != nil {
		h.logger.Error("media: key generation failed", slog.String("error", err.Error()))
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
			"media.key_failed", "failed to generate storage key", r,
		))
		return
	}

	checksum, size, err := h.media.PutAndStream(ctx, key, contentType, body)
	if err != nil {
		h.logger.Error("media: storage put failed", slog.String("error", err.Error()))
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
			"media.put_failed", "failed to write object bytes to storage backend", r,
		))
		return
	}
	if size <= 0 {
		_ = h.media.Storage().Delete(ctx, key)
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope(
			"media.empty_file", "uploaded file is empty", r,
		))
		return
	}

	// A picture's pixel size, read from its header (the upload is a
	// seekable multipart file, so the bytes are read again from the start).
	// The storefront reserves a card's aspect from it; a file that is not a
	// readable picture simply has none.
	var width, height *int32
	if strings.HasPrefix(contentType, "image/") {
		if _, serr := file.Seek(0, io.SeekStart); serr == nil {
			width, height = mediastore.ImageDimensions(file)
		}
	}

	obj, err := h.media.Insert(ctx, mediastore.InsertInput{
		OrgID:          orgID,
		OwnerType:      ownerType,
		OwnerID:        ownerID,
		StorageBackend: h.media.Backend(),
		StorageKey:     key,
		ContentType:    contentType,
		ByteSize:       size,
		ChecksumSHA256: checksum,
		Width:          width,
		Height:         height,
	})
	if err != nil {
		_ = h.media.Storage().Delete(ctx, key)
		h.logger.Error("media: insert failed", slog.String("error", err.Error()))
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
			"media.insert_failed", "failed to record media object metadata", r,
		))
		return
	}

	httputil.WriteJSON(w, http.StatusCreated, map[string]any{
		"media_object": mediaObjectFromRow(obj),
	})
}

// GetMedia serves GET /v1/media/{id}.
func (h *Handler) GetMedia(w http.ResponseWriter, r *http.Request) {
	if h.media == nil {
		httputil.WriteJSON(w, http.StatusServiceUnavailable, httputil.ErrorEnvelope(
			"media.storage_unavailable", "media storage backend is not configured", r,
		))
		return
	}
	ctx := r.Context()

	id, ok := httputil.UUIDPathParam(w, r, "id")
	if !ok {
		return
	}
	obj, err := h.media.GetByID(ctx, id)
	if err != nil {
		if errors.Is(err, mediastore.ErrNotFound) {
			httputil.WriteJSON(w, http.StatusNotFound, httputil.ErrorEnvelope(
				"media.not_found", "media object not found", r,
			))
			return
		}
		h.logger.Error("media: get failed", slog.String("error", err.Error()))
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
			"media.get_failed", "failed to fetch media object", r,
		))
		return
	}
	// A hall plan source has no link of its own: it is read only through
	// the plan intake routes (spec 64 section 2.1).
	if obj.OwnerType == mediastore.OwnerVenuePlanSource {
		writeMediaNotFound(w, r)
		return
	}
	if !h.mediaOrgAllowed(w, r, obj.OrgID, false) {
		return
	}

	signedURL, err := h.media.SignedURL(id, obj.StorageKey, signedURLTTL)
	if err != nil {
		h.logger.Error("media: signing failed", slog.String("error", err.Error()))
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
			"media.signing_failed", "failed to build signed download URL", r,
		))
		return
	}

	resp := mediaObjectFromRow(obj)
	resp.SignedURL = h.absoluteSignedURL(signedURL)
	resp.SignedURLTTLs = int64(signedURLTTL.Seconds())
	httputil.WriteJSON(w, http.StatusOK, map[string]any{
		"media_object": resp,
	})
}

// DeleteMedia serves DELETE /v1/media/{id}.
func (h *Handler) DeleteMedia(w http.ResponseWriter, r *http.Request) {
	if h.media == nil {
		httputil.WriteJSON(w, http.StatusServiceUnavailable, httputil.ErrorEnvelope(
			"media.storage_unavailable", "media storage backend is not configured", r,
		))
		return
	}
	ctx := r.Context()

	id, ok := httputil.UUIDPathParam(w, r, "id")
	if !ok {
		return
	}
	obj, err := h.media.GetByID(ctx, id)
	if err != nil {
		if errors.Is(err, mediastore.ErrNotFound) {
			writeMediaNotFound(w, r)
			return
		}
		h.logger.Error("media: get before delete failed", slog.String("error", err.Error()))
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
			"media.delete_failed", "failed to soft-delete media object", r,
		))
		return
	}
	if !h.mediaOrgAllowed(w, r, obj.OrgID, true) {
		return
	}
	if obj.OwnerType == mediastore.OwnerPaymentReceipt {
		// An archived provider receipt is dispute evidence (spec 51 section
		// 2): the organization is a party to the dispute, so it never deletes it.
		httputil.WriteJSON(w, http.StatusConflict, httputil.ErrorEnvelope(
			"media.receipt_not_deletable", "an archived payment receipt cannot be deleted", r,
		))
		return
	}
	if obj.OwnerType == mediastore.OwnerVenuePlanSource {
		// A file of a hall plan intake stays while its plan lives (spec 64
		// section 4.3): the generator may rebuild the plan from it.
		httputil.WriteJSON(w, http.StatusConflict, httputil.ErrorEnvelope(
			"media.venue_plan_source_not_deletable", "a file of a hall plan intake cannot be deleted here", r,
		))
		return
	}

	if err := h.media.SoftDelete(ctx, id); err != nil {
		if errors.Is(err, mediastore.ErrNotFound) {
			httputil.WriteJSON(w, http.StatusNotFound, httputil.ErrorEnvelope(
				"media.not_found", "media object not found", r,
			))
			return
		}
		h.logger.Error("media: soft-delete failed", slog.String("error", err.Error()))
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
			"media.delete_failed", "failed to soft-delete media object", r,
		))
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// DownloadMedia serves GET /v1/media-files/{id} (no auth — signature is the credential).
// The optional w query parameter asks for a resized copy of a JPEG or PNG.
func (h *Handler) DownloadMedia(w http.ResponseWriter, r *http.Request) {
	if h.media == nil {
		httputil.WriteJSON(w, http.StatusServiceUnavailable, httputil.ErrorEnvelope(
			"media.storage_unavailable", "media storage backend is not configured", r,
		))
		return
	}
	ctx := r.Context()

	idStr := strings.TrimSpace(chi.URLParam(r, "id"))
	id, err := uuid.Parse(idStr)
	if err != nil {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope(
			"media.invalid_id", "media id must be a valid UUID", r,
		))
		return
	}

	expires := strings.TrimSpace(r.URL.Query().Get("expires"))
	sig := strings.TrimSpace(r.URL.Query().Get("sig"))
	if expires == "" {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope(
			"media.invalid_signature", "expires query parameter is required", r,
		))
		return
	}
	if err := h.media.VerifyLocalSignature(id, expires, sig); err != nil {
		httputil.WriteJSON(w, http.StatusUnauthorized, httputil.ErrorEnvelope(
			"media.invalid_signature", err.Error(), r,
		))
		return
	}

	obj, err := h.media.GetByID(ctx, id)
	if err != nil {
		if errors.Is(err, mediastore.ErrNotFound) {
			httputil.WriteJSON(w, http.StatusNotFound, httputil.ErrorEnvelope(
				"media.not_found", "media object not found", r,
			))
			return
		}
		h.logger.Error("media: download lookup failed", slog.String("error", err.Error()))
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
			"media.get_failed", "failed to fetch media object", r,
		))
		return
	}
	// A hall plan source is never served by a signed link, even a valid one.
	if obj.OwnerType == mediastore.OwnerVenuePlanSource {
		writeMediaNotFound(w, r)
		return
	}

	// Optional resize: ?w=<width> serves a smaller copy of a JPEG or PNG
	// (rounded up to an allowed width, never upscaled). The signature does
	// not cover it, and any failure to build the copy falls back to the
	// original below.
	if raw := strings.TrimSpace(r.URL.Query().Get("w")); raw != "" {
		wantW, convErr := strconv.Atoi(raw)
		if convErr != nil {
			httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope(
				"media.invalid_width", "w must be a whole number of pixels", r,
			))
			return
		}
		if vres, ok := h.media.OpenVariant(ctx, obj, wantW); ok {
			defer func() { _ = vres.Body.Close() }()
			variantType := vres.ContentType
			if variantType == "" {
				variantType = obj.ContentType
			}
			setDownloadHeaders(w.Header(), variantType, obj.OwnerType)
			w.Header().Set("Content-Length", strconv.FormatInt(vres.Size, 10))
			w.Header().Set("Cache-Control", "private, max-age=60")
			w.WriteHeader(http.StatusOK)
			_, _ = io.Copy(w, vres.Body)
			return
		}
	}

	res, err := h.media.Storage().Get(ctx, obj.StorageKey)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			httputil.WriteJSON(w, http.StatusNotFound, httputil.ErrorEnvelope(
				"media.bytes_missing", "media bytes are no longer available", r,
			))
			return
		}
		h.logger.Error("media: storage get failed", slog.String("error", err.Error()))
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
			"media.get_failed", "failed to read media object bytes", r,
		))
		return
	}
	defer func() { _ = res.Body.Close() }()

	setDownloadHeaders(w.Header(), obj.ContentType, obj.OwnerType)
	w.Header().Set("Content-Length", strconv.FormatInt(obj.ByteSize, 10))
	w.Header().Set("Cache-Control", "private, max-age=60")
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, res.Body)
}

// inlineSafeTypes are the pictures that may be shown without a download prompt.
var inlineSafeTypes = map[string]bool{
	"image/png":     true,
	"image/jpeg":    true,
	"image/gif":     true,
	"image/webp":    true,
	"image/avif":    true,
	"image/svg+xml": true,
}

// setDownloadHeaders sets the type and the hardening headers of a download.
// Every answer is sandboxed and not sniffed; anything but an inline-safe
// picture (and any payment receipt) is an attachment.
func setDownloadHeaders(h http.Header, contentType, ownerType string) {
	if strings.TrimSpace(contentType) == "" {
		contentType = "application/octet-stream"
	}
	h.Set("Content-Type", contentType)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", "default-src 'none'; img-src data:; style-src 'unsafe-inline'; font-src data:; sandbox")
	mediaType, _, err := mime.ParseMediaType(contentType)
	if err != nil {
		mediaType = strings.ToLower(strings.TrimSpace(contentType))
	}
	if ownerType == mediastore.OwnerPaymentReceipt || !inlineSafeTypes[mediaType] {
		h.Set("Content-Disposition", "attachment")
	}
}

// absoluteSignedURL prefixes a host-relative signed path with the API
// origin when one is configured; a presigned S3 URL is already absolute.
func (h *Handler) absoluteSignedURL(raw string) string {
	if raw == "" || strings.HasPrefix(raw, "http://") || strings.HasPrefix(raw, "https://") || h.publicBase == nil {
		return raw
	}
	base := strings.TrimRight(strings.TrimSpace(h.publicBase()), "/")
	if base == "" {
		return raw
	}
	return base + raw
}
