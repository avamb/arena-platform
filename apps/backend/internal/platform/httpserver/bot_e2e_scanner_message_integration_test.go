//go:build integration

package httpserver

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
)

const scanMsgAgentTG = int64(7961)

// MA-1C: the organizer sets, changes and removes the message for the
// controller on an order and on a ticket from the order card. The stub records
// message text only, so every effect is checked in the database.
func TestBotE2E_OrderCard_ScannerMessage(t *testing.T) {
	pool := onboardingIntegrationPool(t)
	f := newBotInviteFixture(t, pool)
	other := newBotInviteFixture(t, pool)
	srv := buildBotIntegrationServer(t, pool)
	seed := seedOrdersBotOrg(t, pool, f.orgID)
	// The real router behind two switches: the write of a message, or the read
	// of Anna's order, answers 500.
	var failWrite, failRead atomic.Bool
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if (failWrite.Load() && r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/scanner-message")) ||
			(failRead.Load() && r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/orders/"+seed.anna.String())) {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		srv.router.ServeHTTP(w, r)
	}))
	defer api.Close()
	linkECBotUser(t, f, srv, ecOwnerTG, "owner")
	linkECBotUser(t, f, srv, ecManagerTG, "manager")
	linkECBotUser(t, other, srv, ecOutsiderTG, "owner")

	ctx := context.Background()
	q := gen.New(pool)
	agent, err := q.InsertUser(ctx, f.newEmail("agent"), "x", "ru")
	if err != nil {
		t.Fatalf("InsertUser agent: %v", err)
	}
	if _, err := q.InsertMembership(ctx, agent.ID, f.orgID, "agent"); err != nil {
		t.Fatalf("InsertMembership agent: %v", err)
	}
	if _, err := q.UpsertBotTelegramLink(ctx, scanMsgAgentTG, agent.ID, nil, "ru", &f.orgID); err != nil {
		t.Fatalf("link agent: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM bot_telegram_links WHERE telegram_user_id = $1`, scanMsgAgentTG)
	})

	var first, second uuid.UUID
	var firstNum int64
	if err := pool.QueryRow(ctx, `SELECT id, system_ticket_id FROM tickets WHERE order_id = $1 AND ordinal = 0`, seed.anna).Scan(&first, &firstNum); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT id FROM tickets WHERE order_id = $1 AND ordinal = 1`, seed.anna).Scan(&second); err != nil {
		t.Fatal(err)
	}

	tg := newStubTelegram(t)
	startDialogTestBot(t, pool, api, tg)

	read := func(table string, id uuid.UUID) string {
		t.Helper()
		var msg string
		if err := pool.QueryRow(ctx, `SELECT coalesce(scanner_message, '') FROM `+table+` WHERE id = $1`, id).Scan(&msg); err != nil {
			t.Fatal(err)
		}
		return msg
	}
	stored := func(label, wantOrder, wantFirst, wantSecond string) {
		t.Helper()
		if o, a, b := read("orders", seed.anna), read("tickets", first), read("tickets", second); o != wantOrder || a != wantFirst || b != wantSecond {
			t.Fatalf("%s: order=%q first=%q second=%q, want %q %q %q", label, o, a, b, wantOrder, wantFirst, wantSecond)
		}
	}
	anna := seed.anna.String()
	d := ecDriver{t, tg, ecOwnerTG}

	// Set on the whole order.
	d.press("or:v:"+anna, "Anna")
	d.press("or:m:"+anna, "Выберите весь заказ или один билет")
	d.press("or:me:o:"+anna, "Сообщения пока нет")
	card := d.say("Пропустить <с собакой>\nи гостя", "Сообщение сохранено")
	stored("set", "Пропустить <с собакой>\nи гостя", "", "")
	if !strings.Contains(card, "💬 Сообщение контролёру: Пропустить &lt;с собакой&gt;\nи гостя") {
		t.Errorf("the card does not show the escaped message:\n%s", card)
	}

	// Change it; a text over the limit is refused and the question stays.
	if got := d.press("or:me:o:"+anna, "Не больше 500 знаков"); !strings.Contains(got, "Сейчас:\nПропустить") {
		t.Errorf("the edit screen does not show the current message:\n%s", got)
	}
	d.say(strings.Repeat("я", 501), "Сообщение слишком длинное")
	stored("too long", "Пропустить <с собакой>\nи гостя", "", "")
	full := strings.Repeat("я", 500)
	d.say(full, "Сообщение сохранено")
	stored("500 runes", full, "", "")
	d.press("or:me:o:"+anna, "Сейчас:")
	d.say("Новый текст", "Сообщение сохранено")
	stored("changed", "Новый текст", "", "")

	// One ticket: its own line on the card.
	d.press("or:m:"+anna, "Выберите весь заказ")
	d.press("or:me:t:"+first.String(), "Сообщения пока нет")
	card = d.say("Столик 5", "Сообщение сохранено")
	stored("ticket", "Новый текст", "Столик 5", "")
	line := fmt.Sprintf("💬 Контролёру, билет №%d: Столик 5", firstNum)
	if !strings.Contains(card, line) || !strings.Contains(card, "Сообщение контролёру: Новый текст") {
		t.Errorf("the card lacks %q or the order message:\n%s", line, card)
	}

	// Another screen ends the typed step: the next word is not a message.
	d.press("or:me:o:"+anna, "Сейчас:")
	d.press("or:v:"+anna, "Anna")
	d.say("не сообщение", "Я не понял")
	d.press("or:me:t:"+first.String(), "Сейчас:")
	d.press("or:b", "Последние · ")
	d.say("не сообщение", "заказов не нашлось")
	stored("left the step", "Новый текст", "Столик 5", "")

	// A ticket press with another order's card behind it is refused.
	for _, press := range []string{"or:me:t:", "or:md:t:"} {
		d.press("or:v:"+seed.boris.String(), "Boris")
		d.press(press+first.String(), "Этот диалог устарел")
		stored("forged "+press, "Новый текст", "Столик 5", "")
	}

	// The agent sees no sales and changes nothing.
	ag := ecDriver{t, tg, scanMsgAgentTG}
	for _, press := range []string{"or:m:" + anna, "or:me:o:" + anna, "or:md:o:" + anna, "or:me:t:" + first.String(), "or:md:t:" + first.String()} {
		ag.press(press, "Ваша роль")
	}
	ag.say("сообщение агента", "Я не понял")
	stored("agent", "Новый текст", "Столик 5", "")

	// Another organization.
	out := ecDriver{t, tg, ecOutsiderTG}
	for _, press := range []string{"or:m:" + anna, "or:me:o:" + anna, "or:md:o:" + anna} {
		if got := out.press(press, "Не найдено"); strings.Contains(got, "Новый текст") {
			t.Errorf("%s leaked the message:\n%s", press, got)
		}
	}
	out.press("or:me:t:"+first.String(), "Этот диалог устарел")
	stored("outsider", "Новый текст", "Столик 5", "")

	// The manager removes both: the ticket's first, the order's stays.
	m := ecDriver{t, tg, ecManagerTG}
	m.press("or:v:"+anna, "Столик 5")
	m.press("or:me:t:"+first.String(), "Сейчас:\nСтолик 5")
	card = m.press("or:md:t:"+first.String(), "Сообщение убрано")
	stored("ticket removed", "Новый текст", "", "")
	if strings.Contains(card, "Столик 5") || !strings.Contains(card, "Новый текст") {
		t.Errorf("card after the ticket removal:\n%s", card)
	}
	m.press("or:me:o:"+anna, "Сейчас:")
	card = m.press("or:md:o:"+anna, "Сообщение убрано")
	stored("order removed", "", "", "")
	if strings.Contains(card, "Новый текст") {
		t.Errorf("card after the order removal:\n%s", card)
	}
	// The removal ended the question.
	m.say("после удаления", "Я не понял")
	stored("after removal", "", "", "")

	// A failed write: nothing is stored, the question is over, and "Try again"
	// asks again.
	d.press("or:v:"+anna, "Anna")
	for _, c := range []struct{ press, text, order, first string }{
		{"or:me:o:" + anna, "С повтора", "С повтора", ""},
		{"or:me:t:" + first.String(), "Билет с повтора", "С повтора", "Билет с повтора"},
	} {
		wantOrder, wantFirst := read("orders", seed.anna), read("tickets", first)
		d.press(c.press, "Сообщения пока нет")
		failWrite.Store(true)
		d.say("не дойдёт", "Сообщение не сохранено")
		failWrite.Store(false)
		if got, want := scButtons(tg, ecOwnerTG, c.press), []string{c.press, "or:v:" + anna}; fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("buttons after a failed write: %q, want %q", got, want)
		}
		d.say("лишнее слово", "Я не понял")
		stored("failed write "+c.press, wantOrder, wantFirst, "")
		d.press(c.press, "Сообщения пока нет")
		d.say(c.text, "Сообщение сохранено")
		stored("retried "+c.press, c.order, c.first, "")
	}

	// The order cannot be read again, after a write or after a refused text:
	// the next text is not a message either.
	d.press("or:me:o:"+anna, "Сейчас:")
	failRead.Store(true)
	d.say("Записано без карточки", "что-то пошло не так")
	failRead.Store(false)
	d.say("лишнее слово", "Я не понял")
	stored("card not read", "Записано без карточки", "Билет с повтора", "")
	d.press("or:me:o:"+anna, "Сейчас:")
	failRead.Store(true)
	d.say(strings.Repeat("я", 501), "что-то пошло не так")
	failRead.Store(false)
	d.say("лишнее слово", "Я не понял")
	stored("refused, order not read", "Записано без карточки", "Билет с повтора", "")
}
