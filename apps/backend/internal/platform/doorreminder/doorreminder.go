// Package doorreminder is the worker job that reminds an organization's owners
// and managers who checks tickets at the entrance (spec 75, section 5): a
// personal message of the event-center bot to every active org_admin and
// organizer with a live bot link. It never posts to a group.
//
// Two kinds, counted from the doors time of the date, or its start when there
// is none (Due):
//
//   - day: 24 to 20 hours before;
//   - soon: 3 hours to 30 minutes before, only while no phone that can
//     check tickets on the date was seen in the last 30 days
//     (OverviewSession.PhonesRecent).
//
// Rules:
//
//   - only scheduled dates arena sells, with at least one valid ticket;
//   - one message per person, organization, kind and run, whatever the number
//     of dates;
//   - a date that enters the day window takes along the other dates of the
//     organization on the same calendar day (each on the clock of its venue)
//     whose entrance is still ahead, so two shows of a day make one message;
//     "soon" is for each date apart, but a person gets at most one "soon" of an
//     organization in 3 hours (soonEvery): a date held back is not claimed, so
//     a later run may still tell about it;
//   - each (date, start time, kind, person) at most once: the scanner_reminders
//     rows are inserted BEFORE the message is sent. A send that failed for a
//     passing reason takes them back, so the next run tries again; a refused
//     chat (the bot is blocked) keeps them. A moved date has a new start time
//     and reminds again;
//   - everything is read again for each person right before the claim, so a
//     phone connected a minute ago silences "soon";
//   - a failure of one organization or person is logged and the rest go on.
package doorreminder

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/i18n"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/salesnotify"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/scannerapp"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/worker"
)

// JobType is the self-scheduling worker job.
const JobType = "scanner.door_reminder"

// DefaultInterval is how often the job looks at the clock.
const DefaultInterval = 5 * time.Minute

// The kinds, as stored in scanner_reminders.kind.
const (
	KindDay  = "day"
	KindSoon = "soon"
)

const (
	dayFrom, dayUntil = 24 * time.Hour, 20 * time.Hour
	// sameDay is how far ahead the last date of a day may be when the first
	// one enters the window (a day of 25 hours included).
	sameDay             = dayFrom + 25*time.Hour
	soonFrom, soonUntil = 3 * time.Hour, 30 * time.Minute

	// soonEvery is the least time between two soon messages of one
	// organization to one person.
	soonEvery = 3 * time.Hour

	// runLimit bounds one run; whoever is left is reached by the next one.
	runLimit = 4 * time.Minute
	// releaseLimit bounds the return of a claim after the run was cancelled.
	releaseLimit = 10 * time.Second
)

// Due is the kind that is due at now for a date whose entrance opens at opens,
// "" for none. A window includes its first moment and not its last.
func Due(now, opens time.Time) string {
	left := opens.Sub(now)
	switch {
	case left <= dayFrom && left > dayUntil:
		return KindDay
	case left <= soonFrom && left > soonUntil:
		return KindSoon
	}
	return ""
}

// Sender sends one personal message with buttons (salesnotify.TelegramSender
// with the token of the event-center bot).
type Sender interface {
	SendCard(ctx context.Context, chatID, text string, rows [][]salesnotify.Button) (int64, error)
}

// Options configures the job.
type Options struct {
	Pool *pgxpool.Pool
	// Sender may be nil (no bot token): the job then does nothing.
	Sender   Sender
	Bundle   *i18n.Bundle
	Logger   *slog.Logger
	Interval time.Duration
}

// Job is the worker job.
type Job struct {
	pool     *pgxpool.Pool
	sender   Sender
	texts    texts
	logger   *slog.Logger
	interval time.Duration
}

// New builds the job; a zero interval takes the default.
func New(o Options) *Job {
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	if o.Interval <= 0 {
		o.Interval = DefaultInterval
	}
	return &Job{pool: o.Pool, sender: o.Sender, texts: texts{o.Bundle}, logger: o.Logger, interval: o.Interval}
}

// ScheduleInitialJob seeds the queue at worker start.
func ScheduleInitialJob(ctx context.Context, pool *pgxpool.Pool) error {
	return worker.ScheduleInitial(ctx, pool, JobType)
}

// Handler is the worker handler. The next run is queued BEFORE the work, so a
// failing run never ends the chain; a failure is logged and the job succeeds.
func (j *Job) Handler() func(ctx context.Context, payload []byte) error {
	return func(ctx context.Context, _ []byte) error {
		if err := worker.ScheduleNext(ctx, j.pool, JobType, time.Now().Add(j.interval)); err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(ctx, runLimit)
		defer cancel()
		n, err := j.RunOnce(ctx, time.Now().UTC())
		if err != nil {
			j.logger.Warn("door reminders failed", slog.String("error", err.Error()))
		}
		if n > 0 {
			j.logger.Info("door reminders", slog.Int("messages", n))
		}
		return nil
	}
}

// date is one date the reminder is about, or may take along.
type date struct {
	SessionID uuid.UUID
	EventID   uuid.UUID
	StartAt   time.Time
}

// batch is what one organization is reminded of in one run and one kind.
type batch struct {
	OrgID   uuid.UUID
	OrgName string
	Kind    string
	Dates   []date
	due     bool // one of the dates is in the window of Kind
}

// localDay is the calendar day of the date on the clock of its venue.
func localDay(start time.Time, tz *string) string {
	l, _ := inZone(start, tz)
	// allow:timeformat: a comparison key, not a wire timestamp
	return l.Format("2006-01-02")
}

// pickDay keeps the dates of a day message: the ones in the day window and the
// ones ahead on the same day; none without a date in the window.
func pickDay(now time.Time, dates []scannerapp.OverviewSession) []scannerapp.OverviewSession {
	days := map[string]bool{}
	for _, d := range dates {
		if Due(now, opensAt(d)) == KindDay {
			days[localDay(d.StartAt, d.Timezone)] = true
		}
	}
	var out []scannerapp.OverviewSession
	for _, d := range dates {
		if days[localDay(d.StartAt, d.Timezone)] && opensAt(d).After(now) {
			out = append(out, d)
		}
	}
	return out
}

// batches lists, for each organization, the dates due for "soon" and, when one
// is due for "day", every date near enough to go with it (collect chooses).
func (j *Job) batches(ctx context.Context, now time.Time) ([]*batch, error) {
	rows, err := j.pool.Query(ctx, `
		SELECT e.org_id, o.name, s.id, s.event_id, s.start_at, COALESCE(s.doors_open_at, s.start_at)
		FROM   sessions s
		JOIN   events e        ON e.id = s.event_id AND e.deleted_at IS NULL AND e.status <> 'cancelled'
		JOIN   organizations o ON o.id = e.org_id AND o.deleted_at IS NULL
		WHERE  s.deleted_at IS NULL
		  AND  s.status = 'scheduled'
		  AND  s.sales_mode <> 'external'
		  AND  s.start_at > $1
		  AND  COALESCE(s.doors_open_at, s.start_at) > $1
		  AND  COALESCE(s.doors_open_at, s.start_at) <= $2
		  AND  EXISTS (SELECT 1 FROM tickets t WHERE t.session_id = s.id AND t.status = 'active')
		ORDER  BY e.org_id, s.start_at, s.id`, now, now.Add(sameDay))
	if err != nil {
		return nil, fmt.Errorf("doorreminder: read dates: %w", err)
	}
	defer rows.Close()
	var all []*batch
	at := map[string]*batch{}
	for rows.Next() {
		var (
			org   uuid.UUID
			name  string
			d     date
			opens time.Time
		)
		if err := rows.Scan(&org, &name, &d.SessionID, &d.EventID, &d.StartAt, &opens); err != nil {
			return nil, fmt.Errorf("doorreminder: read dates: %w", err)
		}
		due := Due(now, opens)
		for _, kind := range []string{KindDay, KindSoon} {
			if kind == KindSoon && due != KindSoon {
				continue
			}
			key := org.String() + kind
			b := at[key]
			if b == nil {
				b = &batch{OrgID: org, OrgName: name, Kind: kind}
				at[key] = b
				all = append(all, b)
			}
			b.Dates = append(b.Dates, d)
			b.due = b.due || due == kind
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("doorreminder: read dates: %w", err)
	}
	var out []*batch
	for _, b := range all {
		if b.due {
			out = append(out, b)
		}
	}
	return out, nil
}

// person is one recipient with the live bot links.
type person struct {
	UserID uuid.UUID
	Chats  []chat
}

type chat struct {
	ID     int64
	Locale string
}

// people are the active owners and managers of the organization who can be
// reached. A platform role gives no reminder.
func (j *Job) people(ctx context.Context, orgID uuid.UUID) ([]person, error) {
	rows, err := j.pool.Query(ctx, `
		SELECT u.id, l.telegram_user_id, l.locale
		FROM   users u
		JOIN   bot_telegram_links l ON l.user_id = u.id AND l.revoked_at IS NULL
		WHERE  u.deactivated_at IS NULL AND u.anonymized_at IS NULL
		  AND  EXISTS (SELECT 1 FROM memberships m
		               WHERE m.user_id = u.id AND m.org_id = $1 AND m.status = 'active'
		                 AND m.role IN ('org_admin', 'organizer'))
		ORDER  BY u.id, l.telegram_user_id`, orgID)
	if err != nil {
		return nil, fmt.Errorf("doorreminder: read people: %w", err)
	}
	defer rows.Close()
	var out []person
	for rows.Next() {
		var (
			id uuid.UUID
			c  chat
		)
		if err := rows.Scan(&id, &c.ID, &c.Locale); err != nil {
			return nil, fmt.Errorf("doorreminder: read people: %w", err)
		}
		if n := len(out); n == 0 || out[n-1].UserID != id {
			out = append(out, person{UserID: id})
		}
		out[len(out)-1].Chats = append(out[len(out)-1].Chats, c)
	}
	return out, rows.Err()
}

// RunOnce sends every reminder due at now and answers how many people got one.
// The error joins the failures that did not stop the run.
func (j *Job) RunOnce(ctx context.Context, now time.Time) (int, error) {
	if j.sender == nil {
		return 0, nil
	}
	bs, err := j.batches(ctx, now)
	if err != nil {
		return 0, err
	}
	sent := 0
	var errs []error
	for _, b := range bs {
		ps, err := j.people(ctx, b.OrgID)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		for _, p := range ps {
			if err := ctx.Err(); err != nil {
				return sent, errors.Join(append(errs, err)...)
			}
			ok, err := j.remind(ctx, now, b, p)
			if err != nil {
				errs = append(errs, fmt.Errorf("organization %s, user %s: %w", b.OrgID, p.UserID, err))
			}
			if ok {
				sent++
			}
		}
	}
	return sent, errors.Join(errs...)
}

// remind sends one person the dates of b they were not told about yet.
func (j *Job) remind(ctx context.Context, now time.Time, b *batch, p person) (bool, error) {
	open, err := j.unclaimed(ctx, now, b, p.UserID)
	if err != nil || len(open) == 0 {
		return false, err
	}
	msg, err := j.collect(ctx, now, b, open)
	if err != nil || len(msg.Dates) == 0 {
		return false, err
	}
	claims, err := j.claim(ctx, now, b, p.UserID, &msg)
	if err != nil || len(claims) == 0 {
		return false, err
	}
	delivered := false
	var failure error
	for _, c := range p.Chats {
		text, rows := j.texts.render(c.Locale, msg)
		_, err := j.sender.SendCard(ctx, strconv.FormatInt(c.ID, 10), text, rows)
		var perm *salesnotify.PermanentError
		switch {
		case err == nil:
			delivered = true
		case errors.As(err, &perm):
			// The person blocked the bot or deleted the chat: trying again
			// is pointless.
			j.logger.Info("door reminder refused by the chat", slog.String("user_id", p.UserID.String()), slog.Int("code", perm.Code))
		default:
			failure = err
		}
	}
	if delivered || failure == nil {
		return delivered, nil
	}
	// Nothing arrived for a passing reason: the next run tries again. The
	// run may be over already, the claim must go back all the same.
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), releaseLimit)
	defer cancel()
	if _, err := j.pool.Exec(rctx, `DELETE FROM scanner_reminders WHERE id = ANY($1::uuid[])`, claims); err != nil {
		return false, fmt.Errorf("doorreminder: take back the claim: %w", errors.Join(err, failure))
	}
	return false, fmt.Errorf("doorreminder: send: %w", failure)
}

// unclaimed are the dates of b the person has no reminder of; none for soon
// when the person got one of this organization less than soonEvery ago.
func (j *Job) unclaimed(ctx context.Context, now time.Time, b *batch, userID uuid.UUID) ([]date, error) {
	ids, starts := make([]uuid.UUID, len(b.Dates)), make([]time.Time, len(b.Dates))
	for i, d := range b.Dates {
		ids[i], starts[i] = d.SessionID, d.StartAt
	}
	rows, err := j.pool.Query(ctx, `
		SELECT x.n
		FROM   unnest($1::uuid[], $2::timestamptz[]) WITH ORDINALITY AS x(session_id, start_at, n)
		WHERE  NOT EXISTS (SELECT 1 FROM scanner_reminders r
		                   WHERE r.session_id = x.session_id AND r.start_at = x.start_at
		                     AND r.kind = $3 AND r.user_id = $4)
		  AND  ($3 <> 'soon' OR NOT EXISTS (
		           SELECT 1 FROM scanner_reminders r
		           WHERE r.org_id = $5 AND r.user_id = $4 AND r.kind = 'soon' AND r.created_at > $6))
		ORDER  BY x.n`, ids, starts, b.Kind, userID, b.OrgID, now.Add(-soonEvery))
	if err != nil {
		return nil, fmt.Errorf("doorreminder: read claims: %w", err)
	}
	ns, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return nil, fmt.Errorf("doorreminder: read claims: %w", err)
	}
	out := make([]date, 0, len(ns))
	for _, n := range ns {
		out = append(out, b.Dates[n-1])
	}
	return out, nil
}

// collect reads the controllers and phones of the dates as of this moment and
// drops the dates that need no reminder any more: moved, cancelled, without
// tickets, or, for "soon", with a phone seen lately.
func (j *Job) collect(ctx context.Context, now time.Time, b *batch, dates []date) (message, error) {
	msg := message{Kind: b.Kind, OrgID: b.OrgID, OrgName: b.OrgName}
	ov, err := scannerapp.ReadOverview(ctx, j.pool, b.OrgID, nil, now)
	if err != nil {
		return message{}, err
	}
	at := map[uuid.UUID]scannerapp.OverviewSession{}
	add := func(o scannerapp.Overview) {
		for _, s := range o.Sessions {
			at[s.SessionID] = s
		}
	}
	add(ov)
	asked := map[uuid.UUID]bool{}
	for _, d := range dates {
		if _, ok := at[d.SessionID]; !ok && len(ov.Sessions) >= scannerapp.OverviewLimit && !asked[d.EventID] {
			// The overview is limited to the next dates of the organization.
			asked[d.EventID] = true
			one, err := scannerapp.ReadOverview(ctx, j.pool, b.OrgID, &d.EventID, now)
			if err != nil {
				return message{}, err
			}
			add(one)
		}
		s, ok := at[d.SessionID]
		if !ok || !s.StartAt.Equal(d.StartAt) || s.TicketsTotal == 0 {
			continue
		}
		if b.Kind == KindSoon && (Due(now, opensAt(s)) != KindSoon || s.PhonesRecent > 0) {
			continue
		}
		msg.Dates = append(msg.Dates, s)
	}
	if b.Kind == KindDay {
		msg.Dates = pickDay(now, msg.Dates)
	}
	for _, c := range ov.Standing {
		for _, s := range msg.Dates {
			if c.ValidUntil == nil || c.ValidUntil.After(s.StartAt) {
				msg.Standing = append(msg.Standing, c)
				break
			}
		}
	}
	return msg, nil
}

func opensAt(s scannerapp.OverviewSession) time.Time {
	if s.DoorsOpenAt != nil {
		return *s.DoorsOpenAt
	}
	return s.StartAt
}

// claim records the reminders of msg and leaves in it the dates this run got;
// another worker may have taken some. It answers the ids of its rows.
func (j *Job) claim(ctx context.Context, now time.Time, b *batch, userID uuid.UUID, msg *message) ([]uuid.UUID, error) {
	ids, starts := make([]uuid.UUID, len(msg.Dates)), make([]time.Time, len(msg.Dates))
	for i, d := range msg.Dates {
		ids[i], starts[i] = d.SessionID, d.StartAt
	}
	rows, err := j.pool.Query(ctx, `
		INSERT INTO scanner_reminders (org_id, session_id, start_at, kind, user_id, created_at)
		SELECT $1, x.session_id, x.start_at, $4, $5, $6
		FROM   unnest($2::uuid[], $3::timestamptz[]) AS x(session_id, start_at)
		ON CONFLICT (session_id, start_at, kind, user_id) DO NOTHING
		RETURNING id, session_id`, b.OrgID, ids, starts, b.Kind, userID, now)
	if err != nil {
		return nil, fmt.Errorf("doorreminder: claim: %w", err)
	}
	defer rows.Close()
	var claims []uuid.UUID
	mine := map[uuid.UUID]bool{}
	for rows.Next() {
		var id, session uuid.UUID
		if err := rows.Scan(&id, &session); err != nil {
			return nil, fmt.Errorf("doorreminder: claim: %w", err)
		}
		claims = append(claims, id)
		mine[session] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("doorreminder: claim: %w", err)
	}
	kept := msg.Dates[:0]
	for _, d := range msg.Dates {
		if mine[d.SessionID] {
			kept = append(kept, d)
		}
	}
	msg.Dates = kept
	return claims, nil
}
