# Plan agreement (Dec 2026)

**Status:** Built and checked on the branch `plan-agreement`, not released

## Delivered
- [x] Agreement made from the company's own subscription, at the prices the invoice uses, with the
  general terms. Rules in `docs/subscription-workflows.md` section 23.
- [x] Accepted agreements kept unchanged (`plan_agreements`, protected by a database trigger) with
  the exact text, its fingerprint, the PDF and who accepted it, when and from where.
- [x] New acceptance asked when the terms version, the main plan or the price changes.
- [x] Platform owner: list of companies with their state, general terms and provider details can be
  changed without a release, copies can be sent again.
- [x] Copies by email to both sides, with a limited number of tries.
- [x] General terms version 2026-12-30. It replaces 2026-06-20.
- [x] `.github/workflows/test.yml`: vet and all tests, with a database, on every branch.

## Open
- [ ] The owner reads the new general terms before the release. They are in force for every company
  as soon as this service is released.
- [ ] Release this service first, then subscriptions-ui.
- [ ] After the dashboard is released: refuse `POST /subscription` and `/subscription/initiate`
  without an agreement record.
