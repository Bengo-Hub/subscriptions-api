package router

import (
	"context"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"go.uber.org/zap"

	httpware "github.com/Bengo-Hub/httpware"
	authclient "github.com/Bengo-Hub/shared-auth-client"
	"github.com/bengobox/subscription-service/internal/http/handlers"
	"github.com/bengobox/subscription-service/internal/modules/tenant"
)

// New creates and configures a new chi router.
func New(
	log *zap.Logger,
	healthHandler *handlers.HealthHandler,
	planHandler *handlers.PlanHandler,
	subscriptionHandler *handlers.SubscriptionHandler,
	featureHandler *handlers.FeatureHandler,
	usageHandler *handlers.UsageHandler,
	serviceChargeHandler *handlers.ServiceChargeHandler,
	billingHandler *handlers.BillingHandler,
	platformHandler *handlers.PlatformHandler,
	rbacHandler *handlers.RBACHandler,
	webhookHandler *handlers.WebhookHandler,
	customAddonHandler *handlers.CustomAddonHandler,
	couponHandler *handlers.CouponHandler,
	usageAdminHandler *handlers.UsageAdminHandler,
	couponAdminHandler *handlers.CouponAdminHandler,
	featureCatalogHandler *handlers.FeatureCatalogHandler,
	productActivationHandler *handlers.ProductActivationHandler,
	emailLicenseHandler *handlers.EmailLicenseHandler,
	rateLimitHandler *handlers.RateLimitHandler,
	tokenWalletHandler *handlers.TokenWalletHandler,
	creditsHandler *handlers.CreditsHandler,
	licenceHandler *handlers.LicenceHandler,
	agreementHandler *handlers.AgreementHandler,
	apiKey string,
	authMiddleware *authclient.AuthMiddleware,
	allowedOrigins []string,
	tenantSyncer *tenant.Syncer,
	tenantExport http.Handler,
) *chi.Mux {
	r := chi.NewRouter()

	// Standard middleware — use httpware for structured zap logging and recovery,
	// consistent with all other platform services.
	r.Use(middleware.RequestID)
	// Client IP from X-Real-IP, which ingress-nginx overwrites on every request with the address it
	// resolved from CF-Connecting-IP (trusted only from Cloudflare ranges). RealIP is not used: it
	// trusted client-supplied True-Client-IP and X-Forwarded-For (GHSA-3fxj-6jh8-hvhx).
	r.Use(middleware.ClientIPFromHeader("X-Real-IP"))
	r.Use(httpware.RequestID)
	r.Use(httpware.Logging(log))
	r.Use(httpware.Recover(log))

	// CORS
	r.Use(httpware.CORS(httpware.StandardCORS(allowedOrigins)))

	// Root redirect to Swagger UI docs
	r.Get("/", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/v1/docs/", http.StatusFound)
	})
	r.Get("/healthz", healthHandler.Health)
	r.Get("/readyz", healthHandler.Health)
	// Tenant export for auth-api's SSO tenant backups; the handler checks INTERNAL_SERVICE_KEY
	// itself (httpware/tenantexport, Options.InternalKey).
	if tenantExport != nil {
		r.Get("/api/v1/s2s/tenant-export", tenantExport.ServeHTTP)
	}

	// Swagger docs (outside /api/v1 — no auth required)
	r.Get("/v1/docs/*", handlers.SwaggerUI)
	r.Get("/api/v1/openapi.json", handlers.OpenAPIJSON)

	r.Route("/api/v1", func(r chi.Router) {
		r.Get("/health", healthHandler.Health)
		r.Get("/healthz", healthHandler.Health) // readiness/liveness probe path used by Helm

		// Public routes (no auth required)
		r.Get("/plans", planHandler.ListPlans)
		r.Get("/plans/{id}", planHandler.GetPlan)
		r.Get("/plans/code/{code}", planHandler.GetPlanByCode)
		// Feature names and units for public pricing pages (labels only, no plan mappings).
		if featureCatalogHandler != nil {
			r.Get("/catalog/features", featureCatalogHandler.ListPublicCatalog)
		}
		// Current subscription Terms & Conditions (shown + accepted in the subscribe flow)
		r.Get("/terms", subscriptionHandler.GetTerms)

		// Public API-token capacity-planning calculator — no tenant/auth needed, so a
		// prospective external-API customer can estimate cost before signing up.
		if tokenWalletHandler != nil {
			r.Post("/tokens/estimate", tokenWalletHandler.Estimate)
		}

		// Offline licence verification key (public, embedded by edge builds).
		if licenceHandler != nil {
			r.Get("/licences/public-key", licenceHandler.PublicKey)
		}

		// S2S credit spend and refund (service key checked inside the handler).
		if creditsHandler != nil {
			// Public price list for SMS, WhatsApp and AI credits (pricing pages, docs).
			r.Get("/credits/catalog", creditsHandler.Catalog)
			r.Get("/s2s/credits/{service}/check", creditsHandler.Check)
			r.Get("/s2s/credits/{service}/holders", creditsHandler.Holders)
			r.Post("/s2s/credits/{service}/consume", creditsHandler.Consume)
			r.Post("/s2s/credits/{service}/refund", creditsHandler.Refund)
			// A bundle bought by an M-Pesa prompt to a phone, after the person's tap (MarketFlow WhatsApp).
			r.Post("/s2s/credits/{service}/purchase", creditsHandler.S2SPurchase)
			r.Post("/s2s/credits/import", creditsHandler.Import)
			// Platform WhatsApp cost report (notifications-api), service key only.
			r.Get("/s2s/credits/whatsapp-usage", creditsHandler.WhatsAppUsage)
		}
		// Measured usage from a service (MarketFlow's daily AI cost ledger), service key checked
		// inside the handler, like the s2s credit routes.
		if usageHandler != nil {
			r.Post("/s2s/usage/report", usageHandler.S2SReport)
			r.Get("/s2s/usage/summary", usageHandler.S2SSummary)
			r.Post("/s2s/usage/seats", usageHandler.S2SReportSeats)
		}

		// mail-ui's hard delete syncs the licence here with INTERNAL_SERVICE_KEY. It sits outside
		// RequireAuth because that middleware checks X-API-Key against auth-api's client keys, not
		// the internal service key, so the /admin route was unreachable for mail-ui (key checked
		// inside the handler).
		if emailLicenseHandler != nil {
			r.Post("/s2s/email/licenses/mark-deleted-by-email", emailLicenseHandler.MarkEmailLicenseDeletedByEmail)
			// mail-ui /admin (Phase 3): a tenant's domains and mailboxes, and suspend/unsuspend by
			// address under the licence rules. Same in-handler key check.
			r.Get("/s2s/email/tenants/{tenantID}/mail-scope", emailLicenseHandler.GetEmailMailScope)
			r.Get("/s2s/email/licenses/owner-by-email", emailLicenseHandler.GetEmailLicenceOwnerByEmail)
			r.Post("/s2s/email/licenses/suspend-by-email", emailLicenseHandler.SuspendEmailLicenseByEmail)
			r.Post("/s2s/email/licenses/unsuspend-by-email", emailLicenseHandler.UnsuspendEmailLicenseByEmail)
			// Seats list, assign and unassign from the admin console (Phase 3, 2026-12-02).
			r.Get("/s2s/email/licenses", emailLicenseHandler.ListEmailSeatsS2S)
			r.Post("/s2s/email/licenses/assign", emailLicenseHandler.AssignEmailLicenseS2S)
			r.Post("/s2s/email/licenses/unassign-by-email", emailLicenseHandler.UnassignEmailLicenseByEmailS2S)
			// email-provisioner: every mailbox's plan sending limits, enforced as Stalwart throttles.
			r.Get("/s2s/email/licenses/sending-limits", emailLicenseHandler.GetEmailSendingLimits)
		}

		// S2S webhook routes (API key auth handled inside handler)
		if webhookHandler != nil {
			r.Post("/webhooks/treasury/payment-status", webhookHandler.HandleTreasuryPayment)
		}

		// Public read-only routes that accept optional auth for tenant context
		if serviceChargeHandler != nil {
			r.Get("/service-charges/plans", serviceChargeHandler.ListServiceChargePlans)
			r.Get("/service-charges/plans/{code}", serviceChargeHandler.GetServiceChargePlan)
		}

		// Authenticated routes
		r.Group(func(r chi.Router) {
			if authMiddleware != nil {
				r.Use(authMiddleware.RequireAuth)
			}

			// Tenant context (optional for bypass)
			r.Use(httpware.TenantV2(httpware.TenantConfig{
				ClaimsExtractor: func(ctx context.Context) (tenantID, tenantSlug string, isPlatformOwner bool, ok bool) {
					claims, found := authclient.ClaimsFromContext(ctx)
					if !found {
						return "", "", false, false
					}
					// Platform owner only from the signed claim: any member of the platform's own
					// tenant used to count, which let them choose another tenant.
					return claims.TenantID, claims.GetTenantSlug(), claims.IsPlatformOwner, true
				},
				URLParamFunc: chi.URLParam,
				Required:     false,
				// Enforced since 2026-11-13: a tenant that differs from the token's gets a 403.
				// The report-only run logged no mismatch, so no legitimate caller is refused.
				OnMismatch: func(r *http.Request, source, supplied, claimed string) {
					fields := []zap.Field{
						zap.String("source", source),
						zap.String("supplied", supplied),
						zap.String("claimed", claimed),
						zap.String("method", r.Method),
						zap.String("path", r.URL.Path),
					}
					if c, ok := authclient.ClaimsFromContext(r.Context()); ok && c != nil {
						fields = append(fields, zap.String("subject", c.Subject))
					}
					log.Warn("tenant mismatch refused", fields...)
				},
			}))

			// JIT tenant sync: ensure tenant exists in local DB when slug is in context (avoids "tenant not found" after SSO)
			if tenantSyncer != nil {
				r.Use(func(next http.Handler) http.Handler {
					return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						slug := httpware.GetTenantSlug(r.Context())
						if slug != "" {
							if _, err := tenantSyncer.SyncTenant(r.Context(), slug); err != nil {
								log.Warn("tenant sync failed during request", zap.String("tenant_slug", slug), zap.Error(err))
							}
						}
						next.ServeHTTP(w, r)
					})
				})
			}

			// Tenant-scoped subscription management
			r.Route("/subscription", func(r chi.Router) {
				// Reading is open to everybody of the business, changing it to its admins.
				manage := r.With(handlers.PlanManagersOnly)
				r.Get("/", subscriptionHandler.Get)
				manage.Post("/", subscriptionHandler.Create)
				manage.Put("/plan", subscriptionHandler.ChangePlan)
				// Billing period (MONTHLY/SEMI_ANNUAL/ANNUAL); 6+ months waives the setup fee.
				manage.Put("/billing-cycle", subscriptionHandler.UpdateBillingCycle)
				manage.Post("/initiate", subscriptionHandler.Initiate)
				r.Get("/settings", subscriptionHandler.GetSettings)
				manage.Put("/settings", subscriptionHandler.UpdateSettings)
				// Type-A referral: the tenant's own shareable referral code.
				r.Get("/referral-code", subscriptionHandler.GetReferralCode)
				// Opt-in extra usage (overage) master switch + pending-overage view.
				r.Get("/overage", subscriptionHandler.GetOverage)
				manage.Post("/overage/enable", subscriptionHandler.EnableOverage)
				manage.Post("/overage/disable", subscriptionHandler.DisableOverage)
				// Upgrade trials: a higher tier for the configured days, then the upgrade on the
				// next renewal date. DELETE ends the trial and keeps the paid plan.
				r.Get("/setup-fee", subscriptionHandler.GetSetupFeeQuote)
				r.Get("/upgrade-trial", subscriptionHandler.GetUpgradeTrial)
				manage.Post("/upgrade-trial", subscriptionHandler.StartUpgradeTrial)
				manage.Delete("/upgrade-trial", subscriptionHandler.EndUpgradeTrial)
				// Cancel a plan change waiting for the next renewal date.
				manage.Delete("/plan-change", subscriptionHandler.CancelPlanChange)
				// Remove an add-on at the end of the period (same access as the plan change above;
				// adding one is POST / with the other service's plan_code).
				manage.Delete("/add-ons/{product_code}", subscriptionHandler.RemoveAddOn)
				// What each plan would do to this business's subscription and bill (plans page).
				r.Get("/plan-quotes", subscriptionHandler.GetPlanQuotes)
				// Plan agreement: an admin of the business reads, downloads and accepts it. The
				// platform owner can read the one of a selected business, never accept it.
				if agreementHandler != nil {
					r.Get("/agreement/state", agreementHandler.State)
					r.Get("/agreement", agreementHandler.Get)
					r.Get("/agreement/pdf", agreementHandler.PDF)
					r.Post("/agreement/accept", agreementHandler.Accept)
					r.Get("/agreements", agreementHandler.List)
					r.Get("/agreements/{id}/pdf", agreementHandler.AcceptedPDF)
				}
			})

			// How the business pays: its admins and those who look after its money.
			pays := r.With(handlers.BillingManagersOnly)

			// Billing
			if billingHandler != nil {
				r.Get("/billing", billingHandler.GetBilling)
				r.Get("/billing/invoice-preview", billingHandler.InvoicePreview)
				pays.Post("/subscription/payment-method/setup", billingHandler.SetupPaymentMethod)
				pays.Post("/subscription/payment-method/confirm", billingHandler.ConfirmPaymentMethod)
				// Pay the subscription automatically by M-Pesa standing order (Ratiba).
				r.Get("/subscription/standing-order", billingHandler.GetStandingOrder)
				// Terms (payee, amount, frequency, start) shown before the customer authorises.
				r.Get("/subscription/standing-order/quote", billingHandler.GetStandingOrderQuote)
				pays.Post("/subscription/standing-order", billingHandler.RegisterStandingOrder)
				pays.Delete("/subscription/standing-order", billingHandler.CancelStandingOrder)
			}

			// Credit wallet + coupon redemption
			if couponHandler != nil {
				pays.Post("/subscription/coupon/redeem", couponHandler.RedeemCoupon)
				r.Get("/billing/credits", couponHandler.GetCreditWallet)
			}

			// S2S subscription lookup by tenant ID — used by auth-api for JWT enrichment.
			// Accessible via platform API key (service-to-service) or platform owner JWT.
			r.Get("/tenants/{tenant_id}/subscription", subscriptionHandler.GetByTenantID)
			// Per-service-tag subscription view — used by auth-ui billing tab.
			r.Get("/tenants/{tenant_id}/subscriptions", subscriptionHandler.GetServiceSubscriptions)
			// Catalog of billable services with the tenant's entitlement per service (backup picker).
			r.Get("/tenants/{tenant_id}/entitled-services", subscriptionHandler.GetEntitledServices)

			// S2S effective rate-limit resolution — used by treasury-api's external eTIMS API
			// middleware to enforce per-tenant requests/minute before counting against Redis.
			if rateLimitHandler != nil {
				r.Get("/tenants/{tenant_id}/rate-limit", rateLimitHandler.GetEffectiveRateLimit)
			}

			// Prepaid API token wallet — GetBalance/GetTransactions/Deduct are S2S (called by
			// treasury-api's external eTIMS API middleware, same API-key-or-platform-owner-JWT
			// gate as rate-limit above); InitiateTopUp is tenant-facing self-serve.
			if tokenWalletHandler != nil {
				r.Get("/tenants/{tenant_id}/tokens/balance", tokenWalletHandler.GetBalance)
				r.Get("/tenants/{tenant_id}/tokens/transactions", tokenWalletHandler.GetTransactions)
				r.With(handlers.ServicesOnly).Post("/tenants/{tenant_id}/tokens/deduct", tokenWalletHandler.Deduct)
				r.With(handlers.ServicesOnly).Post("/tenants/{tenant_id}/tokens/refund", tokenWalletHandler.Refund)
				r.Post("/tenants/{tenant_id}/tokens/topup", tokenWalletHandler.InitiateTopUp)
			}

			// Tenant credits: SMS, WhatsApp and AI credit balances, history and purchases.
			if creditsHandler != nil {
				r.Get("/credits", creditsHandler.List)
				r.Get("/credits/referrals", creditsHandler.Referrals)
				r.Get("/credits/alert-settings", creditsHandler.GetAlertSettings)
				pays.Put("/credits/alert-settings", creditsHandler.SetAlertSettings)
				r.Post("/credits/purchase-mix", creditsHandler.PurchaseMix)
				r.Get("/credits/{service}/transactions", creditsHandler.Transactions)
				r.Post("/credits/{service}/purchase", creditsHandler.Purchase)
				r.Post("/credits/purchases/{intent_id}/confirm", creditsHandler.ConfirmPurchase)
				pays.Post("/credits/{service}/auto-renew", creditsHandler.SetAutoRenew)
				r.Get("/credits/{service}/auto-topup", creditsHandler.GetAutoTopup)
				pays.Put("/credits/{service}/auto-topup", creditsHandler.SetAutoTopup)
			}

			// Offline edition: activate on a machine and refresh the signed licence.
			if licenceHandler != nil {
				r.Post("/licences/activate", licenceHandler.Activate)
				r.Post("/licences/refresh", licenceHandler.Refresh)
			}

			// S2S expiring subscriptions — used by notifications-api for scheduled expiry warnings.
			r.Get("/subscriptions/expiring", subscriptionHandler.ListExpiring)
			// Switch plan by subscription ID — for billing UI plan change flows.
			r.Put("/subscriptions/{id}/switch-plan", subscriptionHandler.SwitchPlan)

			// Add-on management (PlanFeature-based tenant purchasable addons)

			// Custom addons — platform-admin configured; tenant read-only view
			if customAddonHandler != nil {
				r.Get("/custom-addons", customAddonHandler.ListMyCustomAddons)
			}

			// Email hosting licenses (tenant-scoped) — see
			// .claude/plans/codevertex-email-hosting-service-plan.md Part 3.
			if emailLicenseHandler != nil {
				emailLicenseHandler.RegisterEmailRoutes(r)
			}

			// Feature gate checks — used by all microservices for Trinity Authorization
			if featureHandler != nil {
				r.Route("/features", func(r chi.Router) {
					r.Get("/", featureHandler.GetEntitlements)
					r.Get("/{code}/check", featureHandler.CheckFeature)
					// Platform-wide feature/limit catalog — powers the admin plan builder.
					if featureCatalogHandler != nil {
						r.Get("/catalog", featureCatalogHandler.ListCatalog)
					}
				})
			}

			// Tenant self-service app activation — distinct from the platform-owner-only
			// /admin/tenants/{tenant_id}/products below: these never take a tenant_id path
			// param, the acting tenant is always the caller's own (resolveTenantID), so a
			// tenant admin can only ever activate/deactivate products for their own tenant.
			if productActivationHandler != nil {
				r.Route("/products", func(r chi.Router) {
					manage := r.With(handlers.PlanManagersOnly)
					r.Get("/", productActivationHandler.ListMyProducts)
					r.Get("/{product_code}/entitlement", productActivationHandler.CheckProductEntitlement)
					manage.Post("/{product_code}/activate", productActivationHandler.ActivateMyProduct)
					manage.Post("/{product_code}/deactivate", productActivationHandler.DeactivateMyProduct)
				})
			}

			// Usage reporting — called by microservices to track consumption
			if usageHandler != nil {
				r.Route("/usage", func(r chi.Router) {
					r.Post("/report", usageHandler.ReportUsage)
					r.Post("/check", usageHandler.CheckUsage)
					r.Get("/", usageHandler.GetUsageSummary)
					r.Get("/summary", usageHandler.GetUsageDashboard)
					r.Get("/alerts", usageHandler.GetAlerts)
				})
			}

			// Service charge plans (GET plans moved to public; tenant-specific remains protected)
			if serviceChargeHandler != nil {
				r.Get("/tenants/{tenantID}/service-charges", serviceChargeHandler.GetTenantServiceCharges)
				// S2S: compute the per-transaction commission for a single payment — used by
				// treasury-api to derive service_charge_amount at intent creation.
				r.Get("/tenants/{tenantID}/service-charge/compute", serviceChargeHandler.ComputeTenantServiceCharge)
			}

			// RBAC routes
			if rbacHandler != nil {
				rbacHandler.RegisterRoutes(r)
			}

			// Admin routes for plans (platform admin only)
			r.Route("/admin/plans", func(r chi.Router) {
				r.Use(requirePlatformOwner)
				r.Post("/", planHandler.CreatePlan)
				r.Put("/{id}", planHandler.UpdatePlan)
				r.Delete("/{id}", planHandler.DeletePlan)
			})

			// Platform owner: who accepted their plan agreement, the general terms every company
			// reads and the company details printed on the agreements.
			if agreementHandler != nil {
				r.Route("/admin/agreements", func(r chi.Router) {
					r.Use(requirePlatformOwner)
					r.Get("/", agreementHandler.AdminList)
					r.Get("/terms", agreementHandler.AdminGetTerms)
					r.Put("/terms", agreementHandler.AdminPutTerms)
					r.Delete("/terms", agreementHandler.AdminDeleteTerms)
					r.Get("/provider", agreementHandler.AdminGetProvider)
					r.Put("/provider", agreementHandler.AdminPutProvider)
					r.Get("/{id}/pdf", agreementHandler.AdminAcceptedPDF)
					r.Post("/{id}/send", agreementHandler.AdminSend)
				})
				r.With(requirePlatformOwner).Get("/admin/tenants/{tenant_id}/agreement", agreementHandler.Get)
				r.With(requirePlatformOwner).Get("/admin/tenants/{tenant_id}/agreement/pdf", agreementHandler.PDF)
				r.With(requirePlatformOwner).Get("/admin/tenants/{tenant_id}/agreements", agreementHandler.List)
			}

			// Admin: feature catalog CRUD (platform owner only)
			if featureCatalogHandler != nil {
				r.Route("/admin/feature-catalog", func(r chi.Router) {
					r.Use(requirePlatformOwner)
					r.Post("/", featureCatalogHandler.UpsertCatalogEntry)
					r.Delete("/{id}", featureCatalogHandler.DeleteCatalogEntry)
				})
			}

			// Admin: service charge plan CRUD
			if serviceChargeHandler != nil {
				r.Route("/admin/service-charges", func(r chi.Router) {
					r.Use(requirePlatformOwner)
					r.Post("/", serviceChargeHandler.CreateServiceChargePlan)
					r.Put("/{id}", serviceChargeHandler.UpdateServiceChargePlan)
					r.Delete("/{id}", serviceChargeHandler.DeleteServiceChargePlan)
				})
			}

			// Admin: tenant and subscription management
			if platformHandler != nil {
				r.Route("/admin/tenants", func(r chi.Router) {
					r.Use(requirePlatformOwner)
					r.Get("/", platformHandler.ListTenants)
					r.Post("/{tenant_id}/subscription", platformHandler.AssignPlanToTenant)
					// Platform-admin: grant/revoke a tenant's blanket subscription exemption.
					r.Patch("/{tenant_id}/exemption", platformHandler.SetTenantExemption)
					// Platform-owner-confirmed, irreversible purge of a dormancy-suspended tenant.
					r.Post("/{tenant_id}/purge-confirm", platformHandler.ConfirmDormancyPurge)
					// Multi-use-case: per-product subscription lines (composite entitlements).
					r.Get("/{tenant_id}/products", platformHandler.ListTenantProducts)
					r.Post("/{tenant_id}/products", platformHandler.AssignProductToTenant)
					r.Delete("/{tenant_id}/products/{product_code}", platformHandler.RemoveProductFromTenant)
					// Plans with the company's own rules and prices: quote each plan, take one (it becomes the
					// main plan or an add-on) and end an add-on at the renewal. Unlike /products above, these
					// are billed.
					r.Get("/{tenant_id}/plan-quotes", subscriptionHandler.AdminGetPlanQuotes)
					r.Post("/{tenant_id}/plans", subscriptionHandler.AdminTakePlan)
					r.Delete("/{tenant_id}/add-ons/{product_code}", subscriptionHandler.AdminRemoveAddOn)
					// Add-on features: single named feature_definitions grants independent of any
					// plan/product overlay (per-branch pricing, batch markdown pricing, flash sale, ...).
					// See TenantFeatureGrant's schema doc for why this is distinct from /products above.
					r.Get("/{tenant_id}/feature-grants", platformHandler.ListTenantFeatureGrants)
					r.Post("/{tenant_id}/feature-grants", platformHandler.GrantTenantFeature)
					r.Delete("/{tenant_id}/feature-grants/{feature_code}", platformHandler.RevokeTenantFeature)
					// Subscription invoices (generate / resend / view / download PDF)
					r.Post("/{tenant_id}/subscription/generate-invoice", platformHandler.GenerateSubscriptionInvoice)
					r.Post("/{tenant_id}/subscription/invoice/resend", platformHandler.ResendSubscriptionInvoice)
					r.Get("/{tenant_id}/subscription/invoice", platformHandler.GetSubscriptionInvoice)
					r.Get("/{tenant_id}/subscription/invoice/pdf", platformHandler.DownloadSubscriptionInvoicePDF)
					// Support agreements: standard hosting and support plus special support
					r.Get("/{tenant_id}/support-agreements", platformHandler.ListTenantSupportAgreements)
					r.Post("/{tenant_id}/support-agreements", platformHandler.CreateTenantSupportAgreement)
					// Upgrade trials: per-tenant override, grant, end; scheduled plan change override.
					r.Get("/{tenant_id}/upgrade-trial", subscriptionHandler.AdminGetTenantUpgradeTrial)
					r.Put("/{tenant_id}/upgrade-trial/policy", subscriptionHandler.AdminPutTenantUpgradeTrialPolicy)
					r.Post("/{tenant_id}/upgrade-trial", subscriptionHandler.AdminStartUpgradeTrial)
					r.Delete("/{tenant_id}/upgrade-trial", subscriptionHandler.AdminEndUpgradeTrial)
					r.Post("/{tenant_id}/plan-change/apply", subscriptionHandler.AdminApplyPlanChange)
					r.Delete("/{tenant_id}/plan-change", subscriptionHandler.AdminCancelPlanChange)
					// One-time setup fee: per-tenant switch.
					r.Get("/{tenant_id}/setup-fee/policy", subscriptionHandler.AdminGetTenantSetupFeePolicy)
					r.Put("/{tenant_id}/setup-fee/policy", subscriptionHandler.AdminPutTenantSetupFeePolicy)
					r.Get("/{tenant_id}/onboarding-profile", subscriptionHandler.AdminGetOnboardingProfile)
					r.Put("/{tenant_id}/onboarding-profile", subscriptionHandler.AdminPutOnboardingProfile)
				})

				// Platform-wide upgrade trial switch and length.
				r.Route("/admin/upgrade-trial", func(r chi.Router) {
					r.Use(requirePlatformOwner)
					r.Get("/settings", subscriptionHandler.GetUpgradeTrialSettings)
					r.Put("/settings", subscriptionHandler.PutUpgradeTrialSettings)
				})

				r.Route("/admin/subscriptions", func(r chi.Router) {
					r.Use(requirePlatformOwner)
					r.Get("/", platformHandler.ListAllSubscriptions)
					// Edit trial_ends_at, current_period_end, status, plan_code — any combination
					r.Put("/{id}", platformHandler.UpdateSubscription)
					// Convenience alias for status-only updates (kept for backward compatibility)
					r.Put("/{id}/status", platformHandler.UpdateSubscriptionStatus)
				})

				// Support charges: platform receivables, per-charge reprice / waive / offline
				// payment / invoice, and agreement updates.
				r.Route("/admin/support-agreements", func(r chi.Router) {
					r.Use(requirePlatformOwner)
					r.Put("/{id}", platformHandler.UpdateSupportAgreement)
				})
				r.Route("/admin/support-fee-cycles", func(r chi.Router) {
					r.Use(requirePlatformOwner)
					r.Get("/", platformHandler.ListSupportFeeCycles)
					r.Put("/{id}", platformHandler.UpdateSupportFeeCycle)
					r.Post("/{id}/invoice", platformHandler.GenerateSupportFeeCycleInvoice)
				})

				// Platform admin: custom addon CRUD per tenant
				if customAddonHandler != nil {
					r.Route("/admin/tenants/{tenant_id}/custom-addons", func(r chi.Router) {
						r.Use(requirePlatformOwner)
						r.Post("/", customAddonHandler.CreateCustomAddon)
						r.Get("/", customAddonHandler.ListCustomAddonsByTenant)
						r.Patch("/{id}", customAddonHandler.UpdateCustomAddon)
						r.Delete("/{id}", customAddonHandler.DeleteCustomAddon)
					})
				}

				// Platform admin: add SMS, WhatsApp or AI credit units to a tenant without a payment
				if creditsHandler != nil {
					if licenceHandler != nil {
						// Platform admin: licence file for a machine that is never online.
						r.With(requirePlatformOwner).Post("/admin/tenants/{tenant_id}/licences", licenceHandler.AdminIssue)
					}
					r.With(requirePlatformOwner).Post("/admin/tenants/{tenant_id}/credits/{service}/grant", creditsHandler.AdminGrant)
					// Platform admin: a tenant's paid purchases still waiting for their grant, and granting one
					// the reconcile job gave up on, under the payment's own key
					r.With(requirePlatformOwner).Get("/admin/tenants/{tenant_id}/credits/purchases", creditsHandler.AdminPurchaseIssues)
					r.With(requirePlatformOwner).Post("/admin/tenants/{tenant_id}/credits/purchases/{intent_id}/grant", creditsHandler.AdminGrantPurchase)
					// Platform admin: who holds balances, tiers and overage, platform totals, and the
					// messaging settings.
					r.Route("/admin/credits", func(r chi.Router) {
						r.Use(requirePlatformOwner)
						r.Get("/tenants", creditsHandler.AdminTenants)
						r.Get("/overview", creditsHandler.AdminOverview)
						r.Get("/settings", creditsHandler.AdminGetSettings)
						r.Put("/settings", creditsHandler.AdminPutSettings)
						// One-off WhatsApp spread between categories; dry run unless apply is true.
						r.Post("/whatsapp/spread", creditsHandler.AdminWhatsAppSpread)
					})
				}

				// Platform admin: extend trial for a tenant subscription
				r.Post("/admin/tenants/{tenant_id}/subscription/extend-trial", subscriptionHandler.ExtendTrial)

				// Platform admin: gift credits to a tenant
				if couponHandler != nil {
					r.Post("/admin/tenants/{tenant_id}/credits/gift", couponHandler.GiftCredits)
				}

				r.With(requirePlatformOwner).Get("/platform/stats", platformHandler.GetPlatformStats)

				r.Route("/admin/configs", func(r chi.Router) {
					r.Use(requirePlatformOwner)
					r.Get("/", platformHandler.ListServiceConfigs)
					r.Post("/", platformHandler.CreateServiceConfig)
					r.Put("/{id}", platformHandler.UpdateServiceConfig)
					r.Delete("/{id}", platformHandler.DeleteServiceConfig)
				})
			}

			// Platform admin: per-tenant usage view and manual metric override
			if usageAdminHandler != nil {
				r.Get("/admin/usage/tenants/{tenant_id}", usageAdminHandler.GetTenantUsage)
				r.Put("/admin/usage/tenants/{tenant_id}/override", usageAdminHandler.OverrideMetric)
			}

			// Platform admin: coupon CRUD
			if couponAdminHandler != nil {
				r.Route("/admin/coupons", func(r chi.Router) {
					r.Get("/", couponAdminHandler.ListCoupons)
					r.Post("/", couponAdminHandler.CreateCoupon)
					r.Get("/{id}", couponAdminHandler.GetCoupon)
					r.Patch("/{id}", couponAdminHandler.UpdateCoupon)
					r.Delete("/{id}", couponAdminHandler.DeleteCoupon)
				})
			}
		})
	})

	return r
}

// requirePlatformOwner rejects any caller that is not the platform owner.
func requirePlatformOwner(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !httpware.IsPlatformOwner(r.Context()) {
			http.Error(w, `{"error":"forbidden"}`, http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}
