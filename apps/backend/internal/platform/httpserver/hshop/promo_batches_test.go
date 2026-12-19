package hshop

// promo_batches_test.go - POST .../shop/promo-batches with a partner's own
// codes and a loss guard, through the handler and a scripted transaction (no
// database): 400 on an unknown field, 422 on a bad threshold or an empty list,
// 409 naming the conflicting codes with nothing inserted, 201 with
// accepted_codes / rejected_codes for an own list and empty lists for a
// generated batch, and an audit row that never carries a code. The route's
// shop.manage gate is guarded by httpserver/shop_promo_batch_route_rights_test.go
// and, live, by httpserver/shop_promo_batch_codes_integration_test.go.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/audit"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/shop"
)

type pbRow struct {
	vals []any
	err  error
}

func (r pbRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	if len(dest) != len(r.vals) {
		return fmt.Errorf("scan: %d destinations for %d values", len(dest), len(r.vals))
	}
	for i, d := range dest {
		dv := reflect.ValueOf(d).Elem()
		if r.vals[i] == nil {
			dv.Set(reflect.Zero(dv.Type()))
			continue
		}
		v := reflect.ValueOf(r.vals[i])
		if dv.Kind() == reflect.Pointer && v.Kind() != reflect.Pointer {
			p := reflect.New(dv.Type().Elem())
			p.Elem().Set(v.Convert(dv.Type().Elem()))
			dv.Set(p)
			continue
		}
		dv.Set(v.Convert(dv.Type()))
	}
	return nil
}

type pbRows struct {
	pgx.Rows
	vals []string
	i    int
}

func (r *pbRows) Next() bool {
	r.i++
	return r.i <= len(r.vals)
}
func (r *pbRows) Scan(dest ...any) error { *(dest[0].(*string)) = r.vals[r.i-1]; return nil }
func (r *pbRows) Err() error             { return nil }
func (r *pbRows) Close()                 {}

// pbTx scripts the statements of shop.CreatePromoBatch.
type pbTx struct {
	pgx.Tx
	taken     []string
	codes     []string
	minAfter  any
	inserted  bool
	committed bool
}

func (tx *pbTx) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if strings.Contains(sql, "INSERT INTO shop_promo_codes") {
		tx.inserted = true
		tx.codes = args[2].([]string)
		return pgconn.NewCommandTag(fmt.Sprintf("INSERT 0 %d", len(tx.codes))), nil
	}
	return pgconn.NewCommandTag("SELECT 1"), nil
}

func (tx *pbTx) Query(context.Context, string, ...any) (pgx.Rows, error) {
	return &pbRows{vals: tx.taken}, nil
}

func (tx *pbTx) QueryRow(_ context.Context, sql string, args ...any) pgx.Row {
	switch {
	case strings.Contains(sql, "COALESCE(sum(code_count)"):
		return pbRow{vals: []any{0, 0}}
	case strings.Contains(sql, "INSERT INTO shop_promo_batches"):
		tx.inserted = true
		if m := args[7].(*int64); m != nil {
			tx.minAfter = *m
		}
		return pbRow{vals: []any{uuid.New()}}
	case strings.Contains(sql, "FROM shop_promo_batches b"):
		now := time.Now()
		return pbRow{vals: []any{uuid.New(), "Partner", int16(10), int32(len(tx.codes)), nil, nil, "active",
			now, nil, tx.minAfter, 0, 0, now}}
	}
	return pbRow{err: fmt.Errorf("unexpected statement %q", sql)}
}

func (tx *pbTx) Commit(context.Context) error   { tx.committed = true; return nil }
func (tx *pbTx) Rollback(context.Context) error { return nil }

type pbDB struct{ *pbTx }

func (db pbDB) BeginTx(context.Context, pgx.TxOptions) (pgx.Tx, error) { return db.pbTx, nil }

type pbAudit struct{ events []audit.Event }

func (a *pbAudit) Write(_ context.Context, e audit.Event) error {
	a.events = append(a.events, e)
	return nil
}

func (a *pbAudit) WriteTx(ctx context.Context, _ pgx.Tx, e audit.Event) error { return a.Write(ctx, e) }

func postPromoBatch(t *testing.T, svc *shop.Service, aud audit.Writer, body string) (int, map[string]any) {
	t.Helper()
	h := New(Options{Service: svc, Audit: aud})
	rc := chi.NewRouteContext()
	rc.URLParams.Add("org_id", uuid.NewString())
	r := httptest.NewRequest(http.MethodPost, "/v1/organizations/x/shop/promo-batches", strings.NewReader(body))
	r = r.WithContext(context.WithValue(r.Context(), chi.RouteCtxKey, rc))
	w := httptest.NewRecorder()
	h.HandleCreatePromoBatch(w, r)
	var out map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode %s: %v", w.Body.String(), err)
	}
	return w.Code, out
}

func errOf(body map[string]any) (string, map[string]any) {
	e, _ := body["error"].(map[string]any)
	if e == nil {
		return "", nil
	}
	d, _ := e["details"].(map[string]any)
	code, _ := e["code"].(string)
	return code, d
}

func TestCreatePromoBatch_RefusalsBeforeTheDatabase(t *testing.T) {
	svc := shop.New(nil, nil) // a refusal here must not need the database
	for _, c := range []struct {
		body, code, field string
		status            int
	}{
		{`{"name":"x","discount_pct":10,"count":1,"partner":"y"}`, "shop.invalid_body", "", http.StatusBadRequest},
		{`{"name":"x","discount_pct":10,"count":1,"min_order_after_discount_minor":0}`, "shop.promo_batch_invalid", "min_order_after_discount_minor", http.StatusUnprocessableEntity},
		{`{"name":"x","discount_pct":10,"count":1,"min_order_after_discount_minor":-100}`, "shop.promo_batch_invalid", "min_order_after_discount_minor", http.StatusUnprocessableEntity},
		{`{"name":"x","discount_pct":10,"count":1,"codes":[]}`, "shop.promo_batch_invalid", "codes", http.StatusUnprocessableEntity},
		{`{"name":"x","discount_pct":10,"count":1,"codes":["bad","@@"]}`, "shop.promo_batch_invalid", "codes", http.StatusUnprocessableEntity},
	} {
		status, body := postPromoBatch(t, svc, nil, c.body)
		code, details := errOf(body)
		if status != c.status || code != c.code || (c.field != "" && details["field"] != c.field) {
			t.Errorf("%s = %d %v; want %d %s on %q", c.body, status, body, c.status, c.code, c.field)
		}
	}
}

func TestCreatePromoBatch_ConflictIs409WithTheCodes(t *testing.T) {
	tx := &pbTx{taken: []string{"PARTNER0001", "PARTNER0002"}}
	status, body := postPromoBatch(t, shop.New(pbDB{tx}, nil), nil,
		`{"name":"Partner","discount_pct":10,"count":3,"codes":["partner-0001","PARTNER0002","PARTNER0003"]}`)
	code, details := errOf(body)
	if status != http.StatusConflict || code != "shop.promo_codes_conflict" {
		t.Fatalf("conflict = %d %v; want 409 shop.promo_codes_conflict", status, body)
	}
	if fmt.Sprint(details["codes"]) != "[PARTNER0001 PARTNER0002]" || details["count"] != float64(2) {
		t.Fatalf("details = %v; want both conflicting codes", details)
	}
	if tx.inserted || tx.committed {
		t.Fatalf("a conflicting list inserted=%v committed=%v", tx.inserted, tx.committed)
	}
}

func TestCreatePromoBatch_OwnCodesAnswer201WithBothLists(t *testing.T) {
	tx := &pbTx{}
	aud := &pbAudit{}
	status, body := postPromoBatch(t, shop.New(pbDB{tx}, nil), aud,
		`{"name":"Partner","discount_pct":10,"count":1,"min_order_after_discount_minor":5000,
		  "codes":["vip-aaaa-0001","VIPAAAA0001","x","vip-bbbb-0002"]}`)
	if status != http.StatusCreated || !tx.committed {
		t.Fatalf("own codes = %d %v (committed %v)", status, body, tx.committed)
	}
	if fmt.Sprint(body["accepted_codes"]) != "[VIPAAAA0001 VIPBBBB0002]" || body["code_count"] != float64(2) {
		t.Fatalf("accepted = %v code_count = %v", body["accepted_codes"], body["code_count"])
	}
	rej, _ := body["rejected_codes"].([]any)
	if len(rej) != 2 || fmt.Sprint(rej[0]) != "map[code:VIPAAAA0001 reason:duplicate]" || fmt.Sprint(rej[1]) != "map[code:x reason:format]" {
		t.Fatalf("rejected = %v", body["rejected_codes"])
	}
	if body["min_order_after_discount_minor"] != float64(5000) {
		t.Fatalf("threshold = %v; want 5000", body["min_order_after_discount_minor"])
	}
	if len(aud.events) != 1 {
		t.Fatalf("audit rows = %d; want 1", len(aud.events))
	}
	meta, _ := json.Marshal(aud.events[0].Metadata)
	if strings.Contains(string(meta), "VIPAAAA0001") || strings.Contains(string(meta), "VIPBBBB0002") {
		t.Fatalf("audit metadata carries a code: %s", meta)
	}
}

func TestCreatePromoBatch_GeneratedAnswers201WithEmptyLists(t *testing.T) {
	tx := &pbTx{}
	status, body := postPromoBatch(t, shop.New(pbDB{tx}, nil), nil, `{"name":"Gen","discount_pct":10,"count":4}`)
	if status != http.StatusCreated || len(tx.codes) != 4 {
		t.Fatalf("generated = %d %v (%d codes)", status, body, len(tx.codes))
	}
	acc, okA := body["accepted_codes"].([]any)
	rej, okR := body["rejected_codes"].([]any)
	if !okA || !okR || len(acc) != 0 || len(rej) != 0 || body["min_order_after_discount_minor"] != nil {
		t.Fatalf("generated batch lists = %v / %v, threshold %v; want [] / [] / null", body["accepted_codes"], body["rejected_codes"], body["min_order_after_discount_minor"])
	}
}
