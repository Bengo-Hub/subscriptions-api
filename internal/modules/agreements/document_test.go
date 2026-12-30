package agreements

import (
	"bytes"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Bengo-Hub/reports"
	"github.com/google/uuid"

	"github.com/bengobox/subscription-service/internal/ent"
	"github.com/bengobox/subscription-service/internal/modules/subscriptions"
)

func TestDescribeWordsFeaturesAndLimits(t *testing.T) {
	defs := []*ent.FeatureDefinition{
		{FeatureCode: "payroll", Label: "Payroll", ServiceTag: "erp"},
		{FeatureCode: "leave", Label: "Leave", ServiceTag: "erp"},
		{FeatureCode: "max_employees", Label: "Employees", ServiceTag: "erp"},
		{FeatureCode: "max_storage", Label: "Storage", ServiceTag: "platform", Unit: "MB"},
		{FeatureCode: "max_users", Label: "Users", ServiceTag: "platform"},
		{FeatureCode: "max_messages", Label: "Messages", ServiceTag: "platform", Unit: "/ day"},
		{FeatureCode: "overage_rider", Label: "Rider Overage", ServiceTag: "logistics", Unit: "KES / rider / month"},
		{FeatureCode: "audit_log", Label: "Audit log", ServiceTag: "platform"},
		{FeatureCode: "not_in_plan", Label: "Not in the plan", ServiceTag: "erp"},
	}
	groups, limits := describe(defs,
		[]string{"payroll", "leave", "audit_log", "brand_new_thing"},
		map[string]int{"max_employees": 20, "max_storage": 51200, "max_users": -1, "max_messages": 1300, "overage_rider": 250, "max_new_limit": 4},
		map[string]string{"erp": "ERP"})

	wantGroups := []Group{
		{Name: "ERP", Items: []string{"Payroll", "Leave"}},
		{Name: "In every app", Items: []string{"Audit log"}},
		{Name: "Other", Items: []string{"Brand new thing"}},
	}
	if !reflect.DeepEqual(groups, wantGroups) {
		t.Fatalf("groups %+v", groups)
	}
	wantLimits := []Row{
		{"Employees", "20"}, {"Storage", "50 GB"}, {"Messages", "1,300 per day"}, {"Max new limit", "4"},
		{"No limit", "Users"}, {"Extra use: Rider", "KES 250 per rider per month"},
	}
	if !reflect.DeepEqual(limits, wantLimits) {
		t.Fatalf("limits %+v", limits)
	}
}

func TestAcceptInputCheck(t *testing.T) {
	good := AcceptInput{Name: "  Amina   Otieno ", Title: "Director", Authorised: true, UserID: uuid.New(), Email: "amina@example.test"}
	in := good
	if err := in.check(); err != nil || in.Name != "Amina Otieno" {
		t.Fatalf("%q %v", in.Name, err)
	}
	for what, change := range map[string]func(*AcceptInput){
		"one name":        func(i *AcceptInput) { i.Name = "Amina" },
		"no letters":      func(i *AcceptInput) { i.Name = "1 2" },
		"no title":        func(i *AcceptInput) { i.Title = " " },
		"box not ticked":  func(i *AcceptInput) { i.Authorised = false },
		"no user":         func(i *AcceptInput) { i.UserID = uuid.Nil },
		"no email":        func(i *AcceptInput) { i.Email = "" },
		"email with name": func(i *AcceptInput) { i.Email = "Amina <amina@example.test>" },
	} {
		in := good
		change(&in)
		if err := in.check(); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v", what, err)
		}
	}
	in = good
	in.UserAgent = strings.Repeat("é", 900)
	if err := in.check(); err != nil || len([]rune(in.UserAgent)) != 500 {
		t.Fatalf("browser text not cut: %d %v", len([]rune(in.UserAgent)), err)
	}
}

func TestFileName(t *testing.T) {
	at := time.Date(2026, 12, 30, 22, 0, 0, 0, time.UTC) // already the next day in Kenya
	for company, want := range map[string]string{
		"Acme & Sons Ltd.": "plan-agreement-acme-sons-ltd-2026-12-31.pdf",
		"":                 "plan-agreement-customer-2026-12-31.pdf",
		"../\"x\"\r\n":     "plan-agreement-x-2026-12-31.pdf",
	} {
		if got := FileName(company, at); got != want {
			t.Errorf("%q: %s", company, got)
		}
	}
}

func sampleDocument() Document {
	return Document{
		Format: documentFormat, TermsVersion: subscriptions.DefaultTermsVersion, Terms: subscriptions.DefaultTerms,
		Provider: Party{Name: "Provider Ltd", Lines: []string{"Nairobi"}}, Customer: Party{Name: "Acme Duka", Lines: []string{"Account: acme"}},
		PlanID: uuid.New(), PlanCode: "P", PlanName: "Plan", Price: 2500, Currency: "KES", BillingCycle: "MONTHLY",
		Plan:     []Row{{"Plan", "Plan"}, {"Price", "KES 2,500.00 a month"}},
		Charges:  []Charge{{"Plan", "KES 2,500.00", "Every month"}},
		Notes:    []string{"Prices do not include VAT."},
		Included: []Group{{Name: "ERP", Items: []string{strings.Repeat("A long feature name, ", 60) + "last feature"}}},
		Limits:   []Row{{"Employees", "20"}},
	}
}

// The PDF has every part of the document, all sixteen clauses of the terms and, once accepted, the
// details of the acceptance.
func TestReportHasEverything(t *testing.T) {
	doc := sampleDocument()
	text := func(r *reports.Report) string {
		var b strings.Builder
		for _, s := range r.Sections {
			b.WriteString(s.Title + "\n")
			for _, bl := range s.Blocks {
				for _, run := range bl.Runs {
					b.WriteString(run.Text)
				}
				b.WriteString("\n")
			}
			b.WriteString(strings.Join(s.Paragraphs, "\n") + "\n")
			for _, row := range s.Rows {
				for _, c := range row {
					b.WriteString(c.Text + "\n")
				}
			}
		}
		return b.String()
	}
	at := time.Date(2026, 12, 30, 9, 5, 7, 0, time.UTC)
	a := Acceptance{Name: "Amina Otieno", Title: "Director", Email: "amina@example.test", Statement: Statement(doc),
		At: at, IP: "192.0.2.7", UserAgent: "Browser 1", SHA256: "abc123"}

	draft := text(report(doc, nil, "#9100B0", nil, at))
	if !strings.Contains(draft, "not accepted yet") || strings.Contains(draft, "Amina") {
		t.Fatal("a draft must say that nobody accepted it")
	}
	done := text(report(doc, &a, "#9100B0", nil, at))
	for _, want := range []string{"Acme Duka", "KES 2,500.00", "last feature", "Employees: 20", "1. The service", "16. General", "the rest stays valid.",
		"Accepted by: Amina Otieno", "Job title: Director", "30 December 2026, 12:05:07 (East Africa Time)", "192.0.2.7", "Browser 1", "abc123", a.Statement} {
		if !strings.Contains(done, want) {
			t.Errorf("the accepted agreement does not say %q", want)
		}
	}

	pdf, _, err := reports.Generate(report(doc, &a, "#9100B0", nil, at), reports.FormatPDF)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(pdf, []byte("%PDF-")) || bytes.Count(pdf, []byte("/Type /Page\n")) < 3 {
		t.Fatalf("PDF of %d bytes with %d pages", len(pdf), bytes.Count(pdf, []byte("/Type /Page\n")))
	}
	if len(pdf) > maxAttachment {
		t.Fatalf("the PDF of the default terms is %d bytes, too large to attach", len(pdf))
	}
}

func TestTermsBlocksReadEveryClause(t *testing.T) {
	headings, paragraphs := 0, 0
	for _, b := range termsBlocks(subscriptions.DefaultTerms) {
		if b.Kind == reports.BlockHeading {
			headings++
		} else {
			paragraphs++
		}
		if strings.HasPrefix(b.Runs[0].Text, "#") {
			t.Errorf("a mark is left in %q", b.Runs[0].Text)
		}
	}
	if headings != 17 || paragraphs < 40 {
		t.Fatalf("%d headings and %d paragraphs", headings, paragraphs)
	}
}
