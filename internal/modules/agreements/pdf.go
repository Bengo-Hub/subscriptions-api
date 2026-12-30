package agreements

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/Bengo-Hub/reports"
)

// Acceptance is who accepted an agreement, when and from where.
type Acceptance struct {
	Name, Title, Email string
	Statement          string
	At                 time.Time
	IP, UserAgent      string
	SHA256             string // of the agreement as shown
}

// PDF renders a draft. It says on every first page that nobody accepted it yet.
func (s *Service) PDF(ctx context.Context, d *Draft) ([]byte, error) {
	return s.render(ctx, d.Document, nil)
}

func (s *Service) render(ctx context.Context, doc Document, a *Acceptance) ([]byte, error) {
	provider, err := s.Provider(ctx)
	if err != nil {
		return nil, err
	}
	out, _, err := reports.Generate(report(doc, a, provider.BrandColor, s.logo(ctx, provider.LogoURL), s.now()), reports.FormatPDF)
	if err != nil {
		return nil, fmt.Errorf("make the agreement PDF: %w", err)
	}
	return out, nil
}

// report lays the agreement out. The texts come from the document alone, so the PDF and the
// dashboard always say the same.
func report(doc Document, a *Acceptance, color string, logo []byte, now time.Time) *reports.Report {
	r := &reports.Report{
		Title: "Plan agreement", Subtitle: "Draft, not accepted yet",
		TenantName: clean(doc.Provider.Name), Address: clean(strings.Join(doc.Provider.Lines, "\n")),
		PrimaryColor: color, LogoPNG: logo, GeneratedAt: now.In(nairobi),
		Meta: [][2]string{{"Terms version", doc.TermsVersion}, {"Status", "Not accepted yet"}},
	}
	if a != nil {
		r.Subtitle, r.GeneratedAt = "Accepted electronically", a.At.In(nairobi)
		r.Meta[1][1] = "Accepted " + reports.Date(a.At.In(nairobi))
	}
	r.Footer = "Plan agreement for " + clean(doc.Customer.Name) + ", terms version " + doc.TermsVersion

	customer := []reports.Block{paragraph(reports.Run{Text: clean(doc.Customer.Name), Bold: true})}
	for _, l := range doc.Customer.Lines {
		customer = append(customer, paragraph(reports.Run{Text: clean(l)}))
	}
	r.Sections = append(r.Sections,
		reports.Section{Kind: reports.SectionRich, Title: "Customer", Blocks: customer},
		table("Your plan", []reports.Column{{Header: "Item", Weight: 1}, {Header: "Details", Weight: 3}}, rows(doc.Plan)),
	)
	if len(doc.Charges) > 0 {
		cells := make([][]string, 0, len(doc.Charges))
		for _, c := range doc.Charges {
			cells = append(cells, []string{c.Item, c.Amount, c.When})
		}
		r.Sections = append(r.Sections, table("What you pay",
			[]reports.Column{{Header: "Charge", Weight: 3}, {Header: "Amount before VAT", Weight: 1.4, Align: "R"}, {Header: "When", Weight: 1.8}}, cells))
	}
	if len(doc.Notes) > 0 {
		r.Sections = append(r.Sections, reports.Section{Kind: reports.SectionProse, Paragraphs: cleanAll(doc.Notes)})
	}
	if len(doc.Included) > 0 {
		// Paragraphs, not table cells: a cell stops after four lines and would cut the list.
		blocks := make([]reports.Block, 0, len(doc.Included))
		for _, g := range doc.Included {
			blocks = append(blocks, paragraph(
				reports.Run{Text: clean(g.Name) + ": ", Bold: true},
				reports.Run{Text: clean(strings.Join(g.Items, ", ")) + "."}))
		}
		r.Sections = append(r.Sections, reports.Section{Kind: reports.SectionRich, Title: "Included features", Blocks: blocks})
	}
	if len(doc.Limits) > 0 {
		blocks := make([]reports.Block, 0, len(doc.Limits))
		for _, l := range doc.Limits {
			blocks = append(blocks, reports.Block{Kind: reports.BlockListItem, Runs: []reports.Run{
				{Text: clean(l.Label) + ": ", Bold: true}, {Text: clean(l.Value)}}})
		}
		r.Sections = append(r.Sections, reports.Section{Kind: reports.SectionRich, Title: "Limits", Blocks: blocks})
	}
	r.Sections = append(r.Sections, reports.Section{Kind: reports.SectionRich, Blocks: termsBlocks(doc.Terms)})

	if a == nil {
		r.Sections = append(r.Sections, reports.Section{Kind: reports.SectionProse, Title: "Acceptance", Paragraphs: []string{
			"This agreement is not accepted yet. An admin of the customer accepts it in the dashboard."}})
		return r
	}
	blocks := []reports.Block{paragraph(reports.Run{Text: clean(a.Statement)})}
	for _, l := range [][2]string{
		{"Accepted by", a.Name}, {"Job title", a.Title}, {"Email", a.Email}, {"For", doc.Customer.Name},
		{"Date and time", a.At.In(nairobi).Format("2 January 2006, 15:04:05") + " (East Africa Time)"},
		{"Internet address", a.IP}, {"Browser", a.UserAgent}, {"Terms version", doc.TermsVersion},
		{"Fingerprint of the accepted text (SHA-256)", a.SHA256},
	} {
		if l[1] != "" {
			blocks = append(blocks, reports.Block{Kind: reports.BlockListItem, Runs: []reports.Run{
				{Text: l[0] + ": ", Bold: true}, {Text: clean(l[1])}}})
		}
	}
	r.Sections = append(r.Sections, reports.Section{Kind: reports.SectionRich, Title: "Acceptance", Blocks: blocks})
	return r
}

func paragraph(runs ...reports.Run) reports.Block {
	return reports.Block{Kind: reports.BlockParagraph, Runs: runs}
}

func rows(in []Row) [][]string {
	out := make([][]string, 0, len(in))
	for _, r := range in {
		out = append(out, []string{r.Label, r.Value})
	}
	return out
}

func table(title string, cols []reports.Column, cells [][]string) reports.Section {
	sec := reports.Section{Kind: reports.SectionTable, Title: title, Columns: cols}
	for _, c := range cells {
		row := make([]reports.Cell, len(c))
		for i, v := range c {
			row[i] = reports.Cell{Text: clean(v), Bold: i == 0}
		}
		sec.Rows = append(sec.Rows, row)
	}
	return sec
}

// termsBlocks reads the general terms: "# " is the title, "## " a section and a blank line ends a
// paragraph (subscriptions.Terms).
func termsBlocks(text string) []reports.Block {
	var out []reports.Block
	for _, para := range strings.Split(text, "\n\n") {
		para = strings.TrimSpace(para)
		if para == "" {
			continue
		}
		b := reports.Block{Kind: reports.BlockParagraph}
		if t, ok := strings.CutPrefix(para, "## "); ok {
			b, para = reports.Block{Kind: reports.BlockHeading, Level: 3}, t
		} else if t, ok := strings.CutPrefix(para, "# "); ok {
			b, para = reports.Block{Kind: reports.BlockHeading, Level: 1}, t
		}
		b.Runs = []reports.Run{{Text: clean(para)}}
		out = append(out, b)
	}
	return out
}

// pdfWords replaces characters the PDF's standard fonts do not have.
var pdfWords = strings.NewReplacer("↔", "and", "→", "to", "←", "from", "≥", "at least", "≤", "at most", "✓", "yes", "\u00a0", " ", "\t", " ")

func clean(s string) string { return pdfWords.Replace(s) }

func cleanAll(in []string) []string {
	out := make([]string, len(in))
	for i, s := range in {
		out[i] = clean(s)
	}
	return out
}

// Statement is the sentence the signer ticks. It is kept with the acceptance word for word.
func Statement(doc Document) string {
	return fmt.Sprintf("I have read this plan agreement, including the general terms version %s. I am at least 18 years old, I may sign for %s, and I accept the agreement on its behalf.",
		doc.TermsVersion, doc.Customer.Name)
}
