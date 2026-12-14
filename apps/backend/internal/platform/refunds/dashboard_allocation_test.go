package refunds

import "testing"

func TestDashboardAllocation(t *testing.T) {
	p := Payment{Amount: 100, ShopAmount: 20}
	for _, tt := range []struct {
		name                         string
		amount, live, tickets, goods int64
		full                         bool
	}{
		{"goods", 20, 0, 0, 20, false},
		{"next", 20, 20, 20, 0, false},
		{"partial goods balance", 20, 5, 20, 0, false},
		{"both", 100, 0, 80, 20, true},
		{"tickets", 80, 20, 80, 0, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tickets, goods, full := dashboardAllocation(p, tt.amount, tt.live)
			if goods != tt.goods || full != tt.full {
				t.Errorf("goods=%d full=%t", goods, full)
			}
			if tickets != tt.tickets {
				t.Errorf("ticket journal amount=%d want %d", tickets, tt.tickets)
			}
		})
	}
}
