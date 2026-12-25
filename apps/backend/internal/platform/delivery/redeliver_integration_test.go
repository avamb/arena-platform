//go:build integration

package delivery

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/emailstatus"
)

// lostRig is an order of three whose jobs all gave up two hours ago.
func lostRig(t *testing.T) *letterRig {
	r := newLetterRig(t, relayUp)
	r.enqueue()
	r.exec(`UPDATE worker_jobs SET status = 'failed', attempts = 12, last_error = 'smtp: dial: connection refused'
		WHERE payload->>'ticket_id' = ANY($1)`, r.tickets)
	r.age("2 hours")
	return r
}

func (r *letterRig) exec(sql string, args ...any) {
	r.t.Helper()
	if _, err := r.pool.Exec(r.ctx, sql, args...); err != nil {
		r.t.Fatalf("%v\n%s", err, sql)
	}
}

func (r *letterRig) wantQueued(want int, what string) {
	r.t.Helper()
	r.sweep()
	if n := r.jobs(`status = 'pending'`); n != want {
		r.t.Errorf("%s: %d jobs queued, want %d", what, n, want)
	}
}

// TestRedeliver_LostOrderGetsOneLetter: the tickets of one order share a
// letter, so one job is queued, with the payload of the last one.
func TestRedeliver_LostOrderGetsOneLetter(t *testing.T) {
	r := lostRig(t)
	r.exec(`UPDATE worker_jobs SET payload = payload || '{"locale":"cs","template":"ticket","org_name":"Kept"}' WHERE payload->>'ticket_id' = ANY($1)`, r.tickets)
	r.wantQueued(1, "lost order")
	var raw []byte
	var attempts int
	if err := r.pool.QueryRow(r.ctx, `SELECT payload, max_attempts FROM worker_jobs WHERE status = 'pending' AND payload->>'ticket_id' = ANY($1)`,
		r.tickets).Scan(&raw, &attempts); err != nil {
		t.Fatal(err)
	}
	var p Payload
	if err := json.Unmarshal(raw, &p); err != nil || p.Locale != "cs" || p.Template != "ticket" || p.OrgName != "Kept" || attempts != 12 {
		t.Errorf("payload = %s (max_attempts %d)", raw, attempts)
	}
	r.work(r.idle)
	if _, n := r.relay.counts(); n != 1 {
		t.Fatalf("the buyer got %d letters, want 1", n)
	}
	r.wantDeliveries(StatusSent)
	r.age("2 hours")
	r.wantQueued(0, "accepted letter")
}

// TestRedeliver_TwoSweepsAtOnceQueueOneJob holds the sweep's lock until both
// passes wait for it, so they really overlap.
func TestRedeliver_TwoSweepsAtOnceQueueOneJob(t *testing.T) {
	r := lostRig(t)
	gate, err := r.pool.Begin(r.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = gate.Rollback(r.ctx) }()
	if _, err := gate.Exec(r.ctx, `SELECT pg_advisory_xact_lock(hashtext($1))`, JobTypeRedeliverSweep); err != nil {
		t.Fatal(err)
	}
	errs := make(chan error, 2)
	for range 2 {
		go func() {
			_, err := RedeliverLost(r.ctx, r.pool, time.Now())
			errs <- err
		}()
	}
	waiting := 0
	for deadline := time.Now().Add(10 * time.Second); waiting < 2 && time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if err := gate.QueryRow(r.ctx, `SELECT count(*) FROM pg_locks w JOIN pg_locks h USING (locktype, database, classid, objid, objsubid)
			WHERE w.locktype = 'advisory' AND NOT w.granted AND h.granted AND h.pid = pg_backend_pid()`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
	}
	if waiting != 2 {
		t.Errorf("%d passes wait for the lock, want 2", waiting)
	}
	if err := gate.Commit(r.ctx); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(<-errs, <-errs); err != nil {
		t.Fatal(err)
	}
	if n := r.jobs(`status = 'pending'`); n != 1 {
		t.Fatalf("%d jobs queued, want 1", n)
	}
}

// TestRedeliver_AtMostTwiceAndAnHourApart follows one letter through an outage
// that does not end.
func TestRedeliver_AtMostTwiceAndAnHourApart(t *testing.T) {
	r := lostRig(t)
	giveUp := func() {
		r.exec(`UPDATE worker_jobs SET status = 'failed', attempts = 12, last_error = 'connection refused'
			WHERE status = 'pending' AND payload->>'ticket_id' = ANY($1)`, r.tickets)
	}
	r.wantQueued(1, "first requeue")
	r.wantQueued(1, "while a job is queued")
	giveUp()
	r.wantQueued(0, "within the hour")
	r.age("90 minutes")
	r.wantQueued(1, "second requeue")
	giveUp()
	r.age("90 minutes")
	r.wantQueued(0, "third requeue")
	// A resend by hand is a new request with its own job and two requeues.
	r.exec(`UPDATE delivery_jobs SET queued_at = now() WHERE ticket_id::text = ANY($1)`, r.tickets)
	r.enqueue()
	giveUp()
	r.age("61 minutes")
	r.wantQueued(1, "asked for again")
}

// TestRedeliver_RowWithoutAJobIsLeftAlone: the gateway's SEND_TICKETS_TO_EMAIL
// sets the row back to pending and queues no job; nobody promised that letter.
func TestRedeliver_RowWithoutAJobIsLeftAlone(t *testing.T) {
	r := newLetterRig(t, relayUp)
	r.age("2 hours")
	r.wantQueued(0, "no job at all")

	r = lostRig(t)
	r.exec(`UPDATE delivery_jobs SET queued_at = now() - interval '90 minutes' WHERE ticket_id::text = ANY($1)`, r.tickets)
	r.wantQueued(0, "only a job from before the row was asked for again")
}

// TestRedeliver_FailuresAfterTheHandOver: jobs of the older worker carry no
// "permanent" mark, so the text decides whether the buyer may have the letter.
func TestRedeliver_FailuresAfterTheHandOver(t *testing.T) {
	const final = "delivery: send email to b@example.test: smtp: final DATA response: "
	for text, want := range map[string]int{
		final + "EOF": 0,
		final + "read tcp 127.0.0.1:1->127.0.0.1:2: i/o timeout": 0,
		final + `short response: "??"`:                           0,
		final + "354 go on":                                      0,
		final + "451 4.3.0 try again later":                      1,
		final + "554 5.6.0 message rejected":                     1,
		final + "421":                                            1,
		"smtp: dial: connection refused":                         1,
	} {
		t.Run(text, func(t *testing.T) {
			r := lostRig(t)
			r.exec(`UPDATE worker_jobs SET last_error = $2 WHERE payload->>'ticket_id' = ANY($1)`, r.tickets, text)
			r.wantQueued(want, text)
		})
	}
	t.Run("one job of the order got no answer", func(t *testing.T) {
		r := lostRig(t)
		r.exec(`UPDATE worker_jobs SET last_error = $2, created_at = created_at + interval '1 second'
			WHERE payload->>'ticket_id' = $1`, r.tickets[0], final+"EOF")
		r.exec(`UPDATE worker_jobs SET created_at = created_at + interval '5 seconds' WHERE payload->>'ticket_id' = $1`, r.tickets[1])
		r.wantQueued(0, "an earlier job may have delivered it")
	})
}

// TestRedeliver_Exclusions: each case alone keeps the sweep's hands off.
func TestRedeliver_Exclusions(t *testing.T) {
	cases := map[string]func(r *letterRig){
		"younger than an hour": func(r *letterRig) {
			r.exec(`UPDATE delivery_jobs SET queued_at = now() - interval '50 minutes' WHERE ticket_id::text = ANY($1)`, r.tickets)
		},
		"older than two days": func(r *letterRig) { r.age("47 hours") },
		"ticket cancelled": func(r *letterRig) {
			r.exec(`UPDATE tickets SET status = 'cancelled' WHERE id::text = ANY($1)`, r.tickets)
		},
		"session over": func(r *letterRig) {
			r.exec(`UPDATE sessions SET doors_open_at = NULL, start_at = now() - interval '3 hours', end_at = now() - interval '1 hour',
				sales_end_at = now() - interval '3 hours' WHERE id = $1`, r.seed.SessionID)
		},
		"session cancelled": func(r *letterRig) {
			r.exec(`UPDATE sessions SET status = 'cancelled' WHERE id = $1`, r.seed.SessionID)
		},
		"failed for good": func(r *letterRig) {
			r.exec(`UPDATE worker_jobs SET last_error = 'permanent: refused' WHERE payload->>'ticket_id' = ANY($1)`, r.tickets)
		},
		"last job done": func(r *letterRig) {
			r.exec(`UPDATE worker_jobs SET status = 'done', last_error = NULL WHERE payload->>'ticket_id' = ANY($1)`, r.tickets)
		},
		"being sent": func(r *letterRig) {
			r.exec(`UPDATE delivery_jobs SET status = 'processing' WHERE ticket_id::text = ANY($1)`, r.tickets)
		},
		"refused address": func(r *letterRig) {
			r.exec(`UPDATE delivery_jobs SET status = 'failed' WHERE ticket_id::text = ANY($1)`, r.tickets)
		},
		"accepted": func(r *letterRig) {
			r.exec(`UPDATE delivery_jobs SET status = 'sent' WHERE ticket_id::text = ANY($1)`, r.tickets)
		},
		"letter without an answer": func(r *letterRig) {
			id, err := emailstatus.Begin(r.ctx, r.pool, emailstatus.NewLetter{OrgID: seedOrgID(r.ctx, r.t, r.pool, r.seed.OrderID),
				OrderID: &r.seed.OrderID, Kind: emailstatus.KindTicket, Recipient: r.seed.RecipientEmail, DeliveryJobIDs: r.seed.JobIDs})
			if err != nil {
				r.t.Fatal(err)
			}
			if err := emailstatus.MarkHandedOver(r.ctx, r.pool, id); err != nil {
				r.t.Fatal(err)
			}
		},
		"bounced letter": func(r *letterRig) {
			id := uuid.New()
			r.exec(`INSERT INTO email_letters (id, org_id, order_id, kind, recipient, status) VALUES ($1, $2, $3, 'ticket', $4, 'failed')`,
				id, seedOrgID(r.ctx, r.t, r.pool, r.seed.OrderID), r.seed.OrderID, r.seed.RecipientEmail)
			r.exec(`UPDATE delivery_jobs SET email_letter_id = $2 WHERE ticket_id::text = ANY($1)`, r.tickets, id)
		},
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			r := lostRig(t)
			change(r)
			r.sweep()
			if n := r.jobs(`status = 'pending'`); n != 0 {
				t.Fatalf("%d jobs queued, want none", n)
			}
		})
	}
	t.Run("another ticket of the order is on its way", func(t *testing.T) {
		r := lostRig(t)
		r.exec(`UPDATE worker_jobs SET status = 'claimed', claimed_at = now() WHERE payload->>'ticket_id' = $1`, r.tickets[2])
		r.sweep()
		if n := r.jobs(`status = 'pending'`); n != 0 {
			t.Fatalf("%d jobs queued beside a running one", n)
		}
	})
}
