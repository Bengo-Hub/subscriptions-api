# ERP plans for PowerSuite companies (Dec 2026)

**Status:** Built and checked on the branch `plan-agreement`, not released

A company on PowerSuite could not add an ERP plan or move up to one in the dashboard, and the platform
owner could not do it for the company either.

## Causes
- The dashboard showed no ERP tab to hotels, shops and most other business types.
- The platform page of a company had no action to add or change a plan.
- For a dearer plan the API moved the main plan at once, showed no price before and returned no
  payment after.
- The ERP plans were seeded without about 45 features of the PowerSuite plan they promise, so a move
  up would have lost tools or kept the old plan on the bill.

## Delivered
- [x] ERP Starter and Growth hold everything of PowerSuite Gold, Professional and Enterprise
  everything of PowerSuite Enterprise, for every business type, checked by a test.
- [x] PowerSuite tiers without HR carry no employee or department limit.
- [x] One decision for quote and purchase (`plan_move.go`). Rules in `docs/subscription-workflows.md`
  section 22.
- [x] `GET /subscription/plan-quotes`: every plan priced for the company before it is taken.
- [x] A dearer plan of another service is one step: new main plan, old plan kept as an add-on for what
  is still needed, one invoice, payment in the answer.
- [x] Plans sold at an agreed price cannot be taken for free.
- [x] Platform owner: quotes, taking a plan (with or without billing the days left) and ending an
  add-on for a company.
- [x] Billing: the difference counts from the price that was invoiced, two writers no longer overwrite
  each other's metadata, a removed add-on leaves the app on when the main plan includes it, and a paid
  plan taken from a free plan is billed for the rest of the period.
- [x] Prices of MarketFlow and Treasury add-ons are unchanged: their older tests pass with the same
  numbers.

## Open
- [ ] Release this service first. The seed runs when it starts and brings the ERP plan changes. There
  is no migration for this part. Then release subscriptions-ui.
- [ ] After the release: compare the quote for one company with its next invoice.
- [ ] An agreed price ends when the company changes its plan. Decide whether it should carry over.
- [ ] Checkout for renewing the current plan leaves out the add-ons.
- [ ] erp-api does not enforce `max_users`, `max_employees` or `max_payroll_runs`.
- [ ] Generate the swagger files again. The endpoints of this sprint and of the plan agreement are not
  in them.
