package reportdelivery

import (
	"strings"
	"testing"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	domainreport "github.com/abhteam/arena_new/apps/backend/internal/domain/reporting"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/reporting"
)

func TestEventReportShowsSeparateSalesLines(t *testing.T) {
	lines := []gen.EventReportLineRow{
		{Category: domainreport.CategorySales, Quantity: 3, GrossAmount: 4500, NetAmount: 4200, Currency: "EUR"},
		{Category: reporting.CategoryShopSales, Quantity: 2, GrossAmount: 1800, NetAmount: 1400, Currency: "EUR"},
	}
	report := gen.EventReportRow{}
	recipient := gen.ReportRecipientRow{}
	for _, body := range []string{
		renderReportEmailHTML(report, lines, recipient),
		renderReportEmailText(report, lines, recipient),
	} {
		for _, label := range []string{"Tickets", "Shop products", "45.00", "14.00"} {
			if !strings.Contains(body, label) {
				t.Errorf("missing %q in report e-mail", label)
			}
		}
	}
	if lineLabel("ru", domainreport.CategorySales) != "Билеты" || lineLabel("ru", reporting.CategoryShopSales) != "Товары магазина" {
		t.Fatal("unexpected Russian sales labels")
	}
}
