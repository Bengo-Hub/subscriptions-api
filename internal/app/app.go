package app

import (
	"context"
	"crypto/tls"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"entgo.io/ent/dialect/sql/schema"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/nats-io/nats.go"
	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"

	sharedcache "github.com/Bengo-Hub/cache"
	"github.com/Bengo-Hub/httpware/tenantexport"
	authclient "github.com/Bengo-Hub/shared-auth-client"
	eventslib "github.com/Bengo-Hub/shared-events"
	serviceclient "github.com/Bengo-Hub/shared-service-client"

	"github.com/bengobox/subscription-service/internal/config"
	"github.com/bengobox/subscription-service/internal/ent"
	"github.com/bengobox/subscription-service/internal/ent/migrate"
	handlers "github.com/bengobox/subscription-service/internal/http/handlers"
	router "github.com/bengobox/subscription-service/internal/http/router"
	"github.com/bengobox/subscription-service/internal/jobs"
	"github.com/bengobox/subscription-service/internal/modules/agreements"
	"github.com/bengobox/subscription-service/internal/modules/billing"
	"github.com/bengobox/subscription-service/internal/modules/consumers"
	"github.com/bengobox/subscription-service/internal/modules/credits"
	"github.com/bengobox/subscription-service/internal/modules/licences"
	"github.com/bengobox/subscription-service/internal/modules/plans"
	"github.com/bengobox/subscription-service/internal/modules/rbac"
	"github.com/bengobox/subscription-service/internal/modules/subscriptions"
	"github.com/bengobox/subscription-service/internal/modules/tenant"
	"github.com/bengobox/subscription-service/internal/modules/tenantmerge"
	"github.com/bengobox/subscription-service/internal/platform/database"
	"github.com/bengobox/subscription-service/internal/platform/events"
	"github.com/bengobox/subscription-service/internal/shared/logger"
)

type App struct {
	cfg                  *config.Config
	log                  *zap.Logger
	httpServer           *http.Server
	db                   *pgxpool.Pool
	cache                *redis.Client
	events               *nats.Conn
	orm                  *ent.Client
	outboxPublisher      *eventslib.Publisher
	outletConsumer       *consumers.OutletCreatedConsumer
	usageConsumer        *consumers.UsageConsumer
	paymentConsumer      *consumers.TreasuryPaymentConsumer
	appPromotionConsumer *consumers.AppPromotionConsumer
	mergeConsumer        *consumers.TenantMergeConsumer
	subscriptionSvc      *subscriptions.Service
	treasuryClient       *serviceclient.Client
	invoiceSvc           *billing.InvoiceService
	overageSvc           *billing.OverageService
	creditsSvc           *credits.Service
	agreementSvc         *agreements.Service
	idemStore           *eventslib.IdempotencyStore // nil when its schema could not be ensured
}

// tenantExportHandler serves auth-api's SSO tenant backups (httpware/tenantexport). Nil without an
// INTERNAL_SERVICE_KEY, so the export is never reachable unauthenticated.
func tenantExportHandler(db *sql.DB, internalKey string) http.Handler {
	if internalKey == "" {
		return nil
	}
	return tenantexport.Handler(db, tenantexport.Options{Service: "subscriptions", InternalKey: internalKey})
}

func New(ctx context.Context) (*App, error) {
	cfg, err := config.Load()
	if err != nil {
		return nil, err
	}

	log, err := logger.New(cfg.App.Env)
	if err != nil {
		return nil, fmt.Errorf("logger init: %w", err)
	}

	dbPool, err := database.NewPool(ctx, cfg.Postgres)
	if err != nil {
		return nil, fmt.Errorf("postgres init: %w", err)
	}

	// Shared constructor: pool and 500ms timeouts. A failed ping is logged, not fatal; the
	// client reconnects on its own.
	redisClient, redisErr := sharedcache.NewRedis(ctx, sharedcache.RedisConfig{
		Addr: cfg.Redis.Addr, Username: cfg.Redis.Username, Password: cfg.Redis.Password, DB: cfg.Redis.DB,
	})
	if redisErr != nil {
		log.Warn("redis not reachable at startup", zap.Error(redisErr))
	}
	// Scheduled jobs (renewals, invoices, dunning, reminders) run once per period fleet-wide.
	sharedcache.SetLeaseClient(redisClient)

	natsConn, err := events.Connect(cfg.Events)
	if natsConn != nil {
		// Drop revoked/rotated API keys from every validator on this pod at once.
		_ = eventslib.NewBroadcaster(log, natsConn, "auth").Subscribe("apikey.changed", func(m eventslib.BroadcastMessage) {
			authclient.InvalidateAPIKeyHash(string(m.Data))
		})
	}
	if err != nil {
		log.Warn("event bus connection failed", zap.Error(err))
	}

	healthHandler := handlers.NewHealthHandler(log, dbPool, redisClient, natsConn)

	// Initialize Ent ORM client
	sqlDB, err := sql.Open("pgx", cfg.Postgres.URL)
	if err != nil {
		return nil, fmt.Errorf("ent driver init: %w", err)
	}
	sqlDB.SetMaxOpenConns(cfg.Postgres.MaxOpenConns)
	sqlDB.SetMaxIdleConns(cfg.Postgres.MaxIdleConns)
	sqlDB.SetConnMaxLifetime(cfg.Postgres.ConnMaxLifetime)
	sqlDB.SetConnMaxIdleTime(1 * time.Minute)

	drv := entsql.OpenDB(dialect.Postgres, sqlDB)
	ormClient := ent.NewClient(ent.Driver(drv))
	if cfg.Postgres.RunMigrations {
		if err := ormClient.Schema.Create(ctx,
			schema.WithDir(migrate.Dir),
		); err != nil {
			return nil, fmt.Errorf("ent schema create: %w", err)
		}
		if err := migrate.DropLegacyIndexes(ctx, sqlDB); err != nil {
			return nil, fmt.Errorf("drop legacy indexes: %w", err)
		}
		if err := migrate.MoveWhatsAppToCategories(ctx, sqlDB); err != nil {
			return nil, fmt.Errorf("whatsapp category move: %w", err)
		}
		if err := migrate.MovePurchaseRetriesToTable(ctx, sqlDB); err != nil {
			return nil, err
		}
		if err := migrate.KeepPlanAgreements(ctx, sqlDB); err != nil {
			return nil, err
		}
		log.Info("versioned migrations completed - run 'go run cmd/seed/main.go' to seed initial data (idempotent)")
	}

	// Sync platform owner tenant
	tenantSyncer := tenant.NewSyncer(ormClient, cfg.Services.AuthAPI).WithDB(sqlDB)
	if _, err := tenantSyncer.SyncTenant(ctx, "codevertex"); err != nil {
		log.Warn("failed to sync platform owner", zap.Error(err))
	}

	// Initialize Treasury service client
	treasuryCfg := serviceclient.DefaultConfig(cfg.Services.TreasuryAPI, "treasury-api", log)
	treasuryClient := serviceclient.New(treasuryCfg)

	// Initialize isp-billing service client (exact active PPPoE count for ISP usage billing).
	ispBillingCfg := serviceclient.DefaultConfig(cfg.Services.ISPBillingAPI, "isp-billing-backend", log)
	ispBillingClient := serviceclient.New(ispBillingCfg)

	// Initialize email-provisioner service client (cluster-internal only, no Ingress). Calls carry
	// X-API-Key (INTERNAL_SERVICE_KEY) per request, see EmailLicenseHandler.provisionerHeaders.
	// subscriptions-api never talks to Stalwart's own JMAP API directly; email-provisioner is the
	// sole JMAP speaker, per plan Part 1.3.
	emailProvisionerCfg := serviceclient.DefaultConfig(cfg.Services.EmailProvisionerAPI, "email-provisioner", log)
	emailProvisionerClient := serviceclient.New(emailProvisionerCfg)

	// Initialize auth-service JWT validator
	var authMiddleware *authclient.AuthMiddleware
	if cfg.Security.RequireJWT {
		authConfig := authclient.DefaultConfig(
			cfg.Security.JWKSURL,
			cfg.Security.Issuer,
			cfg.Security.Audience,
		)
		// For local Docker development, skip TLS verification when connecting to auth-service
		if strings.Contains(cfg.Security.JWKSURL, "auth.codevertex.local") ||
			strings.Contains(cfg.Security.JWKSURL, "host.docker.internal") {
			tr := &http.Transport{
				TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
			}
			authConfig.HTTPClient = &http.Client{
				Timeout:   10 * time.Second,
				Transport: tr,
			}
		}
		validator, err := authclient.NewValidator(authConfig)
		if err != nil {
			return nil, fmt.Errorf("auth validator init: %w", err)
		}

		// Add API key validator if database URL is provided
		var apiKeyValidator *authclient.APIKeyValidator
		if cfg.Security.APIKeyDBURL != "" {
			apiKeyHTTPClient := &http.Client{Timeout: 10 * time.Second}
			if strings.Contains(cfg.Security.APIKeyDBURL, "auth.codevertex.local") ||
				strings.Contains(cfg.Security.APIKeyDBURL, "host.docker.internal") {
				tr := &http.Transport{
					TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
				}
				apiKeyHTTPClient = &http.Client{
					Timeout:   10 * time.Second,
					Transport: tr,
				}
			}
			apiKeyValidator = authclient.NewAPIKeyValidator(cfg.Security.APIKeyDBURL, apiKeyHTTPClient)
			authMiddleware = authclient.NewAuthMiddlewareWithAPIKey(validator, apiKeyValidator)
		} else {
			authMiddleware = authclient.NewAuthMiddleware(validator)
		}
	}

	// Initialize cache helper for read-heavy queries
	cacheAside := sharedcache.New(redisClient, log)

	// Initialize plans module (repository and handler)
	var planHandler *handlers.PlanHandler
	if ormClient != nil {
		planRepo := plans.NewEntRepository(ormClient)
		planService := plans.NewService(log, planRepo)
		planService.SetCache(cacheAside)
		planHandler = handlers.NewPlanHandler(log, planService)
	}

	// Ensure JetStream stream for subscription events
	if natsConn != nil {
		if err := events.EnsureStream(ctx, natsConn, cfg.Events); err != nil {
			log.Warn("failed to ensure subscription JetStream stream (non-fatal)", zap.Error(err))
		} else {
			log.Info("subscription JetStream stream ensured", zap.String("stream", cfg.Events.StreamName))
		}
	}

	// Initialize outbox publisher
	var outboxPublisher *eventslib.Publisher
	if natsConn != nil && dbPool != nil {
		js, err := natsConn.JetStream()
		if err != nil {
			log.Warn("failed to get jetstream context, outbox publisher disabled", zap.Error(err))
		} else {
			// Get underlying sql.DB for outbox repository
			sqlDB, err := sql.Open("pgx", cfg.Postgres.URL)
			if err == nil {
				outboxRepo := eventslib.NewSQLOutboxRepository(sqlDB)
				pubCfg := eventslib.DefaultPublisherConfig(js, outboxRepo, log)
				outboxPublisher = eventslib.NewPublisher(pubCfg)
				log.Info("outbox publisher initialized")
			} else {
				log.Warn("failed to create sql.DB for outbox, publisher disabled", zap.Error(err))
			}
		}
	}

	// tenant.purge (dormancy, a deleted tenant, a declined registration): delete every row this
	// service holds for the tenant, by the shared schema-driven purger.
	if natsConn != nil {
		if js, err := natsConn.JetStream(); err == nil {
			purger := &eventslib.TenantPurger{DB: sqlDB, Log: log.Named("tenant-purge"), Service: "subscriptions",
				// Accepted agreements are evidence of the contract and outlive the tenant; the
				// database refuses to delete them (migrate.KeepPlanAgreements).
				Skip: []string{"plan_agreements"}}
			if err := purger.Subscribe(js); err != nil {
				log.Warn("tenant purge consumer not started", zap.Error(err))
			}
		}
	}

	// Create subscription service. The platform tenant id is parsed once here so the
	// service can exempt the platform owner (alongside the demo/codevertex slugs) from
	// ever owning a subscription record.
	platformTenantID, _ := uuid.Parse(cfg.Services.PlatformTenantID)
	subscriptionSvc := subscriptions.New(ormClient, log, treasuryClient, cfg.Services.TreasuryAPIKey, platformTenantID)

	// auth.user.created consumer — auto-assigns an available EmailLicense on
	// user creation, per plan Part 3E (belongs with the licensing business
	// logic, not email-provisioner's dumb bridge).
	if natsConn != nil {
		if err := subscriptionSvc.SubscribeAuthEvents(natsConn); err != nil {
			log.Warn("failed to subscribe to auth.user.created (non-fatal)", zap.Error(err))
		}
	}

	// Feature gate handler with Redis caching (constructed first — injected into mutation handlers)
	featureHandler := handlers.NewFeatureHandler(log, subscriptionSvc, redisClient)

	// Overage accrual service — shared by the usage + subscription handlers for pending-overage reads.
	overageSvc := billing.NewOverageService(log, ormClient)

	// Subscription, addon, and platform handlers (featureHandler injected for cache invalidation)
	subscriptionHandler := handlers.NewSubscriptionHandler(log, ormClient, dbPool, subscriptionSvc, featureHandler, overageSvc)

	// Usage tracking handler (raw SQL — requires UsageEvent Ent schema codegen to create table)
	usageHandler := handlers.NewUsageHandler(log, dbPool, ormClient, redisClient, overageSvc).WithServiceKey(cfg.Security.APIKey).WithSeats(subscriptionSvc)

	// Service charge plan handler
	serviceChargeHandler := handlers.NewServiceChargeHandler(log, ormClient)

	// Billing and platform admin handlers
	billingHandler := handlers.NewBillingHandler(log, ormClient, treasuryClient, cfg.Services.TreasuryAPIKey, cfg.Services.MarketflowAPI, cfg.Services.PlatformTenantID).
		WithPublicTreasuryURLs(cfg.Services.TreasuryUI, cfg.Services.TreasuryPublicAPI)
	platformHandler := handlers.NewPlatformHandler(log, ormClient, featureHandler)
	platformHandler.WithSubscriptionService(subscriptionSvc)
	platformHandler.WithTenantSyncer(tenantSyncer)

	// Tenant self-service app activation (distinct from platformHandler's admin-only
	// product endpoints — see product_activation.go doc comment).
	productActivationHandler := handlers.NewProductActivationHandler(log, subscriptionSvc)

	// Subscription invoice service (platform→tenant invoices via treasury S2S) — shared by
	// the 7-day invoice job, grace events, and the manual platform-owner endpoints.
	invoiceSvc := billing.NewInvoiceService(log, ormClient, subscriptionSvc, treasuryClient, ispBillingClient, cfg.Services.TreasuryAPIKey, cfg.Services.PlatformTenantID, cfg.Services.TreasuryUI, cfg.Services.TreasuryPublicAPI, cfg.Services.VATRate)
	platformHandler.WithInvoiceService(invoiceSvc)

	// Inbound webhook handler (Treasury payment callbacks)
	webhookHandler := handlers.NewWebhookHandler(log, ormClient, subscriptionSvc, cfg.Security.APIKey, featureHandler)

	// RBAC module
	rbacRepo := rbac.NewEntRepository(ormClient)
	rbacService := rbac.NewService(rbacRepo, log, tenantSyncer)
	rbacHandler := handlers.NewRBACHandler(log, rbacService, rbacRepo)

	// Custom addon handler (platform-admin managed recurring/one-time charges)
	customAddonHandler := handlers.NewCustomAddonHandler(log, ormClient)
	emailLicenseHandler := handlers.NewEmailLicenseHandler(log, ormClient, subscriptionSvc, emailProvisionerClient, cfg.Services.PlatformMailMXHost, cfg.Services.PlatformMailIP, cfg.Security.APIKey)

	// Coupon + credit wallet handler
	couponHandler := handlers.NewCouponHandler(log, ormClient)

	// Platform admin: per-tenant usage view + manual metric override
	usageAdminHandler := handlers.NewUsageAdminHandler(log, dbPool, ormClient, redisClient)

	// Platform admin: coupon CRUD
	couponAdminHandler := handlers.NewCouponAdminHandler(log, ormClient)

	// S2S effective rate-limit resolution — see internal/http/handlers/rate_limit.go.
	rateLimitHandler := handlers.NewRateLimitHandler(log, ormClient)

	// Prepaid API token wallet (S2S deduct/balance for treasury-api's external eTIMS API
	// middleware, + tenant-facing top-up/estimate) — see internal/http/handlers/token_wallet.go.
	tokenWalletHandler := handlers.NewTokenWalletHandler(log, ormClient, sqlDB, subscriptionSvc)

	// One credits engine for SMS, WhatsApp and AI credits: entitlement, bundles, tiers, overage.
	credits.TrialStarterCredits = int64(cfg.App.TrialStarterCredits)
	// Platform alerts and the copies of accepted agreements.
	authAPIClient := serviceclient.New(serviceclient.DefaultConfig(cfg.Services.AuthAPI, "auth-api", log))
	notificationsClient := serviceclient.New(serviceclient.DefaultConfig(cfg.Services.NotificationsAPI, "notifications-api", log))
	creditsSvc := credits.New(log, ormClient, billing.NewTokenWalletService(log, ormClient, sqlDB), subscriptionSvc).
		// VAT on credit purchases only when the platform charges it (treasury tax profile).
		WithVAT(invoiceSvc.PlatformVATRate).
		WithPurchaseAlert(credits.NewPurchaseAlert(authAPIClient, notificationsClient, cfg.Services.TreasuryAPIKey, log))

	agreementSvc := agreements.New(ormClient, sqlDB, subscriptionSvc, agreements.Options{
		Provider: cfg.Provider, PlatformTenantID: platformTenantID, UIBaseURL: cfg.Services.SubscriptionsUI,
		Auth: authAPIClient, Notifications: notificationsClient, InternalKey: cfg.Services.TreasuryAPIKey,
	}, log)
	agreementHandler := handlers.NewAgreementHandler(log, agreementSvc, subscriptionSvc)
	subscriptionSvc.SetAddonResolver(creditsSvc.AddonResolver())
	// notifications-api's provider health moves the SMS credits switch (credits/channel_health.go).
	if natsConn != nil {
		if err := creditsSvc.SubscribeChannelHealth(natsConn); err != nil {
			log.Warn("failed to subscribe to notifications.channel.health (non-fatal)", zap.Error(err))
		}
	}
	subscriptionSvc.SetUIBaseURL(cfg.Services.SubscriptionsUI)
	subscriptionSvc.SetEmailLicensePolicy(subscriptions.EmailLicensePolicyFromDays(
		cfg.EmailLicense.RenewLeadDays, cfg.EmailLicense.GraceDays, cfg.EmailLicense.SuspendDays))
	billing.SetBuyCreditsBase(cfg.Services.SubscriptionsUI)
	// A plan change scheduled (or cancelled) after the renewal invoice went out bills or voids
	// the price difference on a separate plan-change invoice.
	subscriptionSvc.SetRenewalInvoiceReissuer(func(ctx context.Context, tenantID uuid.UUID) {
		if err := invoiceSvc.ReconcileOpenRenewalInvoice(ctx, tenantID); err != nil {
			log.Warn("plan change: open renewal invoice not reconciled", zap.String("tenant_id", tenantID.String()), zap.Error(err))
		}
	})
	// Included credits follow the plan in force (owner, 2026-11-14): an upgrade tops the
	// allowance up now, a downgrade lowers it when it takes effect.
	subscriptionSvc.SetPlanAppliedHook(func(ctx context.Context, sub *ent.TenantSubscription, from, to *ent.SubscriptionPlan) {
		if err := creditsSvc.SyncPlanAllowance(ctx, sub, from, to); err != nil {
			log.Warn("plan change: included allowance not moved", zap.String("tenant_id", sub.TenantID.String()), zap.Error(err))
		}
	})
	// An upgrade applied at once bills the rest of the period at the difference.
	subscriptionSvc.SetUpgradeInvoicer(func(ctx context.Context, sub *ent.TenantSubscription, from, to *ent.SubscriptionPlan, charge subscriptions.ProratedCharge) {
		go func() {
			ictx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			if err := invoiceSvc.InvoiceProratedUpgrade(ictx, sub.TenantID, from, to, charge); err != nil {
				log.Warn("upgrade: prorated invoice not raised", zap.String("tenant_id", sub.TenantID.String()), zap.Error(err))
			}
		}()
	})
	// An add-on taken mid-period bills the prorated rest of the period on its own invoice. It runs
	// in the request (bounded by the caller's timeout) so the response can carry the payment.
	subscriptionSvc.SetAddOnInvoicer(func(ctx context.Context, sub *ent.TenantSubscription, bill subscriptions.AddOnBill) (*subscriptions.AddOnPayment, error) {
		return invoiceSvc.InvoiceAddOn(ctx, sub, bill)
	})
	creditsHandler := handlers.NewCreditsHandler(log, creditsSvc, cfg.Security.APIKey)

	// Offline edition licences: off until LICENCE_SIGNING_KEY is set.
	licenceSvc, err := licences.New(licences.Config{
		SigningKey: cfg.Licence.SigningKey, KeyID: cfg.Licence.KeyID,
		GraceDays: cfg.Licence.GraceDays, RefreshHours: cfg.Licence.RefreshHours,
	}, subscriptionSvc, licences.NewEntStore(ormClient))
	if err != nil {
		return nil, fmt.Errorf("licences: %w", err)
	}
	licenceHandler := handlers.NewLicenceHandler(log, licenceSvc)

	// Feature catalog handler (platform-wide feature/limit registry for the plan builder)
	var featureCatalogHandler *handlers.FeatureCatalogHandler
	if ormClient != nil {
		featureCatalogHandler = handlers.NewFeatureCatalogHandler(log, ormClient)
	}

	// Tenant backups are made from the SSO client area (auth-api collects this service's
	// /api/v1/s2s/tenant-export); the platform pg_dumpall covers disaster recovery.

	httpRouter := router.New(log, healthHandler, planHandler, subscriptionHandler, featureHandler, usageHandler, serviceChargeHandler, billingHandler, platformHandler, rbacHandler, webhookHandler, customAddonHandler, couponHandler, usageAdminHandler, couponAdminHandler, featureCatalogHandler, productActivationHandler, emailLicenseHandler, rateLimitHandler, tokenWalletHandler, creditsHandler, licenceHandler, agreementHandler, cfg.Security.APIKey, authMiddleware, cfg.HTTP.AllowedOrigins, tenantSyncer,
		tenantExportHandler(sqlDB, cfg.Security.APIKey))

	httpServer := &http.Server{
		Addr:              fmt.Sprintf("%s:%d", cfg.HTTP.Host, cfg.HTTP.Port),
		Handler:           httpRouter,
		ReadTimeout:       cfg.HTTP.ReadTimeout,
		ReadHeaderTimeout: 5 * time.Second,
		WriteTimeout:      cfg.HTTP.WriteTimeout,
		IdleTimeout:       cfg.HTTP.IdleTimeout,
	}

	paymentConsumer := consumers.NewTreasuryPaymentConsumer(log, ormClient, sqlDB)
	paymentConsumer.SetSubscriptionService(subscriptionSvc)
	paymentConsumer.SetCredits(creditsSvc)

	// Usage consumer with per-event idempotency so JetStream redeliveries don't double-count
	// rolling usage metrics. Schema-ensure is best-effort: on failure metering still runs
	// (fail-open) rather than blocking billable event ingestion.
	usageConsumer := consumers.NewUsageConsumer(log, dbPool, ormClient, redisClient)
	idemStore := eventslib.NewIdempotencyStore(sqlDB)
	if err := idemStore.EnsureSchema(context.Background()); err != nil {
		log.Warn("usage idempotency schema ensure failed; metering will run without dedup", zap.Error(err))
		idemStore = nil
	} else {
		usageConsumer.SetIdempotency(idemStore)
		// Payment consumer too: RenewSubscription period-stacking + loyalty credits
		// must not double-apply on JetStream redelivery.
		paymentConsumer.SetIdempotency(idemStore)
	}

	// auth-api's tenant merge: this service's step moves the merged business's billing records.
	mergeSvc := tenantmerge.New(sqlDB, subscriptionSvc, billing.NewTokenWalletService(log, ormClient, sqlDB),
		billing.NewCreditService(log, ormClient), log)

	return &App{
		cfg:                  cfg,
		log:                  log,
		httpServer:           httpServer,
		db:                   dbPool,
		cache:                redisClient,
		events:               natsConn,
		orm:                  ormClient,
		outboxPublisher:      outboxPublisher,
		outletConsumer:       consumers.NewOutletCreatedConsumer(log, subscriptionSvc),
		usageConsumer:        usageConsumer,
		paymentConsumer:      paymentConsumer,
		appPromotionConsumer: consumers.NewAppPromotionConsumer(log, billing.NewTokenWalletService(log, ormClient, sqlDB)),
		mergeConsumer:        consumers.NewTenantMergeConsumer(log, mergeSvc),
		subscriptionSvc:      subscriptionSvc,
		treasuryClient:       treasuryClient,
		invoiceSvc:           invoiceSvc,
		overageSvc:           overageSvc,
		creditsSvc:           creditsSvc,
		agreementSvc:         agreementSvc,
		idemStore:            idemStore,
	}, nil
}

func (a *App) Run(ctx context.Context) error {
	// Start outbox publisher worker
	if a.outboxPublisher != nil {
		go func() {
			if err := a.outboxPublisher.Start(ctx); err != nil {
				a.log.Error("outbox publisher failed", zap.Error(err))
			}
		}()
		a.log.Info("outbox publisher started")
	}

	// Start renewal and expiry background jobs
	if a.orm != nil && a.subscriptionSvc != nil {
		go jobs.StartRenewalJob(ctx, a.log, a.orm, a.subscriptionSvc, a.invoiceSvc)
		a.log.Info("subscription renewal and expiry jobs started")
	}

	// Start dunning job — retries payment for SUSPENDED subscriptions on days 1, 3, 7
	if a.orm != nil && a.subscriptionSvc != nil {
		go billing.StartDunningJob(ctx, a.log, a.orm, a.subscriptionSvc, a.invoiceSvc)
		a.log.Info("dunning job started")
	}

	// Start subscription invoice job (generates + emails invoices ~7 days before expiry)
	if a.orm != nil && a.invoiceSvc != nil {
		go jobs.StartInvoiceJob(ctx, a.log, a.orm, a.invoiceSvc)
		a.log.Info("subscription invoice job started")
	}

	// Start the plan schedule job (upgrade trial reminders and ends, scheduled plan changes)
	if a.subscriptionSvc != nil {
		go jobs.StartPlanScheduleJob(ctx, a.log, a.subscriptionSvc)
		a.log.Info("plan schedule job started")
	}

	// Start the agreement mail job (copies of accepted plan agreements that failed to send)
	if a.agreementSvc != nil {
		go jobs.StartAgreementMailJob(ctx, a.log, a.agreementSvc)
		a.log.Info("agreement mail job started")
	}

	// Start grace reminder job (daily countdown emails while in the grace window)
	if a.orm != nil && a.subscriptionSvc != nil {
		go jobs.StartGraceReminderJob(ctx, a.log, a.orm, a.subscriptionSvc)
		a.log.Info("grace reminder job started")
	}

	// Start annual support-fee jobs (enrollment, T-7 invoicing, overdue/grace transition,
	// grace reminders) for perpetual/one-time-license tenants (e.g. boi-enterprises, mccl).
	if a.orm != nil && a.subscriptionSvc != nil {
		go jobs.StartSupportFeeJob(ctx, a.log, a.orm, a.subscriptionSvc, a.invoiceSvc)
		a.log.Info("support fee jobs started")
	}

	// Start dormancy job (daily: flag >60d-idle accounts, 7-day grace, then suspend + queue purge)
	if a.orm != nil && a.subscriptionSvc != nil {
		go jobs.StartDormancyJob(ctx, a.log, a.orm, a.subscriptionSvc)
		a.log.Info("dormancy job started")
	}

	// Start email-license expiry job (daily: transitions any EmailLicense past its expires_at to EXPIRED)
	if a.subscriptionSvc != nil {
		go jobs.StartEmailLicenseExpiryJob(ctx, a.log, a.subscriptionSvc, a.cache)
		a.log.Info("email license expiry job started")
	}

	// Start daily overage-calculation job (accumulates metered-overage charges for renewal invoices)
	if a.orm != nil && a.overageSvc != nil {
		go jobs.StartOverageJob(ctx, a.log, a.overageSvc)
		a.log.Info("overage job started")
	}

	// Start the credits job (monthly allowance refill for WhatsApp tiers and plan AI credits)
	if a.orm != nil && a.creditsSvc != nil {
		jobs.StartCreditsJob(ctx, a.log, a.creditsSvc)
		// Paid credit purchases whose grant failed are retried with backoff, then marked failed.
		jobs.StartPurchaseReconcileJob(ctx, a.log, a.creditsSvc)
	}

	// Start the daily idempotency ledger prune (claims older than 30 days)
	if a.idemStore != nil {
		jobs.StartProcessedEventsPruneJob(ctx, a.log, a.idemStore)
	}

	// Start auth.app.promoted_to_production consumer (the app's token wallet).
	if a.appPromotionConsumer != nil && a.events != nil {
		js, err := a.events.JetStream()
		if err != nil {
			a.log.Warn("jetstream unavailable, app promotion consumer not started", zap.Error(err))
		} else {
			go func() {
				if err := a.appPromotionConsumer.Start(ctx, js); err != nil {
					a.log.Error("app promotion consumer stopped", zap.Error(err))
				}
			}()
			a.log.Info("app.promoted_to_production consumer started")
		}
	}

	// Start auth.outlet.created consumer for multi-use-case auto-provisioning (a tenant's
	// new outlet unlocks its PowerSuite family automatically when their existing plan already
	// covers a different family — see subscriptions.Service.MaybeProvisionUseCaseFamily).
	if a.outletConsumer != nil && a.events != nil {
		js, err := a.events.JetStream()
		if err != nil {
			a.log.Warn("jetstream unavailable, outlet consumer not started", zap.Error(err))
		} else {
			go func() {
				if err := a.outletConsumer.Start(ctx, js); err != nil {
					a.log.Error("outlet consumer stopped", zap.Error(err))
				}
			}()
			a.log.Info("outlet.created consumer started")

			// auth-api's tenant merge asks each service to move its part (auth-api
			// docs/integrations.md, "Merge events").
			go func() {
				if err := a.mergeConsumer.Start(ctx, js); err != nil {
					a.log.Error("tenant merge consumer stopped", zap.Error(err))
				}
			}()
		}
	}

	// Start usage event consumers (ordering, pos, inventory, etc. → usage_events table)
	if a.usageConsumer != nil && a.events != nil {
		js, err := a.events.JetStream()
		if err != nil {
			a.log.Warn("jetstream unavailable, usage consumer not started", zap.Error(err))
		} else {
			go func() {
				if err := a.usageConsumer.Start(ctx, js); err != nil {
					a.log.Error("usage consumer stopped", zap.Error(err))
				}
			}()
			a.log.Info("usage event consumer started")
		}
	}

	// Start treasury payment consumer (stores Paystack auth_code for auto-renewal)
	if a.paymentConsumer != nil && a.events != nil {
		js, err := a.events.JetStream()
		if err != nil {
			a.log.Warn("jetstream unavailable, treasury payment consumer not started", zap.Error(err))
		} else {
			go func() {
				if err := a.paymentConsumer.Start(ctx, js); err != nil {
					a.log.Error("treasury payment consumer stopped", zap.Error(err))
				}
			}()
			a.log.Info("treasury payment consumer started")
		}
	}

	errCh := make(chan error, 1)
	a.log.Info("subscription service starting", zap.String("addr", a.httpServer.Addr))
	go func() {
		errCh <- a.httpServer.ListenAndServe()
	}()

	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		if err := a.httpServer.Shutdown(shutdownCtx); err != nil {
			return fmt.Errorf("http shutdown: %w", err)
		}

		return nil
	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return fmt.Errorf("http server error: %w", err)
	}
}

func (a *App) Close() {
	if a.events != nil {
		if err := a.events.Drain(); err != nil {
			a.log.Warn("nats drain failed", zap.Error(err))
		}
		a.events.Close()
	}

	if a.cache != nil {
		if err := a.cache.Close(); err != nil {
			a.log.Warn("redis close failed", zap.Error(err))
		}
	}

	if a.db != nil {
		a.db.Close()
	}

	if a.orm != nil {
		if err := a.orm.Close(); err != nil {
			a.log.Warn("ent client close failed", zap.Error(err))
		}
	}

	_ = a.log.Sync()
}
