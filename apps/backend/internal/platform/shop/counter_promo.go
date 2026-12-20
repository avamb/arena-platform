package shop

// counter_promo.go - the shop's counter promo, part 2 of spec
// 08_architecture/74 (migration 0256). A partner sends its own codes; the
// organizer uploads them (normalized by counter_promo_codes.go), and every
// buyer who pays a shop order gets one of them in the order letter, unless:
//
//   - the promo is not active, or now is outside valid_from..valid_until;
//   - the order is a subscription order (spec 74 section 2) or an order of a
//     ticket cart (its letter is the ticket letter, which does not print the
//     block yet);
//   - the order took a one-time code of a batch the promo names
//     (shop_counter_promo_batches): that buyer came through the partner;
//   - no free code is left (the letter then goes without the block).
//
// The code is taken in the payment transaction, behind a SAVEPOINT
// (AGENTS.md: best-effort writes inside a money transaction), with
// FOR UPDATE SKIP LOCKED, so two orders paid at once take different codes and
// a failure never touches the payment. One code per order: a replayed payment
// finds the code it already has. A refund never gives a code back.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
)

// Stored statuses of a counter promo.
const (
	CounterPromoDraft  = "draft"
	CounterPromoActive = "active"
	CounterPromoPaused = "paused"
	CounterPromoEnded  = "ended"
	// Derived (effective_status) of an active promo outside its window.
	CounterPromoScheduled = "scheduled"
	CounterPromoExpired   = "expired"
)

// Limits of a counter promo.
const (
	MaxCounterPromoNameLen       = 200
	MaxCounterPromoConditionsLen = 1000
	MaxCounterPromoExcluded      = 100
	// MaxCounterPromoCodesTotal bounds the codes one promo may hold.
	MaxCounterPromoCodesTotal = 100000
	// counterPromoPickAttempts: a free code another payment took between the
	// pick and the lock is skipped; this many rounds are tried.
	counterPromoPickAttempts = 3
)

// Refusals of the counter promo routes.
var (
	ErrCounterPromoNotFound = newErr(http.StatusNotFound, "shop.counter_promo_not_found", "counter promo not found")
	ErrCounterPromoActive   = newErr(http.StatusConflict, "shop.counter_promo_active_exists",
		"another counter promo is active in this shop; pause or end it first")
	ErrCounterPromoEnded = newErr(http.StatusConflict, "shop.counter_promo_ended",
		"this counter promo has ended and cannot be changed or receive codes; create a new one")
)

// CounterPromo is a promo with its code counts.
type CounterPromo struct {
	ID               uuid.UUID   `json:"id"`
	Name             string      `json:"name"`
	PartnerName      string      `json:"partner_name"`
	PartnerURL       *string     `json:"partner_url"`
	ConditionsText   string      `json:"conditions_text"`
	ValidFrom        *time.Time  `json:"valid_from"`
	ValidUntil       *time.Time  `json:"valid_until"`
	Status           string      `json:"status"`
	EffectiveStatus  string      `json:"effective_status"`
	ExcludedBatchIDs []uuid.UUID `json:"excluded_batch_ids"`
	CodeCount        int         `json:"code_count"`
	IssuedCount      int         `json:"issued_count"`
	FreeCount        int         `json:"free_count"`
	CreatedAt        time.Time   `json:"created_at"`
	UpdatedAt        time.Time   `json:"updated_at"`
}

// CounterPromoInput is a new promo. It is created as a draft.
type CounterPromoInput struct {
	Name             string      `json:"name"`
	PartnerName      string      `json:"partner_name"`
	PartnerURL       *string     `json:"partner_url"`
	ConditionsText   string      `json:"conditions_text"`
	ValidFrom        *time.Time  `json:"valid_from"`
	ValidUntil       *time.Time  `json:"valid_until"`
	ExcludedBatchIDs []uuid.UUID `json:"excluded_batch_ids"`
}

// MaxCounterPromoPartnerURLLen bounds the partner's site link.
const MaxCounterPromoPartnerURLLen = 500

// OptString is a PATCH text field: Set when the key was present, Value nil for
// a JSON null (clear).
type OptString struct {
	Set   bool
	Value *string
}

// UnmarshalJSON records the key as present.
func (o *OptString) UnmarshalJSON(b []byte) error {
	o.Set = true
	if string(b) == "null" {
		o.Value = nil
		return nil
	}
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return err
	}
	o.Value = &s
	return nil
}

var errInvalidPartnerURL = newErr(http.StatusUnprocessableEntity, "counter_promo.invalid_partner_url",
	"partner_url must be an absolute http or https link of at most 500 characters")

// NormalizePartnerURL trims the link and checks it: an absolute http(s) URL
// with a host, no user info, at most 500 characters. Empty (or nil) means no
// link and answers nil.
func NormalizePartnerURL(in *string) (*string, error) {
	if in == nil {
		return nil, nil
	}
	s := strings.TrimSpace(*in)
	if s == "" {
		return nil, nil
	}
	if utf8.RuneCountInString(s) > MaxCounterPromoPartnerURLLen || !utf8.ValidString(s) {
		return nil, errInvalidPartnerURL
	}
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil || u.Opaque != "" {
		return nil, errInvalidPartnerURL
	}
	for _, r := range s {
		if r <= ' ' || r == 0x7f || unicode.IsSpace(r) || unicode.Is(unicode.Cf, r) || unicode.IsControl(r) {
			return nil, errInvalidPartnerURL
		}
	}
	return &s, nil
}

// OptTime is a PATCH time field: Set when the key was present, Value nil for
// a JSON null (clear).
type OptTime struct {
	Set   bool
	Value *time.Time
}

// UnmarshalJSON records the key as present.
func (o *OptTime) UnmarshalJSON(b []byte) error {
	o.Set = true
	if string(b) == "null" {
		o.Value = nil
		return nil
	}
	var t time.Time
	if err := json.Unmarshal(b, &t); err != nil {
		return err
	}
	o.Value = &t
	return nil
}

// CounterPromoPatch changes a promo; an absent key keeps the value.
type CounterPromoPatch struct {
	Name             *string      `json:"name"`
	PartnerName      *string      `json:"partner_name"`
	PartnerURL       OptString    `json:"partner_url"`
	ConditionsText   *string      `json:"conditions_text"`
	ValidFrom        OptTime      `json:"valid_from"`
	ValidUntil       OptTime      `json:"valid_until"`
	Status           *string      `json:"status"`
	ExcludedBatchIDs *[]uuid.UUID `json:"excluded_batch_ids"`
}

// CounterCodesSaved is the answer to an upload: the codes saved in their
// stored form, the records rejected (already uploaded ones as duplicate) and
// the promo after the upload.
type CounterCodesSaved struct {
	Saved      []string               `json:"saved"`
	SavedCount int                    `json:"saved_count"`
	Rejected   []CounterCodeRejection `json:"rejected"`
	Promo      CounterPromo           `json:"promo"`
}

// CounterCodeLine is one issued code as the CSV prints it.
type CounterCodeLine struct {
	OrderNumber *int64
	Code        string
	IssuedAt    time.Time
}

// IssuedCounterPromo is the code an order got, as the letter prints it.
type IssuedCounterPromo struct {
	PartnerName string
	PartnerURL  string
	Code        string
	ValidUntil  *time.Time
	Conditions  string
}

// CounterPromoPublic is what the storefront shows of a running promo.
type CounterPromoPublic struct {
	PartnerName string     `json:"partner_name"`
	PartnerURL  *string    `json:"partner_url"`
	Conditions  string     `json:"conditions"`
	ValidUntil  *time.Time `json:"valid_until"`
}

func counterPromoInvalid(field, msg string) *Error {
	e := invalid("shop.counter_promo_invalid", msg)
	e.Details = map[string]any{"field": field}
	return e
}

func checkCounterText(field string, s *string, max int, required bool) error {
	*s = strings.TrimSpace(*s)
	if (required && *s == "") || utf8.RuneCountInString(*s) > max || !utf8.ValidString(*s) {
		if required {
			return counterPromoInvalid(field, fmt.Sprintf("%s is required and limited to %d characters", field, max))
		}
		return counterPromoInvalid(field, fmt.Sprintf("%s is limited to %d characters", field, max))
	}
	return nil
}

func checkCounterWindow(from, until *time.Time) error {
	if from != nil && until != nil && !until.After(*from) {
		return counterPromoInvalid("valid_until", "valid_until must be after valid_from")
	}
	return nil
}

func dedupeBatchIDs(ids []uuid.UUID) ([]uuid.UUID, error) {
	if len(ids) > MaxCounterPromoExcluded {
		return nil, counterPromoInvalid("excluded_batch_ids", fmt.Sprintf("at most %d batches may be excluded", MaxCounterPromoExcluded))
	}
	seen := map[uuid.UUID]bool{}
	out := []uuid.UUID{}
	for _, id := range ids {
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].String() < out[j].String() })
	return out, nil
}

const counterPromoColumns = `p.id, p.name, p.partner_name, p.partner_url, p.conditions_text, p.valid_from, p.valid_until, p.status,
    p.created_at, p.updated_at,
    (SELECT count(*) FROM shop_counter_promo_codes c WHERE c.counter_promo_id = p.id)::int,
    (SELECT count(*) FROM shop_counter_promo_codes c WHERE c.counter_promo_id = p.id AND c.issued_at IS NOT NULL)::int,
    COALESCE((SELECT array_agg(b.batch_id ORDER BY b.batch_id::text) FROM shop_counter_promo_batches b
              WHERE b.counter_promo_id = p.id), '{}'::uuid[]),
    now()`

func scanCounterPromo(row pgx.Row) (CounterPromo, time.Time, error) {
	var p CounterPromo
	var now time.Time
	err := row.Scan(&p.ID, &p.Name, &p.PartnerName, &p.PartnerURL, &p.ConditionsText, &p.ValidFrom, &p.ValidUntil, &p.Status,
		&p.CreatedAt, &p.UpdatedAt, &p.CodeCount, &p.IssuedCount, &p.ExcludedBatchIDs, &now)
	if err != nil {
		return CounterPromo{}, time.Time{}, err
	}
	if p.ExcludedBatchIDs == nil {
		p.ExcludedBatchIDs = []uuid.UUID{}
	}
	p.FreeCount = max(0, p.CodeCount-p.IssuedCount)
	p.EffectiveStatus = p.Status
	if p.Status == CounterPromoActive {
		switch {
		case p.ValidFrom != nil && now.Before(*p.ValidFrom):
			p.EffectiveStatus = CounterPromoScheduled
		case p.ValidUntil != nil && !now.Before(*p.ValidUntil):
			p.EffectiveStatus = CounterPromoExpired
		}
	}
	return p, now, nil
}

// ListCounterPromos lists the organization's promos, newest first, with the
// database clock.
func (s *Service) ListCounterPromos(ctx context.Context, orgID uuid.UUID) ([]CounterPromo, time.Time, error) {
	if err := s.ready(); err != nil {
		return nil, time.Time{}, err
	}
	rows, err := s.db.Query(ctx, `SELECT `+counterPromoColumns+` FROM shop_counter_promos p
WHERE p.org_id = $1 ORDER BY p.created_at DESC, p.id DESC`, orgID)
	if err != nil {
		return nil, time.Time{}, err
	}
	defer rows.Close()
	out := []CounterPromo{}
	now := time.Now()
	for rows.Next() {
		p, dbNow, err := scanCounterPromo(rows)
		if err != nil {
			return nil, time.Time{}, err
		}
		now = dbNow
		out = append(out, p)
	}
	return out, now.UTC(), rows.Err()
}

// GetCounterPromo reads one promo of the organization.
func (s *Service) GetCounterPromo(ctx context.Context, orgID, id uuid.UUID) (CounterPromo, error) {
	if err := s.ready(); err != nil {
		return CounterPromo{}, err
	}
	return getCounterPromo(ctx, s.db, orgID, id)
}

func getCounterPromo(ctx context.Context, db gen.DBTX, orgID, id uuid.UUID) (CounterPromo, error) {
	p, _, err := scanCounterPromo(db.QueryRow(ctx, `SELECT `+counterPromoColumns+` FROM shop_counter_promos p
WHERE p.org_id = $1 AND p.id = $2`, orgID, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return CounterPromo{}, ErrCounterPromoNotFound
	}
	return p, err
}

// checkOwnBatchesTx: every id is a batch of the organization.
func checkOwnBatchesTx(ctx context.Context, tx pgx.Tx, orgID uuid.UUID, ids []uuid.UUID) error {
	if len(ids) == 0 {
		return nil
	}
	var n int
	if err := tx.QueryRow(ctx, `SELECT count(*)::int FROM shop_promo_batches WHERE org_id = $1 AND id = ANY($2::uuid[])`,
		orgID, ids).Scan(&n); err != nil {
		return err
	}
	if n != len(ids) {
		return counterPromoInvalid("excluded_batch_ids", "excluded_batch_ids must name promo code batches of this shop")
	}
	return nil
}

func setExcludedBatchesTx(ctx context.Context, tx pgx.Tx, id uuid.UUID, ids []uuid.UUID) error {
	if _, err := tx.Exec(ctx, `DELETE FROM shop_counter_promo_batches WHERE counter_promo_id = $1`, id); err != nil {
		return err
	}
	if len(ids) == 0 {
		return nil
	}
	_, err := tx.Exec(ctx, `INSERT INTO shop_counter_promo_batches (counter_promo_id, batch_id)
SELECT $1, b FROM unnest($2::uuid[]) AS b`, id, ids)
	return err
}

// CreateCounterPromo writes a new promo as a draft. createdBy is the acting
// person, nil for an API key.
func (s *Service) CreateCounterPromo(ctx context.Context, orgID uuid.UUID, createdBy *uuid.UUID, in CounterPromoInput) (CounterPromo, error) {
	if err := checkCounterText("name", &in.Name, MaxCounterPromoNameLen, true); err != nil {
		return CounterPromo{}, err
	}
	if err := checkCounterText("partner_name", &in.PartnerName, MaxCounterPromoNameLen, true); err != nil {
		return CounterPromo{}, err
	}
	if err := checkCounterText("conditions_text", &in.ConditionsText, MaxCounterPromoConditionsLen, false); err != nil {
		return CounterPromo{}, err
	}
	if err := checkCounterWindow(in.ValidFrom, in.ValidUntil); err != nil {
		return CounterPromo{}, err
	}
	partnerURL, err := NormalizePartnerURL(in.PartnerURL)
	if err != nil {
		return CounterPromo{}, err
	}
	excluded, err := dedupeBatchIDs(in.ExcludedBatchIDs)
	if err != nil {
		return CounterPromo{}, err
	}
	var out CounterPromo
	err = s.inTx(ctx, func(tx pgx.Tx, _ *gen.Queries) error {
		if err := checkOwnBatchesTx(ctx, tx, orgID, excluded); err != nil {
			return err
		}
		var id uuid.UUID
		if err := tx.QueryRow(ctx, `
INSERT INTO shop_counter_promos (org_id, name, partner_name, partner_url, conditions_text, valid_from, valid_until, created_by)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8) RETURNING id`,
			orgID, in.Name, in.PartnerName, partnerURL, in.ConditionsText, in.ValidFrom, in.ValidUntil, createdBy).Scan(&id); err != nil {
			return err
		}
		if err := setExcludedBatchesTx(ctx, tx, id, excluded); err != nil {
			return err
		}
		out, err = getCounterPromo(ctx, tx, orgID, id)
		return err
	})
	return out, err
}

// counterStatusAllowed: may a promo in status from move to to.
func counterStatusAllowed(from, to string) error {
	if from == to {
		return nil
	}
	if from == CounterPromoEnded {
		return ErrCounterPromoEnded
	}
	switch to {
	case CounterPromoActive:
		if from == CounterPromoDraft || from == CounterPromoPaused {
			return nil
		}
	case CounterPromoPaused:
		if from == CounterPromoActive {
			return nil
		}
	case CounterPromoEnded:
		return nil
	}
	return counterPromoInvalid("status", fmt.Sprintf("a %s promo cannot become %s; use active, paused or ended", from, to))
}

// PatchCounterPromo changes a promo under its row lock. An ended promo is
// final: only a repeat of "ended" passes. Activating while another promo of
// the shop is active is 409 shop.counter_promo_active_exists.
func (s *Service) PatchCounterPromo(ctx context.Context, orgID, id uuid.UUID, in CounterPromoPatch) (CounterPromo, error) {
	for _, f := range []struct {
		name     string
		v        *string
		max      int
		required bool
	}{
		{"name", in.Name, MaxCounterPromoNameLen, true},
		{"partner_name", in.PartnerName, MaxCounterPromoNameLen, true},
		{"conditions_text", in.ConditionsText, MaxCounterPromoConditionsLen, false},
	} {
		if f.v != nil {
			if err := checkCounterText(f.name, f.v, f.max, f.required); err != nil {
				return CounterPromo{}, err
			}
		}
	}
	if in.Status != nil {
		switch *in.Status {
		case CounterPromoDraft, CounterPromoActive, CounterPromoPaused, CounterPromoEnded:
		default:
			return CounterPromo{}, counterPromoInvalid("status", "status must be draft, active, paused or ended")
		}
	}
	var newURL *string
	if in.PartnerURL.Set {
		var err error
		if newURL, err = NormalizePartnerURL(in.PartnerURL.Value); err != nil {
			return CounterPromo{}, err
		}
	}
	var excluded []uuid.UUID
	if in.ExcludedBatchIDs != nil {
		var err error
		if excluded, err = dedupeBatchIDs(*in.ExcludedBatchIDs); err != nil {
			return CounterPromo{}, err
		}
	}
	var out CounterPromo
	err := s.inTx(ctx, func(tx pgx.Tx, _ *gen.Queries) error {
		var status string
		var from, until *time.Time
		err := tx.QueryRow(ctx, `SELECT status, valid_from, valid_until FROM shop_counter_promos
WHERE org_id = $1 AND id = $2 FOR UPDATE`, orgID, id).Scan(&status, &from, &until)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrCounterPromoNotFound
		}
		if err != nil {
			return err
		}
		if status == CounterPromoEnded && (in.Status == nil || *in.Status != CounterPromoEnded ||
			in.Name != nil || in.PartnerName != nil || in.PartnerURL.Set || in.ConditionsText != nil ||
			in.ValidFrom.Set || in.ValidUntil.Set || in.ExcludedBatchIDs != nil) {
			return ErrCounterPromoEnded
		}
		next := status
		if in.Status != nil {
			if err := counterStatusAllowed(status, *in.Status); err != nil {
				return err
			}
			next = *in.Status
		}
		if in.ValidFrom.Set {
			from = in.ValidFrom.Value
		}
		if in.ValidUntil.Set {
			until = in.ValidUntil.Value
		}
		if err := checkCounterWindow(from, until); err != nil {
			return err
		}
		if next == CounterPromoActive && status != CounterPromoActive {
			// One active promo per shop: the partial unique index is the
			// guard, this check gives the reason.
			var other bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM shop_counter_promos
WHERE org_id = $1 AND status = 'active' AND id <> $2)`, orgID, id).Scan(&other); err != nil {
				return err
			}
			if other {
				return ErrCounterPromoActive
			}
		}
		if in.ExcludedBatchIDs != nil {
			if err := checkOwnBatchesTx(ctx, tx, orgID, excluded); err != nil {
				return err
			}
			if err := setExcludedBatchesTx(ctx, tx, id, excluded); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `
UPDATE shop_counter_promos SET
    name = COALESCE($3, name), partner_name = COALESCE($4, partner_name),
    conditions_text = COALESCE($5, conditions_text), valid_from = $6, valid_until = $7,
    status = $8, updated_at = now(),
    partner_url = CASE WHEN $9::boolean THEN $10 ELSE partner_url END
WHERE org_id = $1 AND id = $2`, orgID, id, in.Name, in.PartnerName, in.ConditionsText, from, until, next,
			in.PartnerURL.Set, newURL); err != nil {
			if isUniqueViolation(err, "shop_counter_promos_one_active_uq") {
				return ErrCounterPromoActive
			}
			return err
		}
		out, err = getCounterPromo(ctx, tx, orgID, id)
		return err
	})
	return out, err
}

// PreviewCounterPromoCodes normalizes text like an upload and marks the codes
// the promo already holds as duplicates; nothing is written.
func (s *Service) PreviewCounterPromoCodes(ctx context.Context, orgID, id uuid.UUID, text string) (CounterCodes, error) {
	res, err := NormalizeCounterCodes(text)
	if err != nil {
		return CounterCodes{}, err
	}
	if err := s.ready(); err != nil {
		return CounterCodes{}, err
	}
	if _, err := getCounterPromo(ctx, s.db, orgID, id); err != nil {
		return CounterCodes{}, err
	}
	taken, err := takenCounterKeys(ctx, s.db, id, res.Accepted)
	if err != nil {
		return CounterCodes{}, err
	}
	return splitTaken(res, taken), nil
}

func takenCounterKeys(ctx context.Context, db gen.DBTX, id uuid.UUID, codes []string) (map[string]bool, error) {
	taken := map[string]bool{}
	if len(codes) == 0 {
		return taken, nil
	}
	keys := make([]string, len(codes))
	for i, c := range codes {
		keys[i] = CounterCodeKey(c)
	}
	rows, err := db.Query(ctx, `SELECT code_key FROM shop_counter_promo_codes
WHERE counter_promo_id = $1 AND code_key = ANY($2::text[])`, id, keys)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			return nil, err
		}
		taken[k] = true
	}
	return taken, rows.Err()
}

// splitTaken moves the accepted codes the promo already holds to the
// rejected list as duplicates, keeping text order within each list.
func splitTaken(res CounterCodes, taken map[string]bool) CounterCodes {
	if len(taken) == 0 {
		return res
	}
	out := CounterCodes{Accepted: []string{}, Rejected: res.Rejected}
	for _, c := range res.Accepted {
		if taken[CounterCodeKey(c)] {
			out.Rejected = append(out.Rejected, CounterCodeRejection{Entry: c, Reason: CounterCodeDuplicate})
			continue
		}
		out.Accepted = append(out.Accepted, c)
	}
	return out
}

// SaveCounterPromoCodes normalizes the text (or the list, one code per
// element) again on the server and stores the accepted codes; a code the
// promo already holds is rejected as a duplicate. Uploads of one promo are
// serialized by its row lock. An ended promo takes no codes (409).
func (s *Service) SaveCounterPromoCodes(ctx context.Context, orgID, id uuid.UUID, text string) (CounterCodesSaved, error) {
	res, err := NormalizeCounterCodes(text)
	if err != nil {
		return CounterCodesSaved{}, err
	}
	var out CounterCodesSaved
	err = s.inTx(ctx, func(tx pgx.Tx, _ *gen.Queries) error {
		var status string
		var have int
		err := tx.QueryRow(ctx, `SELECT status, (SELECT count(*) FROM shop_counter_promo_codes c WHERE c.counter_promo_id = p.id)::int
FROM shop_counter_promos p WHERE p.org_id = $1 AND p.id = $2 FOR UPDATE`, orgID, id).Scan(&status, &have)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrCounterPromoNotFound
		}
		if err != nil {
			return err
		}
		if status == CounterPromoEnded {
			return ErrCounterPromoEnded
		}
		taken, err := takenCounterKeys(ctx, tx, id, res.Accepted)
		if err != nil {
			return err
		}
		res = splitTaken(res, taken)
		if have+len(res.Accepted) > MaxCounterPromoCodesTotal {
			e := invalid("shop.counter_promo_too_many_codes", fmt.Sprintf(
				"a counter promo may hold at most %d codes in total", MaxCounterPromoCodesTotal))
			e.Details = map[string]any{"max_codes": MaxCounterPromoCodesTotal, "have": have}
			return e
		}
		if len(res.Accepted) > 0 {
			keys := make([]string, len(res.Accepted))
			for i, c := range res.Accepted {
				keys[i] = CounterCodeKey(c)
			}
			if _, err := tx.Exec(ctx, `
INSERT INTO shop_counter_promo_codes (counter_promo_id, org_id, code, code_key)
SELECT $1, $2, c, k FROM unnest($3::text[], $4::text[]) AS u(c, k)
ON CONFLICT (counter_promo_id, code_key) DO NOTHING`, id, orgID, res.Accepted, keys); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE shop_counter_promos SET updated_at = now() WHERE id = $1`, id); err != nil {
				return err
			}
		}
		out.Promo, err = getCounterPromo(ctx, tx, orgID, id)
		return err
	})
	if err != nil {
		return CounterCodesSaved{}, err
	}
	out.Saved, out.SavedCount, out.Rejected = res.Accepted, len(res.Accepted), res.Rejected
	return out, nil
}

// IssuedCounterPromoCodes lists the issued codes of a promo, oldest first,
// for the CSV download.
func (s *Service) IssuedCounterPromoCodes(ctx context.Context, orgID, id uuid.UUID) (CounterPromo, []CounterCodeLine, error) {
	p, err := s.GetCounterPromo(ctx, orgID, id)
	if err != nil {
		return CounterPromo{}, nil, err
	}
	rows, err := s.db.Query(ctx, `
SELECT o.number, c.code, c.issued_at FROM shop_counter_promo_codes c
LEFT JOIN shop_orders o ON o.id = c.order_id
WHERE c.org_id = $1 AND c.counter_promo_id = $2 AND c.issued_at IS NOT NULL
ORDER BY c.issued_at, c.id`, orgID, id)
	if err != nil {
		return CounterPromo{}, nil, err
	}
	defer rows.Close()
	out := []CounterCodeLine{}
	for rows.Next() {
		var l CounterCodeLine
		if err := rows.Scan(&l.OrderNumber, &l.Code, &l.IssuedAt); err != nil {
			return CounterPromo{}, nil, err
		}
		out = append(out, l)
	}
	return p, out, rows.Err()
}

// ActiveCounterPromo is what the storefront shows: the shop's active promo
// inside its window that still has a free code (a buyer must not be promised
// a gift that cannot arrive). nil otherwise, and on a failed lookup.
func (s *Service) ActiveCounterPromo(ctx context.Context, orgID uuid.UUID) *CounterPromoPublic {
	if s.ready() != nil {
		return nil
	}
	var p CounterPromoPublic
	err := s.db.QueryRow(ctx, `
SELECT p.partner_name, p.partner_url, p.conditions_text, p.valid_until FROM shop_counter_promos p
WHERE p.org_id = $1 AND p.status = 'active'
  AND (p.valid_from IS NULL OR p.valid_from <= now()) AND (p.valid_until IS NULL OR p.valid_until > now())
  AND EXISTS (SELECT 1 FROM shop_counter_promo_codes c WHERE c.counter_promo_id = p.id AND c.issued_at IS NULL)`,
		orgID).Scan(&p.PartnerName, &p.PartnerURL, &p.Conditions, &p.ValidUntil)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		s.logger.Warn("shop: counter promo lookup for the storefront failed", "org_id", orgID.String(), "error", err.Error())
		return nil
	}
	return &p
}

// CounterPromoForOrder reads the code an order got, nil when it got none. The
// letter reads it on every send, so a resend shows the same code.
func CounterPromoForOrder(ctx context.Context, db gen.DBTX, orgID, orderID uuid.UUID) (*IssuedCounterPromo, error) {
	var out IssuedCounterPromo
	err := db.QueryRow(ctx, `
SELECT p.partner_name, COALESCE(p.partner_url, ''), c.code, p.valid_until, p.conditions_text
FROM shop_counter_promo_codes c JOIN shop_counter_promos p ON p.id = c.counter_promo_id
WHERE c.org_id = $1 AND c.order_id = $2
ORDER BY c.issued_at LIMIT 1`, orgID, orderID).Scan(&out.PartnerName, &out.PartnerURL, &out.Code, &out.ValidUntil, &out.Conditions)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("shop: read the order's counter promo code: %w", err)
	}
	return &out, nil
}

// IssueCounterPromoTx gives a paid order a free code of the shop's running
// counter promo, on tx (the caller's savepoint), and answers the code ("" when
// the order gets none). An order that already has a code answers it again.
// Subscription and ticket-cart orders, and orders that took a code of a batch
// the promo names, get none.
func IssueCounterPromoTx(ctx context.Context, tx pgx.Tx, o gen.ShopOrderRow) (string, error) {
	if o.Origin == OriginSubscription || o.Origin == linkedOrderOrigin {
		return "", nil
	}
	var have string
	err := tx.QueryRow(ctx, `SELECT code FROM shop_counter_promo_codes WHERE order_id = $1 ORDER BY issued_at LIMIT 1`, o.ID).Scan(&have)
	if err == nil {
		return have, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return "", err
	}
	var promoID uuid.UUID
	err = tx.QueryRow(ctx, `
SELECT p.id FROM shop_counter_promos p
WHERE p.org_id = $1 AND p.status = 'active'
  AND (p.valid_from IS NULL OR p.valid_from <= now()) AND (p.valid_until IS NULL OR p.valid_until > now())`,
		o.OrgID).Scan(&promoID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	var viaPartner bool
	if err := tx.QueryRow(ctx, `
SELECT EXISTS (SELECT 1 FROM shop_promo_code_orders h
               JOIN shop_promo_codes c ON c.id = h.code_id
               JOIN shop_counter_promo_batches x ON x.batch_id = c.batch_id AND x.counter_promo_id = $2
               WHERE h.order_id = $1)`, o.ID, promoID).Scan(&viaPartner); err != nil {
		return "", err
	}
	if viaPartner {
		return "", nil
	}
	for attempt := 0; attempt < counterPromoPickAttempts; attempt++ {
		var code string
		err := tx.QueryRow(ctx, `
WITH pick AS (
    SELECT id FROM shop_counter_promo_codes
    WHERE counter_promo_id = $1 AND issued_at IS NULL
    ORDER BY id LIMIT 1
    FOR UPDATE SKIP LOCKED)
UPDATE shop_counter_promo_codes c SET order_id = $2, issued_at = now()
FROM pick WHERE c.id = pick.id AND c.issued_at IS NULL
RETURNING c.code`, promoID, o.ID).Scan(&code)
		if err == nil {
			return code, nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return "", err
		}
		var free bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM shop_counter_promo_codes
WHERE counter_promo_id = $1 AND issued_at IS NULL)`, promoID).Scan(&free); err != nil {
			return "", err
		}
		if !free {
			return "", nil
		}
	}
	return "", nil
}

// issueCounterPromoTx runs IssueCounterPromoTx behind a SAVEPOINT: a failure
// is logged and rolled back alone, and the paid order commits regardless.
func (s *Service) issueCounterPromoTx(ctx context.Context, tx pgx.Tx, o gen.ShopOrderRow) {
	if o.Origin == OriginSubscription || o.Origin == linkedOrderOrigin {
		return
	}
	sp, err := tx.Begin(ctx)
	if err != nil {
		s.logger.Warn("shop: could not open a savepoint, no counter promo code issued", "order_id", o.ID.String(), "error", err.Error())
		return
	}
	code, err := IssueCounterPromoTx(ctx, sp, o)
	if err != nil {
		_ = sp.Rollback(ctx)
		s.logger.Error("shop: counter promo code not issued; the order is unaffected", "order_id", o.ID.String(), "error", err.Error())
		return
	}
	if err := sp.Commit(ctx); err != nil {
		s.logger.Error("shop: counter promo savepoint release failed", "order_id", o.ID.String(), "error", err.Error())
		return
	}
	if code != "" {
		s.logger.Info("shop: counter promo code issued", "order_id", o.ID.String())
	}
}
