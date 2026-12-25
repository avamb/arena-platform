package salesnotify

// source.go - the "Source:" line of a sale message: where the purchase came
// from, out of orders.sales_link_id and orders.attribution, and the best-effort
// lookup of the Meta campaign and ad names behind the ids.

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/attribution"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/metaconnect"
)

const (
	// metaFirstTouchWindow: how old the first touch may be to speak for a
	// purchase whose last touch is a bare fbclid.
	metaFirstTouchWindow = 90 * 24 * time.Hour
	// adNameTimeout bounds the whole name lookup of one message.
	adNameTimeout = 3 * time.Second
	// adNameRefreshEvery: Meta is asked at most this often per organization,
	// so an id it does not know cannot cost a call on every sale.
	adNameRefreshEvery = time.Minute
)

// AdNameRefresher reads the campaign and ad names of an organization from Meta
// and stores them (metaconnect.CampaignNameRefresher).
type AdNameRefresher interface {
	Refresh(ctx context.Context, orgID uuid.UUID) error
	RefreshAds(ctx context.Context, orgID uuid.UUID) error
}

// adNames is the Dispatcher's lookup state.
type adNames struct {
	refresher AdNameRefresher
	mu        sync.Mutex
	asked     map[string]time.Time
}

// WithAdNames lets the leg ask Meta for a campaign or ad name it has not
// stored. Without it only the stored names are shown.
func (d *Dispatcher) WithAdNames(r AdNameRefresher) *Dispatcher {
	if d != nil {
		d.names.refresher = r
	}
	return d
}

// saleTouch is the touch of an order as the message describes it.
type saleTouch struct {
	source, campaign, campaignID, adID string
}

// touchOf picks the touch that speaks for the order: the last one, except that
// a bare fbclid (a Meta link without any label) yields to a first touch that
// named a Meta campaign within metaFirstTouchWindow.
func touchOf(a attribution.Attribution) saleTouch {
	t := saleTouch{source: a.UTMSource, campaign: a.UTMCampaign, campaignID: a.CampaignID, adID: a.AdID}
	bare := a.UTMMedium == "fbclid" && a.UTMCampaign == "" && a.CampaignID == "" && a.AdID == ""
	f := a.First
	if !bare || f == nil || !metaconnect.IsMetaSource(f.UTMSource) || f.UTMCampaign == "" ||
		f.LandedAt.IsZero() || a.LandedAt.IsZero() || a.LandedAt.Sub(f.LandedAt) > metaFirstTouchWindow {
		return t
	}
	return saleTouch{source: f.UTMSource, campaign: f.UTMCampaign}
}

// metaCampaignID is the campaign id of a Meta touch: campaign_id, else an
// all-digit utm_campaign.
func (t saleTouch) metaCampaignID() string {
	if isDigits(t.campaignID) {
		return t.campaignID
	}
	if isDigits(t.campaign) {
		return t.campaign
	}
	return ""
}

func (t saleTouch) isAd() bool {
	return metaconnect.IsMetaSource(t.source) && (t.metaCampaignID() != "" || t.campaignID != "" || t.adID != "")
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

func metaPlatform(source string) string {
	switch strings.ToLower(strings.TrimSpace(source)) {
	case "instagram", "ig", "instagram_ads":
		return "Instagram"
	case "msg":
		return "Messenger"
	case "an":
		return "Audience Network"
	case "meta":
		return "Meta"
	default:
		return "Facebook"
	}
}

// sourceText is the plain (not yet escaped) text after "Source: ". A sales
// link takes precedence over the labels, as in the session summary.
func sourceText(s Sale) string {
	if s.HasSalesLink {
		if s.SalesLink == "" {
			return "sales link"
		}
		return "sales link «" + s.SalesLink + "»"
	}
	t := touchOf(s.Attribution)
	switch {
	case t.isAd():
		out := metaPlatform(t.source) + " ad"
		campaignID := t.metaCampaignID()
		if campaignID == "" {
			campaignID = t.campaignID
		}
		switch {
		case s.AdNames[campaignID] != "":
			out += " · campaign «" + s.AdNames[campaignID] + "»"
		case t.campaign != "" && !isDigits(t.campaign):
			out += " · campaign «" + t.campaign + "»"
		case campaignID != "":
			out += " · campaign " + campaignID
		}
		switch {
		case s.AdNames[t.adID] != "":
			out += " · ad «" + s.AdNames[t.adID] + "»"
		case t.adID != "":
			out += " · ad " + t.adID
		}
		return out
	case metaconnect.IsMetaSource(t.source) && t.campaign == "":
		return metaPlatform(t.source) + ", no ad labels"
	case metaconnect.IsMetaSource(t.source):
		return metaPlatform(t.source) + " / " + t.campaign
	case t.source != "" && t.campaign != "":
		return t.source + " / " + t.campaign
	case t.source != "":
		return t.source
	case t.campaign != "":
		return "campaign " + t.campaign
	default:
		return "direct or unknown"
	}
}

// nameAds fills sale.AdNames for a Meta ad: the stored names first, then one
// bounded read from Meta for what is missing. Every failure is logged and
// leaves the ids in the message.
func (d *Dispatcher) nameAds(ctx context.Context, sale *Sale) {
	if sale.HasSalesLink {
		return
	}
	t := touchOf(sale.Attribution)
	if !t.isAd() {
		return
	}
	campaignID, adID := t.metaCampaignID(), ""
	if isDigits(t.adID) {
		adID = t.adID
	}
	var ids []string
	for _, id := range []string{campaignID, adID} {
		if id != "" {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return
	}
	lctx, cancel := context.WithTimeout(ctx, adNameTimeout)
	defer cancel()
	names, err := d.store.MetaNames(lctx, sale.OrgID, ids)
	if err != nil {
		d.logger.Warn("sales.notify: campaign names lookup", "org_id", sale.OrgID, "error", err.Error())
		return
	}
	sale.AdNames = names

	orgID, err := uuid.Parse(sale.OrgID)
	if err != nil || d.names.refresher == nil {
		return
	}
	asked := false
	if campaignID != "" && names[campaignID] == "" && d.names.takeSlot(sale.OrgID+"/campaigns") {
		asked = true
		if err := d.names.refresher.Refresh(lctx, orgID); err != nil {
			d.logger.Warn("sales.notify: campaign names not refreshed", "org_id", sale.OrgID, "error", err.Error())
		}
	}
	if adID != "" && names[adID] == "" && d.names.takeSlot(sale.OrgID+"/ads") {
		asked = true
		if err := d.names.refresher.RefreshAds(lctx, orgID); err != nil {
			d.logger.Warn("sales.notify: ad names not refreshed", "org_id", sale.OrgID, "error", err.Error())
		}
	}
	if !asked {
		return
	}
	// A fresh deadline: the campaign names may have arrived even when the ad
	// read used up the first one.
	rctx, rcancel := context.WithTimeout(ctx, adNameTimeout)
	defer rcancel()
	if fresh, err := d.store.MetaNames(rctx, sale.OrgID, ids); err == nil {
		sale.AdNames = fresh
	}
}

func (n *adNames) takeSlot(key string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	now := time.Now()
	if last, ok := n.asked[key]; ok && now.Sub(last) < adNameRefreshEvery {
		return false
	}
	if n.asked == nil {
		n.asked = map[string]time.Time{}
	}
	n.asked[key] = now
	return true
}
