package agreements

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/kelseyhightower/envconfig"

	"github.com/Bengo-Hub/reports"

	"github.com/bengobox/subscription-service/internal/config"
	"github.com/bengobox/subscription-service/internal/modules/subscriptions"
)

// TestExamplePDF writes the agreement of a made-up company, once as a draft and once accepted, into
// AGREEMENT_EXAMPLE_DIR, so that people can look at the pages. The branch check keeps both files as
// the artifact "agreement-example".
func TestExamplePDF(t *testing.T) {
	dir := os.Getenv("AGREEMENT_EXAMPLE_DIR")
	if dir == "" {
		t.Skip("AGREEMENT_EXAMPLE_DIR is not set")
	}
	var provider config.ProviderConfig
	if err := envconfig.Process("", &provider); err != nil {
		t.Fatal(err)
	}
	logo, err := fetchLogo(t.Context(), provider.LogoURL)
	if err != nil {
		t.Logf("the example has no logo: %v", err)
	}

	doc := Document{
		Format: documentFormat, TermsVersion: subscriptions.DefaultTermsVersion, Terms: subscriptions.DefaultTerms,
		Provider: Provider(provider).party(),
		Customer: Party{Name: "Example Restaurant Ltd", Lines: []string{"Account: example-restaurant"}},
		Plan: []Row{
			{"Plan", "Hospitality Enterprise"},
			{"About the plan", "Everything for a restaurant or hotel group with several branches."},
			{"Price", "KES 8,500.00 a month"}, {"Billing", "Every month, in advance"},
			{"Subscription started", "15 October 2026"}, {"Current period", "15 December 2026 to 15 January 2027"},
			{"Next renewal", "15 January 2027"},
		},
		Charges: []Charge{
			{"Hospitality Enterprise", "KES 8,500.00", "Every month"},
			{"Library Starter add-on", "KES 1,500.00", "Every month"},
			{"Total of each renewal invoice", "KES 10,000.00", "Every month"},
			{"Set-up fee", "KES 15,000.00", "Once, on the first invoice"},
		},
		Notes: []string{"Prices do not include VAT. VAT is added where the law requires it, and the invoice shows it."},
		Included: []Group{
			{Name: "Point of Sale", Items: []string{"Table service", "Kitchen display screens", "Split bills", "Offline sales",
				"Cashier shifts and floats", "Refunds and voids with approval", "Loyalty points"}},
			{Name: "Inventory", Items: []string{"Recipes and food cost", "Purchase orders", "Stock takes", "Transfers between branches"}},
			{Name: "ERP", Items: []string{"Staff records", "Payroll with PAYE, NSSF and SHIF", "Leave", "Attendance", "Procurement"}},
		},
		Limits: []Row{
			{"Branches", "10"}, {"Employees", "20"}, {"Orders", "2,000 per month"}, {"No limit", "Users, Products"},
			{"Extra use: Rider", "KES 250 per rider per month"},
		},
	}
	at := time.Date(2026, 12, 30, 9, 5, 7, 0, time.UTC)
	accepted := &Acceptance{
		Name: "Amina Otieno", Title: "Director", Email: "amina@example.test", Statement: Statement(doc), At: at,
		IP: "192.0.2.7", UserAgent: "Mozilla/5.0 (Windows NT 10.0; Win64; x64) Chrome/143.0",
		SHA256: "3f1c0e7b5a0c4f2d9b8e6a71c2d3e4f5061728394a5b6c7d8e9f0a1b2c3d4e5f",
	}
	for name, a := range map[string]*Acceptance{"plan-agreement-draft.pdf": nil, "plan-agreement-accepted.pdf": accepted} {
		pdf, _, err := reports.Generate(report(doc, a, provider.BrandColor, logo, at), reports.FormatPDF)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), pdf, 0o644); err != nil {
			t.Fatal(err)
		}
	}
}
