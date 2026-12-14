package httpserver

import (
	"context"
	"errors"
	"net/http"

	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/handoverlist"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/httputil"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/xlsxexport"
)

func (s *Server) exportHandovers(w http.ResponseWriter, r *http.Request, scope handoverlist.Scope) {
	if s.pgxPool == nil {
		s.handoverError(w, r, handoverlist.ErrUnavailable)
		return
	}
	ctx := r.Context()
	query := r.URL.Query().Get("query")
	sheet := xlsxexport.NewHandoverSheet()
	// All pages must see the same rows and phone visibility as the first page.
	err := pgx.BeginTxFunc(ctx, s.pgxPool, pgx.TxOptions{
		IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly,
	}, func(tx pgx.Tx) error {
		svc := handoverlist.New(handoverExportSnapshot{tx}, nil, nil)
		for offset := 0; ; offset += handoverlist.MaxPageSize {
			entries, err := svc.List(ctx, scope, query, handoverlist.MaxPageSize, offset)
			if err != nil {
				return err
			}
			if err := sheet.Append(entries); err != nil {
				return err
			}
			if len(entries) < handoverlist.MaxPageSize {
				return nil
			}
		}
	})
	if errors.Is(err, xlsxexport.ErrTooManyRows) {
		httputil.WriteJSON(w, http.StatusUnprocessableEntity, httputil.ErrorEnvelope(
			"handover.export_too_large", "narrow the search to fit one Excel sheet", r))
		return
	}
	if err != nil {
		s.handoverError(w, r, err)
		return
	}
	book, err := xlsxexport.Build(sheet.Sheet)
	if err != nil {
		s.handoverError(w, r, err)
		return
	}
	w.Header().Set("Content-Type", xlsxexport.ContentType)
	w.Header().Set("Content-Disposition", `attachment; filename="handovers.xlsx"`)
	_, _ = w.Write(book)
}

// handoverExportSnapshot provides reads for the list service inside the
// export transaction. The export never starts a write transaction.
type handoverExportSnapshot struct {
	pgx.Tx
}

func (handoverExportSnapshot) BeginTx(context.Context, pgx.TxOptions) (pgx.Tx, error) {
	return nil, errors.New("pickup export snapshot is read-only")
}
