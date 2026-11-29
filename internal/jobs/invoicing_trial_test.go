package jobs

import (
	"strings"
	"testing"
	"time"

	entsql "entgo.io/ent/dialect/sql"
)

// A trial is invoiced only once it is over; a paid period within the lead window (owner 2026-11-29).
func TestInvoiceDueWaitsForTheTrialToEnd(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	window := now.AddDate(0, 0, InvoiceLeadDays)
	sel := entsql.Select("*").From(entsql.Table("tenant_subscriptions"))
	invoiceDue(now, window)(sel)
	query, args := sel.Query()
	if !strings.Contains(query, "status") || !strings.Contains(query, "OR") {
		t.Fatalf("query: %s", query)
	}
	var sawNow, sawWindow bool
	for _, a := range args {
		switch a {
		case now:
			sawNow = true
		case window:
			sawWindow = true
		case "TRIAL", "ACTIVE":
		}
	}
	if !sawNow || !sawWindow {
		t.Fatalf("a trial must be compared with now and a paid period with the lead window: %v", args)
	}
}
