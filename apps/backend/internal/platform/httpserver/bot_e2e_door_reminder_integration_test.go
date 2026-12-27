//go:build integration

package httpserver

// The buttons of a door reminder (spec 75, section 5) through the real bot and
// router: the message came from arena-worker, so the bot never saw it go out,
// and it may be older than the bot's process. Every button works, one after
// another, and the reminder keeps them.

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/doorbutton"
)

const doorReminderManagerTG = int64(7893)

func TestBotE2E_DoorReminderButtonsKeepWorking(t *testing.T) {
	pool := onboardingIntegrationPool(t)
	f := newBotInviteFixture(t, pool)
	srv := buildBotIntegrationServer(t, pool)
	api := httptest.NewServer(srv.router)
	defer api.Close()
	seed := seedPromoOrg(t, pool, f.orgID)
	t.Cleanup(func() { seed.exec(`DELETE FROM scanner_pairing_codes WHERE org_id = $1`, f.orgID) })
	linkECBotUser(t, f, srv, doorReminderManagerTG, "manager")
	tg := newStubTelegram(t)
	startPromoTestBot(t, pool, api, tg)
	d := ecDriver{t, tg, doorReminderManagerTG}
	d.say("/start", "Что будем делать?") // the bot knows the chat and its live screen

	// The worker's message: an id the bot has not seen, sent a day ago.
	const reminder = 900001
	press := func(data, expect string) {
		t.Helper()
		m := tg.mark()
		time.Sleep(200 * time.Millisecond)
		tg.updates <- json.RawMessage(fmt.Sprintf(
			`"callback_query":{"id":"cb-%d","from":{"id":%d,"is_bot":false,"first_name":"U","language_code":"ru"},"chat_instance":"x","data":%q,`+
				`"message":{"message_id":%d,"date":%d,"chat":{"id":%d,"type":"private"},"text":"reminder","reply_markup":{"inline_keyboard":[[{"text":"b","callback_data":%q}]]}}}`,
			time.Now().UnixNano()%1_000_000, doorReminderManagerTG, data, reminder, time.Now().Add(-24*time.Hour).Unix(), doorReminderManagerTG, data))
		tg.waitSince(t, m, expect)
	}
	retired := tg.retiredCount()
	press(doorbutton.AddController(f.orgID, seed.sessA[0]), "Кого добавить?")
	press(doorbutton.ConnectPhone(f.orgID), "Откройте эту ссылку")
	press(doorbutton.Controllers(f.orgID), "Люди, которые проверяют")
	press(doorbutton.AddController(f.orgID, seed.sessA[1]), "Кого добавить?")

	// Each press took the buttons of the bot's previous screen, never of the
	// reminder: that would be a second one each time.
	time.Sleep(500 * time.Millisecond)
	if n := tg.retiredCount() - retired; n > 4 {
		t.Fatalf("%d messages lost their buttons after 4 presses", n)
	}
}
