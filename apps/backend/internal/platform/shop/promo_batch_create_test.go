package shop

// promo_batch_create_test.go - CreatePromoBatch with a partner's own code
// list, against a scripted transaction (no database): a code the
// organization already has refuses the whole batch and nothing is inserted
// or committed; a clean list writes exactly the normalized codes and the
// loss guard. The live-database twin is
// httpserver/shop_promo_batch_codes_integration_test.go.

import (
	"context"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// scriptRow scans fixed values into the destinations by reflection.
type scriptRow struct {
	vals []any
	err  error
}

func (r scriptRow) Scan(dest ...any) error {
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

// scriptRows is a one-column string result.
type scriptRows struct {
	pgx.Rows
	vals []string
	i    int
}

func (r *scriptRows) Next() bool { r.i++; return r.i <= len(r.vals) }
func (r *scriptRows) Scan(dest ...any) error {
	*(dest[0].(*string)) = r.vals[r.i-1]
	return nil
}
func (r *scriptRows) Err() error { return nil }
func (r *scriptRows) Close()     {}

// scriptTx answers the statements of CreatePromoBatch and records them.
type scriptTx struct {
	pgx.Tx
	taken       []string // codes the organization already has
	insertShort int64    // rows the code INSERT silently skips
	batchID     uuid.UUID
	minAfter    *int64
	stmts       []string
	codesArg    []string
	batchArgs   []any
	committed   bool
}

func (tx *scriptTx) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	tx.stmts = append(tx.stmts, sql)
	if strings.Contains(sql, "INSERT INTO shop_promo_codes") {
		tx.codesArg = args[2].([]string)
		return pgconn.NewCommandTag(fmt.Sprintf("INSERT 0 %d", int64(len(tx.codesArg))-tx.insertShort)), nil
	}
	return pgconn.NewCommandTag("SELECT 1"), nil
}

func (tx *scriptTx) Query(_ context.Context, sql string, args ...any) (pgx.Rows, error) {
	tx.stmts = append(tx.stmts, sql)
	return &scriptRows{vals: tx.taken}, nil
}

func (tx *scriptTx) QueryRow(_ context.Context, sql string, args ...any) pgx.Row {
	tx.stmts = append(tx.stmts, sql)
	switch {
	case strings.Contains(sql, "COALESCE(sum(code_count)"):
		return scriptRow{vals: []any{0, 0}}
	case strings.Contains(sql, "INSERT INTO shop_promo_batches"):
		tx.batchArgs = args
		return scriptRow{vals: []any{tx.batchID}}
	case strings.Contains(sql, "FROM shop_promo_batches b"):
		now := time.Now()
		var minAfter any
		if tx.minAfter != nil {
			minAfter = *tx.minAfter
		}
		return scriptRow{vals: []any{tx.batchID, "Partner", int16(10), int32(len(tx.codesArg)), nil, nil, "active",
			now, nil, minAfter, 0, 0, now}}
	}
	return scriptRow{err: fmt.Errorf("unexpected statement %q", sql)}
}

func (tx *scriptTx) Commit(context.Context) error   { tx.committed = true; return nil }
func (tx *scriptTx) Rollback(context.Context) error { return nil }

// scriptDB hands out the one scripted transaction; reads outside it go to
// the same script.
type scriptDB struct{ *scriptTx }

func (db scriptDB) BeginTx(context.Context, pgx.TxOptions) (pgx.Tx, error) { return db.scriptTx, nil }

func (tx *scriptTx) inserted() bool {
	for _, s := range tx.stmts {
		if strings.Contains(s, "INSERT") {
			return true
		}
	}
	return false
}

func TestCreatePromoBatch_ConflictWritesNothing(t *testing.T) {
	tx := &scriptTx{taken: []string{"PARTNERAAA01"}, batchID: uuid.New()}
	svc := New(scriptDB{tx}, nil)
	_, err := svc.CreatePromoBatch(context.Background(), uuid.New(), nil, PromoBatchInput{
		Name: "Partner", DiscountPct: 10, Codes: []string{"partner-aaa-01", "PARTNERBBB02"},
	})
	e, ok := AsError(err)
	if !ok || e.Status != http.StatusConflict || e.Code != "shop.promo_codes_conflict" {
		t.Fatalf("err = %v; want 409 shop.promo_codes_conflict", err)
	}
	if got := e.Details["codes"].([]string); len(got) != 1 || got[0] != "PARTNERAAA01" || e.Details["count"] != 1 {
		t.Fatalf("details = %v; want the one conflicting code", e.Details)
	}
	if tx.inserted() || tx.committed {
		t.Fatalf("a conflicting list wrote or committed: inserted=%v committed=%v stmts=%q", tx.inserted(), tx.committed, tx.stmts)
	}
}

func TestCreatePromoBatch_LostInsertIsAConflictToo(t *testing.T) {
	// The pre-check sees nothing, the INSERT lands one row short and the
	// follow-up names the code the UNIQUE index refused.
	tx := &scriptTx{insertShort: 1, batchID: uuid.New()}
	svc := New(lostDB{&lostInsertTx{scriptTx: tx, late: []string{"PARTNERBBB02"}}}, nil)
	_, err := svc.CreatePromoBatch(context.Background(), uuid.New(), nil, PromoBatchInput{
		Name: "Partner", DiscountPct: 10, Codes: []string{"PARTNERAAA01", "PARTNERBBB02"},
	})
	e, ok := AsError(err)
	if !ok || e.Status != http.StatusConflict || e.Details["count"] != 1 {
		t.Fatalf("err = %v; want 409 naming the code the index refused", err)
	}
	if tx.committed {
		t.Fatal("a short INSERT was committed")
	}
}

// lostInsertTx answers the conflict pre-check with nothing and the
// follow-up after a short INSERT with the late codes.
type lostInsertTx struct {
	*scriptTx
	late []string
}

func (tx *lostInsertTx) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	tx.stmts = append(tx.stmts, sql)
	if strings.Contains(sql, "FROM unnest") {
		return &scriptRows{vals: tx.late}, nil
	}
	return &scriptRows{}, nil
}

type lostDB struct{ *lostInsertTx }

func (db lostDB) BeginTx(context.Context, pgx.TxOptions) (pgx.Tx, error) { return db.lostInsertTx, nil }

func TestCreatePromoBatch_OwnCodesAndThreshold(t *testing.T) {
	minAfter := int64(5000)
	tx := &scriptTx{batchID: uuid.New(), minAfter: &minAfter}
	svc := New(scriptDB{tx}, nil)
	got, err := svc.CreatePromoBatch(context.Background(), uuid.New(), nil, PromoBatchInput{
		Name: "Partner", DiscountPct: 10, Count: 999,
		Codes:                      []string{"vip-0001-aaaa", "VIP0001AAAA", "bad!", "VIP0002BBBB"},
		MinOrderAfterDiscountMinor: &minAfter,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !tx.committed {
		t.Fatal("the batch was not committed")
	}
	if !reflect.DeepEqual(tx.codesArg, []string{"VIP0001AAAA", "VIP0002BBBB"}) {
		t.Fatalf("codes inserted = %q; want the two normalized distinct codes, nothing generated", tx.codesArg)
	}
	if c := tx.batchArgs[3].(int32); c != 2 {
		t.Fatalf("code_count written = %d; want 2 (count is ignored with own codes)", c)
	}
	if m := tx.batchArgs[7].(*int64); m == nil || *m != 5000 {
		t.Fatalf("threshold written = %v; want 5000", tx.batchArgs[7])
	}
	if got.CodeCount != 2 || got.MinOrderAfterDiscountMinor == nil || *got.MinOrderAfterDiscountMinor != 5000 {
		t.Fatalf("batch = %+v", got.PromoBatch)
	}
	if !reflect.DeepEqual(got.AcceptedCodes, []string{"VIP0001AAAA", "VIP0002BBBB"}) {
		t.Fatalf("accepted = %q", got.AcceptedCodes)
	}
	want := []RejectedPromoCode{{Code: "VIP0001AAAA", Reason: PromoCodeRejectDuplicate}, {Code: "bad!", Reason: PromoCodeRejectFormat}}
	if !reflect.DeepEqual(got.RejectedCodes, want) {
		t.Fatalf("rejected = %+v; want %+v", got.RejectedCodes, want)
	}
}

func TestCreatePromoBatch_GeneratedBatchAnswersEmptyLists(t *testing.T) {
	tx := &scriptTx{batchID: uuid.New()}
	svc := New(scriptDB{tx}, nil)
	got, err := svc.CreatePromoBatch(context.Background(), uuid.New(), nil, PromoBatchInput{Name: "Gen", DiscountPct: 10, Count: 3})
	if err != nil {
		t.Fatal(err)
	}
	if len(tx.codesArg) != 3 || got.AcceptedCodes == nil || len(got.AcceptedCodes) != 0 || got.RejectedCodes == nil || len(got.RejectedCodes) != 0 {
		t.Fatalf("generated: inserted %d, accepted %v, rejected %v", len(tx.codesArg), got.AcceptedCodes, got.RejectedCodes)
	}
	if tx.batchArgs[7].(*int64) != nil {
		t.Fatalf("threshold written = %v; want NULL", tx.batchArgs[7])
	}
}

func TestCreatePromoBatch_InvalidInputNeverTouchesTheDatabase(t *testing.T) {
	svc := New(nil, nil) // no database: a validation error must come first
	zero, neg, huge := int64(0), int64(-5), MaxPromoMinOrderMinor+1
	for name, in := range map[string]PromoBatchInput{
		"threshold 0":        {Name: "x", DiscountPct: 10, Count: 1, MinOrderAfterDiscountMinor: &zero},
		"threshold negative": {Name: "x", DiscountPct: 10, Count: 1, MinOrderAfterDiscountMinor: &neg},
		"threshold too big":  {Name: "x", DiscountPct: 10, Count: 1, MinOrderAfterDiscountMinor: &huge},
		"empty list":         {Name: "x", DiscountPct: 10, Codes: []string{}},
		"all malformed":      {Name: "x", DiscountPct: 10, Codes: []string{"short", "ÄÖÜ12345"}},
	} {
		_, err := svc.CreatePromoBatch(context.Background(), uuid.New(), nil, in)
		if e, ok := AsError(err); !ok || e.Status != http.StatusUnprocessableEntity || e.Code != "shop.promo_batch_invalid" {
			t.Errorf("%s: err = %v; want 422 shop.promo_batch_invalid", name, err)
		}
	}
}
