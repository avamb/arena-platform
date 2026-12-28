package conversions

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/bil24compat/money"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/config"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/metaconnect"
)

// Production endpoints. Tests point the senders at a stub server. The Graph
// version is not part of MetaBaseURL: it comes from META_GRAPH_VERSION
// (MetaSender.Version, DefaultMetaGraphVersion when empty).
const (
	MetaBaseURL = metaconnect.DefaultGraphBaseURL
	GA4BaseURL  = "https://www.google-analytics.com"
)

// DefaultMetaGraphVersion is the Graph version of a MetaSender without one
// (the config default of META_GRAPH_VERSION).
const DefaultMetaGraphVersion = config.DefaultMetaGraphVersion

// PartnerAgent is the platform name Meta asks a partner to send with every
// Conversions API request (spec 66 section 4.4).
const PartnerAgent = "arenasoldout"

// Purchase is what a sender needs; Email and Phone are filled only when the
// buyer's tracking consent is true.
type Purchase struct {
	OrderID     string // event_id for Meta, dedup with a browser event (ShopEventID for a shop order)
	OrderNumber string // transaction_id for GA4 (orders.system_id, shop_orders.number)
	Value       float64
	Currency    string
	EventTime   time.Time
	IsTest      bool

	Context BuyerContext
	Email   string
	Phone   string
	// Name is the buyer's full name (orders.buyer_name); Meta gets the hashed
	// first and last parts as fn and ln.
	Name string

	// Items lists sessions first, then any products bought with them.
	Items []PurchaseItem
}

// PurchaseItem is a session or product. Price is a major-unit unit price.
// The JSON tags are the stored form inside a SiteEvent payload.
type PurchaseItem struct {
	ProductID    string    `json:"product_id,omitempty"`
	ProductTitle string    `json:"product_title,omitempty"`
	SessionID    string    `json:"session_id"`
	EventID      string    `json:"event_id,omitempty"`
	EventName    string    `json:"event_name,omitempty"`
	StartAt      time.Time `json:"start_at"` // zero when unknown
	// SessionDate is the YYYY-MM-DD of StartAt in the venue's time zone (UTC
	// fallback); Meta custom_data and GA4 params carry it as session_date.
	SessionDate string  `json:"session_date,omitempty"`
	Venue       string  `json:"venue,omitempty"`
	City        string  `json:"city,omitempty"`
	Country     string  `json:"country,omitempty"`
	Quantity    int     `json:"quantity"`
	Price       float64 `json:"price"`
}

func (it PurchaseItem) contentID() string {
	if it.ProductID != "" {
		return it.ProductID
	}
	return it.SessionID
}

// purchaseItems keeps all lines under the ticket order's purchase ID.
func purchaseItems(od OrderData) []PurchaseItem {
	var out []PurchaseItem
	for _, s := range od.Sessions {
		if s.SessionID == "" {
			continue
		}
		out = append(out, PurchaseItem{
			SessionID: s.SessionID, EventID: s.EventID, EventName: s.EventName, StartAt: s.StartAt,
			SessionDate: s.SessionDate, Venue: s.Venue, City: s.City, Country: s.Country, Quantity: s.Quantity,
			Price: money.MajorScale(s.UnitPrice, money.ScaleFor(od.Currency)),
		})
	}
	for _, line := range od.Products {
		out = append(out, PurchaseItem{
			ProductID: line.ID, ProductTitle: line.Title, Quantity: line.Quantity,
			Price: money.MajorScale(line.UnitPrice, money.ScaleFor(od.Currency)),
		})
	}
	return out
}

// contentName is "<event name> — <city>" without a date (the date travels as
// session_date, spec 68 §3.5); the city is left out when unknown, and it is
// empty without an event name.
func (it PurchaseItem) contentName() string {
	if it.ProductID != "" {
		return it.ProductTitle
	}
	if it.EventName == "" {
		return ""
	}
	if it.City != "" {
		return it.EventName + " — " + it.City
	}
	return it.EventName
}

// addSessionDate puts the first item's session_date into m (Meta custom_data
// or GA4 params) when it is known.
func addSessionDate(m map[string]any, items []PurchaseItem) {
	if len(items) > 0 && items[0].SessionDate != "" {
		m["session_date"] = items[0].SessionDate
	}
}

// addMetaItems adds the what/where/when of the purchase to Meta custom_data.
func addMetaItems(custom map[string]any, items []PurchaseItem) {
	if len(items) == 0 {
		return
	}
	ids := make([]string, 0, len(items))
	contents := make([]map[string]any, 0, len(items))
	num := 0
	for _, it := range items {
		ids = append(ids, it.contentID())
		contents = append(contents, map[string]any{"id": it.contentID(), "quantity": it.Quantity, "item_price": it.Price})
		num += it.Quantity
	}
	first := items[0]
	custom["content_ids"] = ids
	custom["content_type"] = "product"
	custom["contents"] = contents
	custom["num_items"] = num
	if n := first.contentName(); n != "" {
		custom["content_name"] = n
	}
	addSessionDate(custom, items)
	for k, v := range map[string]string{
		"event_id": first.EventID, "event_name": first.EventName, "city": first.City,
		"country": first.Country, "venue": first.Venue,
	} {
		if v != "" {
			custom[k] = v
		}
	}
}

// ga4Items is the purchase items array.
func ga4Items(items []PurchaseItem) []any {
	out := make([]any, 0, len(items))
	for _, it := range items {
		m := map[string]any{"item_id": it.contentID(), "quantity": it.Quantity, "price": it.Price}
		if n := it.contentName(); n != "" {
			m["item_name"] = n
		}
		if it.City != "" {
			m["item_category"] = it.City
		}
		out = append(out, m)
	}
	return out
}

// SendError says whether a retry can help.
type SendError struct {
	Msg       string
	Permanent bool
	// Graph holds the codes of a Meta error answer (nil otherwise). It never
	// carries Meta's message text.
	Graph *metaconnect.GraphError
}

func (e *SendError) Error() string { return e.Msg }

// Unwrap lets metaconnect.IsTokenInvalid and IsPermissionError see the codes.
func (e *SendError) Unwrap() error {
	if e.Graph == nil {
		return nil
	}
	return e.Graph
}

// IsPermanent reports a failure no retry fixes (a 4xx other than 408/429).
func IsPermanent(err error) bool {
	var se *SendError
	return errors.As(err, &se) && se.Permanent
}

func httpClient() *http.Client { return &http.Client{Timeout: 15 * time.Second} }

// do posts body and classifies the answer. The URL may carry a secret (GA4
// api_secret), so a transport error is reduced to its cause and the response
// body is never included in the message.
func do(ctx context.Context, c *http.Client, u string, body []byte) error {
	return send(ctx, c, u, body, false)
}

// send is do; graph reads a non-2xx answer as a Graph error and keeps only
// its codes (metaconnect.ParseGraphError): the body, Meta's message and the
// token never reach the error text.
func send(ctx context.Context, c *http.Client, u string, body []byte, graph bool) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(body))
	if err != nil {
		return &SendError{Msg: "build request", Permanent: true}
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return &SendError{Msg: "transport: " + err.Error()}
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	if resp.StatusCode/100 == 2 {
		return nil
	}
	perm := resp.StatusCode/100 == 4 && resp.StatusCode != http.StatusTooManyRequests && resp.StatusCode != http.StatusRequestTimeout
	se := &SendError{Msg: "http " + strconv.Itoa(resp.StatusCode), Permanent: perm}
	if graph {
		if ge := metaconnect.ParseGraphError(resp.StatusCode, raw); ge.Code != 0 {
			se.Graph = ge
			se.Msg += " graph_" + strconv.Itoa(ge.Code)
			if ge.Subcode != 0 {
				se.Msg += "/" + strconv.Itoa(ge.Subcode)
			}
		}
	}
	return se
}

// MetaSender posts Purchase to the Conversions API. BaseURL is the Graph host
// (META_GRAPH_BASE_URL, MetaBaseURL when empty) and Version the Graph version
// (META_GRAPH_VERSION, DefaultMetaGraphVersion when empty); both token
// sources, the Meta connection and the manual token, use them.
type MetaSender struct {
	BaseURL string
	Version string
	Client  *http.Client
}

// endpoint is <base>/<version>/<pixel>/events.
func (m MetaSender) endpoint(pixelID string) string {
	base := strings.TrimRight(strings.TrimSpace(m.BaseURL), "/")
	if base == "" {
		base = MetaBaseURL
	}
	version := strings.Trim(strings.TrimSpace(m.Version), "/")
	if version == "" {
		version = DefaultMetaGraphVersion
	}
	return base + "/" + version + "/" + url.PathEscape(pixelID) + "/events"
}

// Send posts one Purchase. The access token travels in the JSON body, never in
// the URL, so no log line or error can carry it. A Graph error answer is
// reduced to its codes (SendError.Graph).
func (m MetaSender) Send(ctx context.Context, pixelID, token, testEventCode string, p Purchase) error {
	c := m.Client
	if c == nil {
		c = httpClient()
	}
	user := map[string]any{}
	if p.Email != "" {
		user["em"] = []string{sha256Hex(strings.ToLower(strings.TrimSpace(p.Email)))}
	}
	if d := digits(p.Phone); d != "" {
		user["ph"] = []string{sha256Hex(d)}
	}
	addHashedName(user, p.Name)
	if p.Context.ClientIP != "" {
		user["client_ip_address"] = p.Context.ClientIP
	}
	if p.Context.UserAgent != "" {
		user["client_user_agent"] = p.Context.UserAgent
	}
	if p.Context.FBP != "" {
		user["fbp"] = p.Context.FBP
	}
	fbc := p.Context.FBC
	if fbc == "" && p.Context.FBCLID != "" {
		fbc = "fb.1." + strconv.FormatInt(p.EventTime.UnixMilli(), 10) + "." + p.Context.FBCLID
	}
	if fbc != "" {
		user["fbc"] = fbc
	}
	custom := map[string]any{
		"currency": strings.ToUpper(p.Currency),
		"value":    p.Value,
		"order_id": p.OrderNumber,
	}
	addMetaItems(custom, p.Items)
	ev := map[string]any{
		"event_name":    "Purchase",
		"event_time":    p.EventTime.Unix(),
		"event_id":      p.OrderID,
		"action_source": "website",
		"user_data":     user,
		"custom_data":   custom,
	}
	if p.Context.PageURL != "" {
		ev["event_source_url"] = p.Context.PageURL
	}
	payload := map[string]any{"data": []any{ev}, "access_token": token, "partner_agent": PartnerAgent}
	if testEventCode != "" {
		payload["test_event_code"] = testEventCode
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return &SendError{Msg: "encode", Permanent: true}
	}
	return send(ctx, c, m.endpoint(pixelID), body, true)
}

// GA4Sender posts purchase to the Measurement Protocol.
type GA4Sender struct {
	BaseURL string
	Client  *http.Client
}

// Send posts one purchase. A test order goes to the validation endpoint
// (/debug/mp/collect), which checks the payload and records nothing.
func (g GA4Sender) Send(ctx context.Context, measurementID, apiSecret string, p Purchase) error {
	base := g.BaseURL
	if base == "" {
		base = GA4BaseURL
	}
	c := g.Client
	if c == nil {
		c = httpClient()
	}
	cid := p.Context.GAClientID
	if cid == "" {
		cid = FallbackClientID(p.OrderNumber, p.EventTime)
	}
	params := map[string]any{
		"transaction_id": p.OrderNumber,
		"value":          p.Value,
		"currency":       strings.ToUpper(p.Currency),
	}
	if len(p.Items) > 0 {
		params["items"] = ga4Items(p.Items)
		addSessionDate(params, p.Items)
	}
	body, err := json.Marshal(map[string]any{
		"client_id": cid,
		"events":    []any{map[string]any{"name": "purchase", "params": params}},
	})
	if err != nil {
		return &SendError{Msg: "encode", Permanent: true}
	}
	path := "/mp/collect"
	if p.IsTest {
		path = "/debug/mp/collect"
	}
	q := url.Values{"measurement_id": {measurementID}, "api_secret": {apiSecret}}
	return do(ctx, c, strings.TrimRight(base, "/")+path+"?"+q.Encode(), body)
}

var metaEventNames = map[string]string{
	KindPageView:         "PageView",
	KindViewContent:      "ViewContent",
	KindInitiateCheckout: "InitiateCheckout",
	KindLead:             "Lead",
	KindSubscribe:        "CompleteRegistration",
	KindAddToCart:        "AddToCart",
	KindTicketsClick:     "TicketsClick",
	KindAddPaymentInfo:   "AddPaymentInfo",
	KindAcceptTerms:      "AcceptTerms",
}

// cartKind reports a kind that carries a widget cart's sessions (items) and
// value like a Purchase does.
func cartKind(kind string) bool {
	switch kind {
	case KindAddToCart, KindInitiateCheckout, KindAddPaymentInfo, KindAcceptTerms:
		return true
	}
	return false
}

var ga4EventNames = map[string]string{
	KindPageView:         "page_view",
	KindViewContent:      "view_item",
	KindInitiateCheckout: "begin_checkout",
	KindLead:             "generate_lead",
	KindSubscribe:        "sign_up",
	KindAddToCart:        "add_to_cart",
	KindTicketsClick:     "tickets_click",
	KindAddPaymentInfo:   "add_payment_info",
	KindAcceptTerms:      "accept_terms",
}

func eventTime(ev SiteEvent) time.Time {
	if ev.Time.IsZero() {
		return time.Now().UTC()
	}
	return ev.Time
}

// SendEvent posts one site event to the Conversions API. A non-empty
// testEventCode makes it a test event.
func (m MetaSender) SendEvent(ctx context.Context, pixelID, token, testEventCode string, ev SiteEvent) error {
	name, ok := metaEventNames[ev.Kind]
	if !ok {
		return &SendError{Msg: "unknown_kind", Permanent: true}
	}
	base := m.BaseURL
	if base == "" {
		base = MetaBaseURL
	}
	c := m.Client
	if c == nil {
		c = httpClient()
	}
	t := eventTime(ev)
	user := map[string]any{}
	if ev.Email != "" {
		user["em"] = []string{sha256Hex(strings.ToLower(strings.TrimSpace(ev.Email)))}
	}
	if d := digits(ev.Phone); d != "" {
		user["ph"] = []string{sha256Hex(d)}
	}
	addHashedName(user, ev.Name)
	if ev.Context.ClientIP != "" {
		user["client_ip_address"] = ev.Context.ClientIP
	}
	if ev.Context.UserAgent != "" {
		user["client_user_agent"] = ev.Context.UserAgent
	}
	if ev.Context.FBP != "" {
		user["fbp"] = ev.Context.FBP
	}
	fbc := ev.Context.FBC
	if fbc == "" && ev.Context.FBCLID != "" {
		fbc = "fb.1." + strconv.FormatInt(t.UnixMilli(), 10) + "." + ev.Context.FBCLID
	}
	if fbc != "" {
		user["fbc"] = fbc
	}
	if ev.VisitorID != "" {
		user["external_id"] = []string{sha256Hex(ev.VisitorID)}
	}
	custom := map[string]any{}
	switch ev.Kind {
	case KindViewContent, KindTicketsClick:
		// An event page or a site names what was viewed or clicked: its own
		// content id and name first, the session items otherwise.
		addMetaItems(custom, ev.Items)
		if ev.ContentID != "" {
			custom["content_ids"] = []string{ev.ContentID}
		}
		if ev.ContentName != "" {
			custom["content_name"] = ev.ContentName
		}
		custom["content_type"] = "product"
	}
	if ev.Kind == KindInitiateCheckout || ev.Kind == KindTicketsClick {
		if ev.Seller != "" {
			custom["seller"] = ev.Seller
		}
		if ev.City != "" {
			custom["city"] = ev.City
		}
		if ev.CheckoutType != "" {
			custom["checkout_type"] = ev.CheckoutType
		}
		if ev.Kind == KindInitiateCheckout && ev.ContentID != "" {
			custom["content_ids"] = []string{ev.ContentID}
		}
	}
	// A widget cart names its sessions like a Purchase does (what, where, when).
	if cartKind(ev.Kind) {
		addMetaItems(custom, ev.Items)
		if ev.SeatsConsidered > 0 {
			custom["seats_considered"] = ev.SeatsConsidered
		}
	}
	if ev.Value != 0 && ev.Currency != "" {
		custom["value"] = ev.Value
		custom["currency"] = strings.ToUpper(ev.Currency)
	}
	e := map[string]any{
		"event_name":    name,
		"event_time":    t.Unix(),
		"event_id":      ev.EventID,
		"action_source": "website",
		"user_data":     user,
	}
	if len(custom) > 0 {
		e["custom_data"] = custom
	}
	if ev.Context.PageURL != "" {
		e["event_source_url"] = ev.Context.PageURL
	}
	payload := map[string]any{"data": []any{e}, "access_token": token}
	if testEventCode != "" {
		payload["test_event_code"] = testEventCode
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return &SendError{Msg: "encode", Permanent: true}
	}
	return do(ctx, c, strings.TrimRight(base, "/")+"/"+url.PathEscape(pixelID)+"/events", body)
}

// SendEvent posts one site event to the Measurement Protocol. The GA client id
// is required: without it the event is a permanent failure ("no_client_id").
func (g GA4Sender) SendEvent(ctx context.Context, measurementID, apiSecret string, ev SiteEvent) error {
	name, ok := ga4EventNames[ev.Kind]
	if !ok {
		return &SendError{Msg: "unknown_kind", Permanent: true}
	}
	if ev.Context.GAClientID == "" {
		return &SendError{Msg: "no_client_id", Permanent: true}
	}
	base := g.BaseURL
	if base == "" {
		base = GA4BaseURL
	}
	c := g.Client
	if c == nil {
		c = httpClient()
	}
	params := map[string]any{"engagement_time_msec": 1}
	if n, err := strconv.ParseInt(ev.GASessionID, 10, 64); err == nil {
		params["session_id"] = n
	}
	if ev.Context.PageURL != "" && ev.Kind == KindPageView {
		params["page_location"] = ev.Context.PageURL
	}
	switch ev.Kind {
	case KindViewContent, KindInitiateCheckout, KindTicketsClick:
		if ev.ContentID != "" || ev.ContentName != "" {
			params["items"] = []any{map[string]any{"item_id": ev.ContentID, "item_name": ev.ContentName}}
		}
	}
	itemKind := cartKind(ev.Kind) ||
		((ev.Kind == KindViewContent || ev.Kind == KindTicketsClick) && ev.ContentID == "" && ev.ContentName == "")
	if itemKind && len(ev.Items) > 0 {
		params["items"] = ga4Items(ev.Items)
	}
	if len(ev.Items) > 0 && (cartKind(ev.Kind) || ev.Kind == KindViewContent || ev.Kind == KindTicketsClick) {
		addSessionDate(params, ev.Items)
	}
	if ev.Kind == KindInitiateCheckout || ev.Kind == KindTicketsClick {
		if ev.Seller != "" {
			params["affiliation"] = ev.Seller
		}
		if ev.CheckoutType != "" {
			params["checkout_type"] = ev.CheckoutType
		}
	}
	if ev.Value != 0 && ev.Currency != "" {
		params["value"] = ev.Value
		params["currency"] = strings.ToUpper(ev.Currency)
	}
	body, err := json.Marshal(map[string]any{
		"client_id": ev.Context.GAClientID,
		"events":    []any{map[string]any{"name": name, "params": params}},
	})
	if err != nil {
		return &SendError{Msg: "encode", Permanent: true}
	}
	q := url.Values{"measurement_id": {measurementID}, "api_secret": {apiSecret}}
	return do(ctx, c, strings.TrimRight(base, "/")+"/mp/collect?"+q.Encode(), body)
}

// FallbackClientID is the GA client id of a purchase whose browser sent none:
// stable per order, shaped like GA's own (<random>.<timestamp>).
func FallbackClientID(orderNumber string, t time.Time) string {
	h := sha256.Sum256([]byte("arena-ga4:" + orderNumber))
	n := uint32(h[0])<<24 | uint32(h[1])<<16 | uint32(h[2])<<8 | uint32(h[3])
	return fmt.Sprintf("%d.%d", n, t.Unix())
}

// addHashedName sets fn and ln from a full name: the first word is the first
// name, the rest after the first space the last name. Both are trimmed,
// lower-cased and hashed; an empty name sets nothing, a one-word name only fn.
func addHashedName(user map[string]any, name string) {
	name = strings.ToLower(strings.TrimSpace(name))
	if name == "" {
		return
	}
	first, last, _ := strings.Cut(name, " ")
	last = strings.TrimSpace(last)
	user["fn"] = []string{sha256Hex(first)}
	if last != "" {
		user["ln"] = []string{sha256Hex(last)}
	}
}

func sha256Hex(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

func digits(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r >= '0' && r <= '9' {
			b.WriteRune(r)
		}
	}
	return b.String()
}
