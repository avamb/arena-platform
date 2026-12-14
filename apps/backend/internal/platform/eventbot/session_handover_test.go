package eventbot

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/go-telegram/bot/models"
	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/http/openapi"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/i18n"
)

func TestHandoverSessionScreen(t *testing.T) {
	b, telegram := newFeedBot(t)
	bundle, err := i18n.NewBundle()
	if err != nil {
		t.Fatal(err)
	}
	b.texts = NewTexts(bundle)
	org, event, session, order, ticket := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	scope := handoverScope{org: org, event: event, session: session}
	dlg := &sessionDialog{
		OrgID: org, EventID: event, Step: sesStepCard,
		Items: []sesItem{{ID: session, Tz: "Europe/Madrid", Raw: openapi.SessionItem{Id: session}}},
	}
	id := &Identity{}
	const (
		query  = "buyer@example.test"
		reason = "Marked by mistake"
	)
	var marked, unmarked atomic.Bool
	var allowed atomic.Bool
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Header.Get("X-Client-Channel") != ClientChannel {
			t.Error("API request lacks the bot client channel")
		}
		switch {
		case r.URL.Path == "/v1/organizations/"+org.String()+"/me":
			var me openapi.OrgMeResponse
			if allowed.Load() {
				me.Permissions = []string{"shop.handover"}
			}
			_ = json.NewEncoder(w).Encode(me)
		case r.URL.Path == "/v1/organizations/"+org.String()+"/sessions/"+session.String()+"/summary":
			_ = json.NewEncoder(w).Encode(openapi.SessionSummary{})
		case r.Method == http.MethodGet && r.URL.Path == scope.path():
			item := openapi.SessionHandoverEntry{
				Source: openapi.SessionHandoverEntrySourceShopOrder, TargetId: order, ProductName: "Poster <A>",
				BuyerName: "Example buyer", BuyerEmail: query, Quantity: 2, HandedOver: marked.Load(),
			}
			items := []openapi.SessionHandoverEntry{item}
			if r.URL.Query().Get("limit") != "5" {
				t.Error("list request must fetch an extra row for pagination")
			}
			switch r.URL.Query().Get("offset") {
			case "0":
				for range handoverPageSize {
					items = append(items, item)
				}
			case "4":
				items = []openapi.SessionHandoverEntry{{Source: openapi.SessionHandoverEntrySourceGoodsTicket, TargetId: ticket, ProductName: "Program", Quantity: 1}}
			default:
				t.Errorf("unexpected list offset: %q", r.URL.RawQuery)
			}
			_ = json.NewEncoder(w).Encode(openapi.SessionHandoverList{Items: items})
		case r.Method == http.MethodPost && r.URL.Path == scope.path()+"/search":
			var body openapi.SessionHandoverSearch
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || deref(body.Query) != query ||
				strings.Contains(r.URL.RawQuery, "buyer") || r.URL.Query().Get("offset") != "0" {
				t.Errorf("search must send the search term in the body and reset the offset")
			}
			_ = json.NewEncoder(w).Encode(openapi.SessionHandoverList{Items: []openapi.SessionHandoverEntry{
				{Source: openapi.SessionHandoverEntrySourceGoodsTicket, TargetId: ticket, ProductName: "Program", Quantity: 1, HandedOver: !unmarked.Load()},
			}})
		case r.Method == http.MethodPut && r.URL.Path == scope.path()+"/shop_order/"+order.String():
			marked.Store(true)
			_ = json.NewEncoder(w).Encode(openapi.SessionHandoverChange{Changed: true})
		case r.Method == http.MethodPost && r.URL.Path == scope.path()+"/goods_ticket/"+ticket.String()+"/unmark":
			var body openapi.SessionHandoverUnmark
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Reason != reason {
				t.Error("unmark request did not send the reason")
			}
			unmarked.Store(true)
			_ = json.NewEncoder(w).Encode(openapi.SessionHandoverChange{Changed: true})
		default:
			t.Errorf("unexpected API request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer srv.Close()
	b.arena = NewArenaClient(srv.URL, "", nil)
	ctx := context.Background()
	const chat = int64(42)
	press := func(action string) {
		b.handoverCallback(ctx, chat, nil, id, "jwt", dlg, action)
	}
	typed := func(text string) {
		b.handoverText(ctx, chat, nil, id, "jwt", dlg, text)
	}
	last := func() feedCall {
		t.Helper()
		calls := telegram.all()
		if len(calls) == 0 {
			t.Fatal("bot sent no message")
		}
		return calls[len(calls)-1]
	}

	from := &models.User{ID: chat}
	b.sesShow(ctx, chat, nil, id, "jwt", from, dlg, "")
	if strings.Contains(last().markup, "ses:h:open") {
		t.Fatal("session card offers pickup without shop.handover")
	}
	allowed.Store(true)
	b.sesShow(ctx, -100, nil, id, "jwt", from, dlg, "")
	if strings.Contains(last().markup, "ses:h:open") {
		t.Fatal("session card offers pickup in a group chat")
	}
	b.sesShow(ctx, chat, nil, id, "jwt", from, dlg, "")
	if !strings.Contains(last().markup, "ses:h:open") {
		t.Fatal("private session card does not offer pickup with shop.handover")
	}
	press("open")
	page := last()
	if !strings.Contains(page.text, "Poster &lt;A&gt; × 2") || !strings.Contains(page.text, query) ||
		!strings.Contains(page.markup, "ses:h:next") || len(dlg.Handover.Targets) != handoverPageSize {
		t.Fatalf("unexpected first page: %s %s", page.text, page.markup)
	}
	firstAction := dlg.Handover.ViewID + ":0"
	press("next")
	if !strings.Contains(last().text, "Program") || strings.Contains(last().markup, "ses:h:next") {
		t.Fatal("pagination did not reach the last page")
	}
	before := requests.Load()
	press(firstAction)
	if requests.Load() != before {
		t.Fatal("an old page button reached the API")
	}
	press("prev")
	press(dlg.Handover.ViewID + ":0")
	if !marked.Load() || !strings.Contains(last().markup, "Remove order mark") {
		t.Fatal("mark did not refresh the order's action")
	}
	press("search")
	typed(query)
	if !strings.Contains(last().text, "Program") {
		t.Fatal("search did not show the result")
	}
	press("help")
	if !strings.Contains(last().text, "Search by name") {
		t.Fatal("help does not explain search")
	}
	press("back")
	press(dlg.Handover.ViewID + ":0")
	if dlg.Step != sesStepHandoverReason {
		t.Fatal("removing a mark must ask for a reason")
	}
	before = requests.Load()
	typed("")
	typed(strings.Repeat("x", handoverReasonLimit+1))
	if unmarked.Load() || requests.Load() != before {
		t.Fatal("invalid reason reached the API")
	}
	typed(reason)
	if !unmarked.Load() || dlg.Step != sesStepHandover || dlg.Handover.Query != query ||
		!strings.Contains(last().markup, "Mark product as collected") {
		t.Fatal("unmark did not return to the search results")
	}
}
