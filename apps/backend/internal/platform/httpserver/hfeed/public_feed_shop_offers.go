package hfeed

// public_feed_shop_offers.go — the event detail's shop_offers block (spec 71
// section 5): the organizer's shop products a buyer may add to the ticket
// cart. The block is null unless the step is available (storefront open,
// shop module connected, a channel that is not merchant of record, the
// shop's currency the event's); an item lists the sessions it can still be
// ordered for (on sale now and before the offer's cutoff), and never tells a
// buyer more than shop.FeedAvailableCap of a variant. Read on the feed's
// pool, nothing is locked.

import (
	"context"
	"log/slog"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/shop"
)

// feedShopImageWidth is the width the feed asks a product picture in.
const feedShopImageWidth = 640

type publicShopOfferVariant struct {
	ID         string `json:"id"`
	Title      string `json:"title"`
	PriceMinor int64  `json:"price_minor"`
	Available  int    `json:"available"`
}

type publicShopOfferSession struct {
	SessionID  string `json:"session_id"`
	OrderUntil string `json:"order_until"`
}

type publicShopOfferItem struct {
	ProductID   string                   `json:"product_id"`
	Title       string                   `json:"title"`
	Description string                   `json:"description"`
	ImageURL    *string                  `json:"image_url"`
	MaxPerOrder int32                    `json:"max_per_order"`
	Variants    []publicShopOfferVariant `json:"variants"`
	Sessions    []publicShopOfferSession `json:"sessions"`
}

type publicShopOffers struct {
	AgeGateMinAge *int32                `json:"age_gate_min_age"`
	Currency      string                `json:"currency"`
	Items         []publicShopOfferItem `json:"items"`
}

// feedShopSession is a session of the event as the block needs it.
type feedShopSession struct {
	ID      uuid.UUID
	StartAt time.Time
	// OnSale: a buyer can take a ticket of it right now on this feed.
	OnSale bool
}

// buildPublicShopOffers turns the shop's offers into the block; nil when no
// item has a variant in stock and a session it can still be ordered for.
func buildPublicShopOffers(block shop.FeedOffersBlock, sessions []feedShopSession, now time.Time, imageURL func(uuid.UUID) string) *publicShopOffers {
	out := &publicShopOffers{AgeGateMinAge: block.AgeGateMinAge, Currency: block.Currency, Items: []publicShopOfferItem{}}
	for _, o := range block.Offers {
		item := publicShopOfferItem{
			ProductID: o.ProductID.String(), Title: o.Product.Title, Description: shop.PlainSummary(o.Product),
			MaxPerOrder: o.MaxPerOrder, Variants: []publicShopOfferVariant{}, Sessions: []publicShopOfferSession{},
		}
		for _, v := range o.Variants {
			a := shop.FeedAvailable(v)
			if a <= 0 {
				continue
			}
			price := shop.PriceAt(v, block.Pricing.Sales, block.Pricing.ServerNow)
			item.Variants = append(item.Variants, publicShopOfferVariant{ID: v.ID.String(), Title: v.Title, PriceMinor: price.PriceMinor, Available: a})
		}
		for _, s := range sessions {
			until := shop.OfferOrderUntil(s.StartAt, o.CutoffMinutes)
			if !s.OnSale || !now.Before(until) {
				continue
			}
			item.Sessions = append(item.Sessions, publicShopOfferSession{SessionID: s.ID.String(), OrderUntil: until.UTC().Format(time.RFC3339)})
		}
		if len(item.Variants) == 0 || len(item.Sessions) == 0 {
			continue
		}
		if len(o.Images) > 0 && imageURL != nil {
			if u := imageURL(o.Images[0].MediaID); u != "" {
				item.ImageURL = &u
			}
		}
		out.Items = append(out.Items, item)
	}
	if len(out.Items) == 0 {
		return nil
	}
	return out
}

// withWidth asks the media route for a resized copy (?w=); the signature does
// not cover w. A URL that is not the media route (an external presigned
// address) is left as it is.
func withWidth(raw string, width int) string {
	if !strings.Contains(raw, "/v1/media-files/") {
		return raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	q := u.Query()
	q.Set("w", strconv.Itoa(width))
	u.RawQuery = q.Encode()
	return u.String()
}

// loadPublicShopOffers reads the block of an event on a feed's channel. A
// failure is logged and leaves the block out: the tickets still sell.
func (h *Handler) loadPublicShopOffers(ctx context.Context, orgID, eventID, channelID uuid.UUID, sessions []feedShopSession, now time.Time) *publicShopOffers {
	if h.publicFeedQueries == nil || channelID == uuid.Nil {
		return nil
	}
	block, ok, err := shop.FeedOffers(ctx, h.publicFeedQueries, orgID, eventID, channelID, now)
	if err != nil {
		h.logger.Error("public_feed: shop offers failed",
			slog.String("event_id", eventID.String()),
			slog.String("error", err.Error()),
		)
		return nil
	}
	if !ok {
		return nil
	}
	return buildPublicShopOffers(block, sessions, now, func(id uuid.UUID) string {
		return withWidth(h.mediaFileURL(ctx, id), feedShopImageWidth)
	})
}
