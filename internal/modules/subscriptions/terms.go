package subscriptions

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/bengobox/subscription-service/internal/ent"
)

// General terms. The text below is the default every company gets. The platform owner can publish
// their own text from the dashboard: it is stored in service_configs (TermsConfigKey, platform
// level) and used instead until it is removed. Each accepted agreement keeps its own full copy
// (PlanAgreement), so an old text stays readable whatever happens here.

// DefaultTermsVersion is the version of DefaultTerms. Change it with every change of the text: each
// company is then asked to accept the new version.
const DefaultTermsVersion = "2026-12-30"

// TermsConfigKey holds the platform owner's own text, JSON of Terms.
const TermsConfigKey = "subscriptions.general_terms"

const (
	minTermsLength = 500
	maxTermsLength = 60000
)

// ErrTermsNotAccepted is returned when a subscribe request does not carry a valid acceptance
// (accepted flag and version). Surfaced as HTTP 400 by the handler.
var ErrTermsNotAccepted = errors.New("subscription terms and conditions must be accepted to subscribe")

// ErrInvalidTerms marks a text that cannot be published.
var ErrInvalidTerms = errors.New("invalid terms")

// Terms is one version of the general terms. The content is plain text with "# " for the title,
// "## " for a section and a blank line between paragraphs.
type Terms struct {
	Version string `json:"version"`
	Content string `json:"content"`
}

// TermsSettings is what the platform owner's editor shows.
type TermsSettings struct {
	Terms
	// Custom is true while the platform owner's own text is used instead of the default.
	Custom         bool   `json:"custom"`
	DefaultVersion string `json:"default_version"`
	DefaultContent string `json:"default_content"`
}

// TermsInForce returns the general terms every company reads and accepts now. A stored text that
// cannot be read is an error, never a silent return to the default: a company must not accept
// another text than the one the platform owner published.
func TermsInForce(ctx context.Context, client *ent.Client) (Terms, error) {
	s, err := LoadTermsSettings(ctx, client)
	return s.Terms, err
}

// LoadTermsSettings returns the text in force with the default beside it.
func LoadTermsSettings(ctx context.Context, client *ent.Client) (TermsSettings, error) {
	out := TermsSettings{
		Terms:          Terms{Version: DefaultTermsVersion, Content: DefaultTerms},
		DefaultVersion: DefaultTermsVersion, DefaultContent: DefaultTerms,
	}
	raw, err := PlatformConfig(ctx, client, TermsConfigKey)
	if err != nil || raw == "" {
		return out, err
	}
	var t Terms
	if err := json.Unmarshal([]byte(raw), &t); err != nil || t.Version == "" || strings.TrimSpace(t.Content) == "" {
		return out, fmt.Errorf("the stored general terms (%s) cannot be read", TermsConfigKey)
	}
	out.Terms, out.Custom = t, true
	return out, nil
}

// TermsSettings returns the text in force with the default beside it, for the platform owner.
func (s *Service) TermsSettings(ctx context.Context) (TermsSettings, error) {
	return LoadTermsSettings(ctx, s.client)
}

// PublishTerms stores the platform owner's own text under a new version, which asks every company to
// accept again. Saving the text already in force changes nothing.
func (s *Service) PublishTerms(ctx context.Context, content string, now time.Time) (TermsSettings, error) {
	content = strings.TrimSpace(strings.ReplaceAll(content, "\r\n", "\n"))
	if n := len([]rune(content)); n < minTermsLength || n > maxTermsLength {
		return TermsSettings{}, fmt.Errorf("%w: the terms must be between %d and %d characters", ErrInvalidTerms, minTermsLength, maxTermsLength)
	}
	cur, err := LoadTermsSettings(ctx, s.client)
	if err != nil {
		return TermsSettings{}, err
	}
	if content == strings.TrimSpace(cur.Content) {
		return cur, nil
	}
	raw, err := json.Marshal(Terms{Version: newTermsVersion(now), Content: content})
	if err != nil {
		return TermsSettings{}, fmt.Errorf("encode general terms: %w", err)
	}
	if err := s.SetPlatformConfig(ctx, TermsConfigKey, string(raw), "json", "General terms every company accepts with its plan agreement"); err != nil {
		return TermsSettings{}, err
	}
	return LoadTermsSettings(ctx, s.client)
}

// ResetTerms goes back to the default text.
func (s *Service) ResetTerms(ctx context.Context) (TermsSettings, error) {
	if err := s.SetPlatformConfig(ctx, TermsConfigKey, "", "", ""); err != nil {
		return TermsSettings{}, err
	}
	return LoadTermsSettings(ctx, s.client)
}

// newTermsVersion names a text published from the dashboard by its date and time in Kenya, so two
// texts published on one day never share a version, nor does one share the default's plain date.
func newTermsVersion(now time.Time) string {
	return now.In(time.FixedZone("EAT", 3*60*60)).Format("2006-01-02.150405")
}

// DefaultTerms is the default general text. It names no prices, contacts or plan: those are in the
// schedule of each company's agreement.
const DefaultTerms = `# General terms

These general terms and the plan schedule in front of them are one agreement between the company named as provider ("we", "us") and the business named as customer ("you"). The schedule holds your plan, its price and the dates. Where the schedule and these terms differ, the schedule applies.

## 1. The service

1.1 We give you the right to use the software in your plan, for your own business, as a subscription, as a one-time licence or as pay-as-you-grow (Flex), as your schedule says.

1.2 Your plan includes the features and limits listed in the schedule. When you use more than a limit allows, the software stops you at the limit or, where your plan has a price for extra use or extra users, we charge that price on your next invoice.

1.3 We may improve and change the software.

1.4 The software stays ours. Your data stays yours.

## 2. Fees and payment

2.1 Subscription fees are paid in advance for the billing period in your schedule, in Kenya Shillings unless the schedule names another currency. Set-up, onboarding and training fees are charged once, when your schedule lists them.

2.2 On Flex we charge a service fee on each successful transaction, as published for your plan, collected when the payment is made.

2.3 Hosting and support of a one-time licence is a separate charge for each support period. When it stays unpaid after its due date and grace days, you can still read your data but not change it.

2.4 Prices do not include VAT or other taxes. We add VAT where the law requires us to charge it, and the invoice shows it.

2.5 Fees already paid for a running period are not paid back when you stop early or move to a smaller plan, unless the law gives you that right.

## 3. Renewal and price changes

3.1 A subscription renews at the end of each billing period for another period of the same length, until you or we end it. You can switch renewal off at any time on the billing page. Your plan then works until the end of the period you paid for.

3.2 We send the renewal invoice by email about 7 days before the period ends. If you saved a card or set up a standing order, we collect the invoice with it.

3.3 When you move to a higher plan during a paid period, the new plan starts at once and we invoice the difference for the days that are left, or it starts at your next renewal, as the dashboard tells you before you confirm. A move to a smaller plan starts at your next renewal.

3.4 We may change the price of a plan. A new price never applies to a period that is already invoiced. The renewal invoice shows the new price before it is due, and we ask you to accept a new agreement. If you do not agree, switch renewal off before the renewal date.

3.5 A free trial costs nothing until it ends. After it we send the first invoice, and clause 4 applies when it is not paid.

## 4. When an invoice is not paid

4.1 After the end of a paid period or trial you have 7 days of grace. Everything keeps working and we remind you every day.

4.2 If the invoice is still not paid after those 7 days, access to the software is blocked until you pay. Your data is kept while access is blocked, subject to clause 5, and access returns when the payment reaches us.

## 5. Dormant accounts and deletion of data

5.1 An account is dormant when it records no billable activity for more than 60 days in a row and no fee is paid in that time.

5.2 We tell you when your account becomes dormant. You then have 7 days to bring it back by recording activity or paying the fee that is due.

5.3 If you do not, we suspend the account and put it in line for deletion. After that your data may be deleted for good and cannot be brought back. Take a copy of the data you want to keep before the 7 days are over.

## 6. Your data and leaving

6.1 An admin of your business can make and download a backup of your data in your Codevertex account, under Backups, while your plan is active. The backup covers the services in your plan.

6.2 When this agreement ends, make your backup before access ends. If you missed it, ask us in writing as soon as you can. We help you when the data still exists.

6.3 We keep invoices, payment records and this agreement after the end for as long as the law requires or we need them to deal with a claim.

## 7. Personal data

7.1 For the personal data of your customers, staff and suppliers that you put in the software, you are the data controller and we are your data processor under the Data Protection Act, 2019 of Kenya. You make sure you may lawfully collect and use that data.

7.2 We use that data only to give you the service, on your instructions in the software and in this agreement, or where the law requires us to. We take technical and organisational measures to protect it.

7.3 We use other companies for hosting, payments, messages, email and AI functions. They receive only what they need for that work. Some of them keep data outside Kenya.

7.4 When we learn of a breach of your personal data, we tell you without delay and, where reasonably practicable, within 48 hours.

7.5 For our own records about you as a customer, such as your contact details, invoices and the record of your acceptance, we are the data controller. Our privacy policy applies.

## 8. What you take care of

8.1 You keep the data you enter correct, and you meet your own tax duties, including KRA eTIMS, turnover tax and VAT where they apply to you.

8.2 You keep login details, PINs and devices safe, and you remove users who leave. What is done with your logins counts as done by you, unless we caused the misuse.

8.3 You do not use the software for anything unlawful, do not try to break into it or overload it, and do not resell it without our written agreement.

## 9. Support

9.1 We give support through the contacts on the first page and the support page of your account. A response time or on-site visits apply only when your schedule lists a support agreement that names them.

## 10. Liability

10.1 The service is provided "as is". We work to keep it running, but we do not promise that it never stops or has no faults.

10.2 Our total liability for all claims under this agreement is limited to the fees you paid in the three months before the claim.

10.3 We are not liable for lost profit, lost sales or other indirect loss, or for failures of internet, power, mobile money, banks, KRA systems or other services we do not control.

10.4 Nothing in this agreement limits liability that the law does not allow to be limited.

## 11. Ending this agreement

11.1 You can end a subscription at any time by switching renewal off on the billing page or by writing to us. It then ends at the end of the period you paid for.

11.2 We can end it by writing to you at least 30 days before. We can suspend or end it at once when you use the software unlawfully or put it or other customers at risk.

11.3 When it ends, access stops, amounts still owed stay payable, and clauses 5, 6, 7 and 10 continue to apply.

## 12. Changes of these terms

12.1 We may change these terms. We show a new version in your dashboard and ask an admin of your business to accept it.

12.2 If you do not accept it but keep using the service, the new version applies from your first renewal after we showed it to you. If you do not agree with it, end the subscription before that renewal.

## 13. Accepting electronically

13.1 You accept by entering your name and job title, ticking the confirmation and pressing the accept button in your dashboard. Both of us agree that this makes a binding agreement in the same way as a signature on paper, as sections 83G and 83J of the Kenya Information and Communications Act allow.

13.2 The person who accepts confirms that they are at least 18 years old and may sign for the business.

13.3 We record who accepted, their job title and email, the date and time, the internet address and browser used, and an exact copy of the agreement with its digital fingerprint. You can download the accepted agreement from your dashboard at any time. Both of us may use this record as evidence.

## 14. Notices

14.1 We send notices to the email address of your admin or your billing email, or show them in your dashboard. You send notices to our email address on the first page. Keep your addresses up to date.

## 15. Law and disputes

15.1 The law of Kenya applies to this agreement.

15.2 If there is a dispute, we first try to solve it together, within 30 days after one of us has written to the other about it. If that does not work, the courts of Kenya decide.

## 16. General

16.1 This agreement replaces earlier plan agreements between us for the same service. A separate signed contract between us stays valid and comes first where the two differ.

16.2 If one part of this agreement is not valid, the rest stays valid.`
