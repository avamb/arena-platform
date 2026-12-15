package hfeed

import (
	"github.com/abhteam/arena_new/apps/backend/internal/platform/mytickets"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/shop"
)

type myTicketsGoodsItem struct {
	Title string `json:"title"`
	Qty   int32  `json:"qty"`
	Total int64  `json:"total"`
}

type myTicketsGoodsResponse struct {
	// Status is paid, ready, collected, partially_refunded, refunded,
	// cancelled or review.
	Status         string               `json:"status"`
	Total          int64                `json:"total"`
	Currency       string               `json:"currency"`
	PickupLocation string               `json:"pickup_location,omitempty"`
	Items          []myTicketsGoodsItem `json:"items"`
}

// goodsStatus is what the buyer is told about goods collected at the session.
func goodsStatus(status, step string) string {
	switch status {
	case "refunded", "partially_refunded", "cancelled":
		return status
	case "manual_review":
		return "review"
	}
	switch step {
	case shop.StepDelivered:
		return "collected"
	case shop.StepHandedOver:
		return "ready"
	}
	if status == "shipped" {
		return "ready"
	}
	return "paid"
}

func myTicketsGoods(orders []mytickets.GoodsOrder) []myTicketsGoodsResponse {
	out := make([]myTicketsGoodsResponse, 0, len(orders))
	for _, g := range orders {
		items := make([]myTicketsGoodsItem, 0, len(g.Items))
		for _, it := range g.Items {
			items = append(items, myTicketsGoodsItem{Title: shop.ItemLabel(it), Qty: it.Qty, Total: it.TotalMinor})
		}
		out = append(out, myTicketsGoodsResponse{
			Status: goodsStatus(g.Status, g.Step), Total: g.Total, Currency: g.Currency,
			PickupLocation: g.PickupLocation, Items: items,
		})
	}
	return out
}
