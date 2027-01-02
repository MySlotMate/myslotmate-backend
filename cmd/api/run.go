package main

import (
	"context"
	"database/sql"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	awscfg "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/google/uuid"

	"myslotmate-backend/internal/config"
	"myslotmate-backend/internal/controller"
	"myslotmate-backend/internal/db"
	cfgfirebase "myslotmate-backend/internal/firebase"
	"myslotmate-backend/internal/lib/event"
	"myslotmate-backend/internal/lib/identity"
	"myslotmate-backend/internal/lib/messagecentral"
	"myslotmate-backend/internal/lib/notification"
	"myslotmate-backend/internal/lib/payment"
	"myslotmate-backend/internal/lib/payout"
	"myslotmate-backend/internal/lib/rag"
	"myslotmate-backend/internal/lib/realtime"
	"myslotmate-backend/internal/lib/storage"
	"myslotmate-backend/internal/lib/worker"
	"myslotmate-backend/internal/models"
	"myslotmate-backend/internal/repository"
	"myslotmate-backend/internal/server"
	"myslotmate-backend/internal/service"
)

func main() {
	cfg, err := config.Load()
	if err != nil {
		log.Fatalf("failed to load config: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Singleton Pattern: Database Connection
	dbConn, err := db.Open(cfg.Database.URL)
	if err != nil {
		log.Fatalf("failed to connect to database: %v", err)
	}
	defer dbConn.Close()

	// Pool tuning: keep connections warm. Opening a connection to a remote DB
	// (Supabase) costs ~1.5–2s, so without this every request can re-dial and
	// stack those handshakes into multi-second latency.
	db.ConfigurePool(dbConn)

	if err := dbConn.PingContext(ctx); err != nil {
		log.Printf("Warning: failed to ping database (is it running?): %v", err)
	} else {
		db.WarmPool(ctx, dbConn, 5)
		log.Println("✓ Database connection pool warmed")
	}

	// Observer Pattern: Event Dispatcher (Singleton)
	dispatcher := event.GetDispatcher()

	socketService, err := realtime.NewSocketService()
	if err != nil {
		log.Printf("Warning: failed to initialize socket service: %v", err)
	} else {
		socketService.Start()
		defer socketService.Close()
	}

	// Executor Pattern: Worker Pool
	workerPool := worker.NewWorkerPool(5, 100)
	workerPool.Start()
	defer workerPool.Stop(context.Background())

	fbApp, err := cfgfirebase.NewApp(ctx, cfgfirebase.Config{
		CredentialsFile: cfg.Firebase.CredentialsFile,
		ProjectID:       cfg.Firebase.ProjectID,
	})
	if err != nil {
		log.Fatalf("failed to initialize firebase app: %v", err)
	}

	// Upload service backed by AWS S3 (nil-safe if bucket not configured)
	var uploadService *storage.UploadService
	if cfg.S3.Bucket != "" && cfg.S3.AccessKey != "" && cfg.S3.SecretKey != "" {
		awsCfg, err := awscfg.LoadDefaultConfig(ctx,
			awscfg.WithRegion(cfg.S3.Region),
			awscfg.WithCredentialsProvider(credentials.NewStaticCredentialsProvider(
				cfg.S3.AccessKey, cfg.S3.SecretKey, "",
			)),
		)
		if err != nil {
			log.Fatalf("failed to load AWS config: %v", err)
		}
		s3Client := s3.NewFromConfig(awsCfg)
		uploadService = storage.NewUploadService(s3Client, cfg.S3.Bucket, cfg.S3.Region)
		models.SignPrivateURL = uploadService.SignPrivateURL
		log.Printf("✓ AWS S3 upload service enabled: bucket=%s, region=%s", cfg.S3.Bucket, cfg.S3.Region)
	} else {
		log.Println("✗ WARNING: AWS S3 not fully configured — file uploads DISABLED")
		log.Println("  Set these environment variables to enable uploads:")
		log.Println("    AWS_S3_BUCKET=your-bucket-name")
		log.Println("    AWS_S3_REGION=ap-south-1")
		log.Println("    AWS_ACCESS_KEY_ID=your-access-key")
		log.Println("    AWS_SECRET_ACCESS_KEY=your-secret-key")
	}

	// Repository Pattern: Data Layer
	userRepo := repository.NewUserRepository(dbConn)
	hostRepo := repository.NewHostRepository(dbConn)
	eventRepo := repository.NewEventRepository(dbConn)
	bookingRepo := repository.NewBookingRepository(dbConn)
	reviewRepo := repository.NewReviewRepository(dbConn)
	inboxRepo := repository.NewInboxRepository(dbConn)
	accountRepo := repository.NewAccountRepository(dbConn)
	paymentRepo := repository.NewPaymentRepository(dbConn)
	payoutRepo := repository.NewPayoutRepository(dbConn)
	cohostRepo := repository.NewCoHostRepository(dbConn)
	supportRepo := repository.NewSupportRepository(dbConn)
	savedExpRepo := repository.NewSavedExperienceRepository(dbConn)
	ledgerRepo := repository.NewTransactionLedgerRepository(dbConn)
	blogRepo := repository.NewBlogRepository(dbConn)
	marketingPageRepo := repository.NewMarketingPageRepository(dbConn)
	attributionRepo := repository.NewAttributionRepository(dbConn)
	// Promoter links: switched on by the admin (platform_settings "promoters").
	promoterService := service.NewPromoterService(dbConn, userRepo)
	experienceTemplateRepo := repository.NewExperienceTemplateRepository(dbConn)
	eventPriceTierRepo := repository.NewEventPriceTierRepository(dbConn)
	attendeeProfileRepo := repository.NewAttendeeProfileRepository(dbConn)
	bookingImportRepo := repository.NewBookingImportRepository(dbConn)
	couponRepo := repository.NewCouponRepository(dbConn)
	joinRequestRepo := repository.NewJoinRequestRepository(dbConn)
	passRepo := repository.NewPassRepository(dbConn)

	// Ensure platform account exists for fee tracking
	if err := ensurePlatformAccount(ctx, accountRepo); err != nil {
		log.Printf("Warning: failed to ensure platform account exists: %v", err)
	}

	// Strategy Pattern: Identity Provider
	aadharProvider := identity.NewSetuAadharProvider(identity.SetuConfig{
		BaseURL:           cfg.Setu.BaseURL,
		ClientID:          cfg.Setu.ClientID,
		ClientSecret:      cfg.Setu.ClientSecret,
		ProductInstanceID: cfg.Setu.ProductInstanceID,
	})
	log.Println("Using Setu Aadhar Provider")

	// Strategy Pattern: Payout Provider (Cashfree)
	cfClientID := cfg.Cashfree.ClientID
	cfClientSecret := cfg.Cashfree.ClientSecret
	if cfClientID == "" || cfClientSecret == "" {
		log.Println("Warning: Cashfree credentials not configured — payouts disabled (using dummy keys)")
		cfClientID = "cf_dummy_client_id"
		cfClientSecret = "cf_dummy_client_secret"
	}
	payoutProvider := payout.NewCashfreeProvider(payout.CashfreeConfig{
		BaseURL:       cfg.Cashfree.BaseURL,
		ClientID:      cfClientID,
		ClientSecret:  cfClientSecret,
		PublicKey:     cfg.Cashfree.PublicKey,
		WebhookSecret: cfg.Cashfree.WebhookSecret,
		APIVersion:    cfg.Cashfree.APIVersion,
	})
	if cfg.Cashfree.PublicKey == "" {
		log.Println("Warning: Cashfree public key is empty!")
	} else {
		log.Printf("[API] Cashfree provider initialized with public key (length=%d)\n", len(cfg.Cashfree.PublicKey))
	}
	log.Println("Using Cashfree Payout Provider")
	accountCipher, err := payout.NewAccountCipher(cfg.Cashfree.AccountEncryptionKey)
	if err != nil {
		log.Fatalf("payout encryption: %v", err)
	}
	if !accountCipher.HasKey() {
		log.Println("Warning: PAYOUT_ENCRYPTION_KEY is not set — bank accounts cannot be added, and payouts to encrypted ones are refused")
	}

	// Strategy Pattern: Payment Collection Provider (Razorpay Standard)
	rzpKeyID := cfg.Razorpay.KeyID
	rzpKeySecret := cfg.Razorpay.KeySecret
	if rzpKeyID == "" || rzpKeySecret == "" {
		log.Println("Warning: Razorpay credentials not configured — payment collection disabled (using dummy keys)")
		rzpKeyID = "rzp_test_dummy"
		rzpKeySecret = "dummy_secret"
	}
	paymentWebhookSecret := cfg.Razorpay.PaymentWebhookSecret
	if paymentWebhookSecret == "" {
		paymentWebhookSecret = cfg.Razorpay.WebhookSecret // fallback to shared secret
	}
	paymentProvider := payment.NewRazorpayProvider(payment.RazorpayConfig{
		KeyID:         rzpKeyID,
		KeySecret:     rzpKeySecret,
		WebhookSecret: paymentWebhookSecret,
	})
	log.Println("Using Razorpay Payment Collection Provider")

	// Initialize notification service
	notifService, err := initializeNotificationService(&cfg.Twilio, &cfg.SMTP, &cfg.Kapso, dbConn, cfg.FrontendBaseURL)
	if err != nil {
		log.Printf("Warning: failed to initialize notification service: %v", err)
	}

	// Initialize Message Central VerifyNow client for phone login OTP
	otpClient := messagecentral.NewClient(cfg.MessageCentral.CustomerID, cfg.MessageCentral.Password)

	userService := service.NewUserService(userRepo, hostRepo, savedExpRepo, accountRepo, paymentRepo, ledgerRepo, attendeeProfileRepo, workerPool, dispatcher, aadharProvider, paymentProvider, notifService, otpClient, cfg.AdminAuth.JWTSecret, fbApp.Auth)
	hostService := service.NewHostService(hostRepo, userRepo, eventRepo, bookingRepo, reviewRepo, payoutRepo, accountRepo, uploadService, dispatcher, notifService)
	bookingService := service.NewBookingService(dbConn, bookingRepo, eventRepo, accountRepo, paymentRepo, payoutRepo, hostRepo, userRepo, ledgerRepo, eventPriceTierRepo, attendeeProfileRepo, couponRepo, joinRequestRepo, passRepo, userService, dispatcher, notifService)
	service.SiteURL = cfg.FrontendBaseURL
	service.TeamEmail = cfg.AdminEmail
	upiService := service.NewUPIService(dbConn, userRepo, hostRepo, otpClient, cfg.AdminAuth.JWTSecret)
	eventService := service.NewEventService(eventRepo, bookingRepo, accountRepo, ledgerRepo, eventPriceTierRepo, attendeeProfileRepo, dispatcher, bookingService, hostRepo, upiService)
	joinRequestService := service.NewJoinRequestService(joinRequestRepo, eventRepo, attendeeProfileRepo, hostRepo, service.NewJoinRequestNotifier(notifService))
	reviewService := service.NewReviewService(reviewRepo, eventRepo, hostRepo, dispatcher)
	inboxService := service.NewInboxService(inboxRepo, eventRepo, socketService)
	supportService := service.NewSupportService(supportRepo)
	passService := service.NewPassService(dbConn, passRepo, eventRepo, accountRepo, paymentRepo, payoutRepo, hostRepo, ledgerRepo, bookingRepo, userRepo, bookingService, eventService, notifService, couponRepo, joinRequestRepo)
	payoutService := service.NewPayoutService(payoutRepo, accountRepo, paymentRepo, bookingRepo, hostRepo, ledgerRepo, cohostRepo, eventRepo, userRepo, payoutProvider, accountCipher, dispatcher, notifService, cfg.FrontendBaseURL)

	// Initialize reminder scheduler
	var reminderScheduler *notification.ReminderScheduler
	if notifService != nil {
		reminderScheduler = initializeReminderScheduler(dbConn, notifService, 5, 90)
		reminderScheduler.Start(5 * time.Minute)
	}

	// WhatsApp tickets the guest's browser never sent. Each is claimed in the
	// database first, so restarts and extra instances are safe.
	ticketStop := make(chan struct{})
	go func() {
		ticker := time.NewTicker(5 * time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
				if n, err := bookingService.SendMissedTickets(ctx); err != nil {
					log.Printf("[BOOKING] missed WhatsApp tickets: %v", err)
				} else if n > 0 {
					log.Printf("[BOOKING] missed WhatsApp tickets sent: %d", n)
				}
				cancel()
			case <-ticketStop:
				return
			}
		}
	}()

	// Monthly-pass expiry reminders: once an hour, message guests whose pass
	// ends within 5 days and still has sessions on it. Each pass is reminded
	// once (claimed in the database), so restarts and extra instances are safe.
	passReminderStop := make(chan struct{})
	go func() {
		ticker := time.NewTicker(time.Hour)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
				if n, err := passService.SendExpiryReminders(ctx); err != nil {
					log.Printf("[PASS] expiry reminders: %v", err)
				} else if n > 0 {
					log.Printf("[PASS] expiry reminders sent: %d", n)
				}
				cancel()
			case <-passReminderStop:
				return
			}
		}
	}()

	proService := service.NewProService(dbConn, userRepo, hostRepo, paymentProvider)
	proController := controller.NewProController(proService, userRepo, fbApp.Auth, cfg.AdminAuth.JWTSecret)
	profileController := controller.NewProfileController(hostService, eventRepo, repository.NewAlbumRepository(dbConn), repository.NewConnectionRepository(dbConn), userRepo, uploadService, fbApp.Auth, cfg.AdminAuth.JWTSecret)
	userController := controller.NewUserController(userService, fbApp.Auth, cfg.AdminAuth.JWTSecret).WithProfile(profileController)
	hostController := controller.NewHostController(hostService).WithProfile(profileController)
	eventController := controller.NewEventController(eventService).
		WithAuth(userRepo, hostRepo, fbApp.Auth, cfg.AdminAuth.JWTSecret).
		WithAdminEmail(cfg.AdminEmail).
		WithGalleryNotifier(controller.NewGalleryNotifier(dbConn, notifService, cfg.FrontendBaseURL)).
		WithAttention(repository.NewAttentionRepository(dbConn)).
		WithPro(proService)
	bookingController := controller.NewBookingController(bookingService).
		WithAuth(userRepo, hostRepo, eventRepo, fbApp.Auth, cfg.AdminAuth.JWTSecret, cfg.AdminEmail).
		WithAttribution(attributionRepo).
		WithPromoters(promoterService)
	passController := controller.NewPassController(passService, userRepo, hostRepo, fbApp.Auth, cfg.AdminAuth.JWTSecret)
	couponController := controller.NewCouponController(couponRepo, bookingService, eventRepo, userRepo, hostRepo, fbApp.Auth, cfg.AdminEmail, cfg.AdminAuth.JWTSecret).WithPro(proService)
	joinRequestController := controller.NewJoinRequestController(joinRequestService, userRepo, hostRepo, fbApp.Auth, cfg.AdminEmail, cfg.AdminAuth.JWTSecret)
	walkInService := service.NewWalkInService(userRepo, bookingRepo, eventRepo, eventPriceTierRepo, attendeeProfileRepo, userService, bookingService)
	walkInController := controller.NewWalkInController(walkInService, userRepo, hostRepo, fbApp.Auth, cfg.AdminEmail, cfg.AdminAuth.JWTSecret)
	bookingImportService := service.NewBookingImportService(bookingImportRepo, eventRepo, eventPriceTierRepo, walkInService, bookingService, workerPool)
	bookingImportController := controller.NewBookingImportController(bookingImportService, userRepo, hostRepo, fbApp.Auth, cfg.AdminAuth.JWTSecret).WithPro(proService)
	// Re-drive imports a previous process left mid-flight — the worker pool is
	// in-memory, so a PM2/Render restart otherwise strands them at 'processing'
	// with rows still pending.
	bookingImportService.ResumeInterrupted(context.Background())
	reviewController := controller.NewReviewController(reviewService)
	inboxController := controller.NewInboxController(inboxService)
	payoutController := controller.NewPayoutController(payoutService, userRepo, hostRepo, fbApp.Auth, cfg.AdminAuth.JWTSecret).WithPro(proService)
	hostController.WithHostRoutes(payoutController)

	// Event Boost: host requests, admin proposals, commission while live.
	boostService := service.NewBoostService(dbConn, eventRepo, eventPriceTierRepo, hostRepo, userRepo, eventService,
		newBoostMailer(cfg, notifService), cfg.AdminEmail, cfg.FrontendBaseURL)
	go boostService.RunAutoEnd(ctx, 15*time.Minute)
	go bookingService.RunUPITimers(ctx)
	boostController := controller.NewBoostController(boostService, userRepo, fbApp.Auth, cfg.AdminAuth.JWTSecret, cfg.AdminEmail)
	promoterController := controller.NewPromoterController(promoterService, userRepo, hostRepo, fbApp.Auth, cfg.AdminAuth.JWTSecret, cfg.AdminEmail)
	hostController.WithHostRoutes(promoterController)
	hostController.WithHostRoutes(boostController).WithPremium(boostService.IsPremium)
	webhookController := controller.NewWebhookController(payoutService, userService, payoutProvider, paymentProvider).WithBoost(boostService).WithPro(proService).
		WithKapso(repository.NewWhatsappMessageRepository(dbConn), cfg.Kapso.WebhookSecret)
	supportController := controller.NewSupportController(supportService, uploadService)
	uploadController := controller.NewUploadController(uploadService).
		WithAuth(fbApp.Auth, cfg.AdminAuth.JWTSecret, cfg.AdminEmail)
	adminDirectoryRepo := repository.NewAdminDirectoryRepository(dbConn)
	adminController := controller.NewAdminController(hostService, payoutService, userService, adminDirectoryRepo, fbApp.Auth, cfg.AdminEmail, cfg.AdminAuth.JWTSecret)
	adminAuthController := controller.NewAdminAuthController(
		cfg.AdminAuth.Username,
		cfg.AdminAuth.Password,
		cfg.AdminAuth.JWTSecret,
		cfg.AdminAuth.TokenTTL,
	).WithMarketingLogin(cfg.AdminAuth.MarketingUsername, cfg.AdminAuth.MarketingPassword)
	adminDirectoryController := controller.NewAdminDirectoryController(
		adminDirectoryRepo,
		hostRepo,
		userRepo,
		bookingRepo,
		eventRepo,
		notifService,
		cfg.AdminAuth.JWTSecret,
		cfg.FrontendBaseURL,
	)
	adminDashboardController := controller.NewAdminDashboardController(adminDirectoryRepo, cfg.AdminAuth.JWTSecret)
	blogController := controller.NewBlogController(blogRepo, userRepo, fbApp.Auth, cfg.AdminEmail, cfg.AdminAuth.JWTSecret)
	marketingPageController := controller.NewMarketingPageController(marketingPageRepo, eventRepo, attributionRepo, fbApp.Auth, cfg.AdminEmail, cfg.AdminAuth.JWTSecret)
	experienceTemplateController := controller.NewExperienceTemplateController(experienceTemplateRepo)

	// Billing core: fee invoices and credit notes. PDFs are archived to S3 when
	// it is configured; otherwise they are rebuilt from the invoice row.
	var invoiceStore service.InvoiceStore
	if uploadService != nil {
		invoiceStore = uploadService
	}
	billingService := service.NewBillingService(repository.NewBillingRepository(dbConn), invoiceStore).WithDB(dbConn)
	// Paid-budget Boost: Razorpay for the budget, S3 for creatives and reports, budget invoices.
	var boostFiles service.BoostFiles
	if uploadService != nil {
		boostFiles = uploadService
	}
	boostService.WithPlan(paymentProvider, boostFiles, billingService)
	go billingService.RunArchiver(ctx, 5*time.Minute)
	go billingService.RunCommissionInvoicer(ctx, 6*time.Hour) // last month's Boost commission invoices
	// The booking confirmation email attaches the fee receipt.
	notification.BookingFeeReceipt = func(ctx context.Context, bookingID uuid.UUID) (*notification.Attachment, error) {
		name, pdf, err := billingService.BookingReceipt(ctx, bookingID)
		if err != nil || pdf == nil {
			return nil, err
		}
		return &notification.Attachment{Filename: name, ContentType: "application/pdf", Data: pdf}, nil
	}
	billingController := controller.NewBillingController(billingService, userRepo, fbApp.Auth, cfg.AdminAuth.JWTSecret, cfg.AdminEmail).
		WithEmail(notification.NewEmailService(&cfg.SMTP).SendEmailWithAttachments).
		WithHosts(hostRepo)

	// Initialize RAG components
	ragEngine := rag.NewRAGEngine(
		dbConn,
		cfg.Gemini.APIKey,
		cfg.Gemini.EmbeddingDimension,
		cfg.Pinecone.APIKey,
		cfg.Pinecone.Host,
		cfg.Pinecone.IndexName,
		10, // topK results
		20, // maxMemory messages
	)
	ragChatCtrl := controller.NewRAGChatController(ragEngine)

	// Initialize RAG Document components
	docStore := rag.NewDocumentStore(dbConn)
	ragDocCtrl := controller.NewRAGDocumentController(docStore)

	var teamEmail func(ctx context.Context, to, subject, htmlBody string) error
	if notifService != nil {
		teamEmail = notifService.SendCustomEmail
	}

	router := server.NewRouter(
		fbApp,
		socketService,
		userController,
		hostController,
		eventController,
		bookingController,
		passController,
		couponController,
		joinRequestController,
		walkInController,
		bookingImportController,
		reviewController,
		inboxController,
		payoutController,
		webhookController,
		supportController,
		uploadController,
		adminController,
		adminAuthController,
		adminDirectoryController,
		adminDashboardController,
		blogController,
		marketingPageController,
		experienceTemplateController,
		ragChatCtrl,
		ragDocCtrl,
		billingController,
		boostController,
		promoterController,
		proController,
		controller.NewUPIController(upiService, bookingService, proController, cfg.AdminEmail).WithFiles(uploadService),
		controller.NewHostEnquiryController(repository.NewHostEnquiryRepository(dbConn), fbApp.Auth, cfg.AdminEmail, cfg.AdminAuth.JWTSecret, teamEmail),
	)

	srv := &http.Server{
		Addr:         ":" + cfg.HTTPPort,
		Handler:      router,
		ReadTimeout:  15 * time.Second,
		WriteTimeout: 15 * time.Second,
		IdleTimeout:  60 * time.Second,
	}

	// Start server in background.
	go func() {
		log.Printf("HTTP server listening on :%s", cfg.HTTPPort)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("server error: %v", err)
		}
	}()

	go runAutoPayouts(ctx, payoutService)
	go runPayoutReconcile(ctx, payoutService)

	// Graceful shutdown on SIGINT/SIGTERM.
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	<-stop
	log.Println("shutting down server...")

	close(passReminderStop)
	close(ticketStop)

	// Stop reminder scheduler
	if reminderScheduler != nil {
		reminderScheduler.Stop()
	}

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer shutdownCancel()

	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Printf("graceful shutdown failed: %v", err)
	} else {
		log.Println("server stopped cleanly")
	}
}

// runAutoPayouts ticks hourly and fires the weekly host auto payout during the
// Tuesday IST window. Repeat ticks are no-ops (per-week idempotency key).
func runAutoPayouts(ctx context.Context, payoutService service.PayoutService) {
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			if !service.AutoPayoutDue(now) {
				continue
			}
			if err := payoutService.RunAutoPayouts(ctx, now); err != nil {
				log.Printf("auto payout run failed: %v", err)
			}
		}
	}
}

// payoutReconcileInterval: how often payouts stuck at 'processing' are checked
// against Cashfree. The payout webhook has never delivered (PAYOUT_RECONCILIATION_PLAN.md),
// so this poll is what actually moves payouts to completed/failed.
const payoutReconcileInterval = 15 * time.Minute

// runPayoutReconcile polls Cashfree for every stuck payout on a fixed interval
// and finalizes the terminal ones through the same path as the webhook. Safe
// alongside the webhook, the admin button and Node's read-time settle: the
// failed-payout reversal is keyed by a UNIQUE ledger idempotency key.
// ponytail: single-instance assumption (PM2 on Render); add pg_try_advisory_lock
// around a tick if the API ever runs more than one replica.
func runPayoutReconcile(ctx context.Context, payoutService service.PayoutService) {
	if os.Getenv("PAYOUT_RECONCILE_ENABLED") == "false" {
		log.Println("payout reconcile disabled (PAYOUT_RECONCILE_ENABLED=false)")
		return
	}
	ticker := time.NewTicker(payoutReconcileInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			tickCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
			if _, err := payoutService.ReconcilePendingPayouts(tickCtx); err != nil {
				log.Printf("payout reconcile failed: %v", err)
			}
			cancel()
		}
	}
}

// ensurePlatformAccount creates the platform account if it doesn't exist.
// This account tracks all platform fees collected from bookings.
func ensurePlatformAccount(ctx context.Context, accountRepo repository.AccountRepository) error {
	// Check if platform account exists
	platformAccount, err := accountRepo.GetByOwner(ctx, models.AccountOwnerPlatform, uuid.Nil)
	if err != nil {
		return err
	}

	// If it already exists, we're done
	if platformAccount != nil {
		log.Println("Platform account already exists")
		return nil
	}

	// Create platform account
	account := &models.Account{
		ID:           uuid.New(),
		OwnerType:    models.AccountOwnerPlatform,
		OwnerID:      uuid.Nil,
		BalanceCents: 0,
		CreatedAt:    time.Now(),
		UpdatedAt:    time.Now(),
	}

	if err := accountRepo.Create(ctx, account); err != nil {
		return err
	}

	log.Printf("✓ Platform account created: %s", account.ID)
	return nil
}

// initializeNotificationService creates and returns a fully configured notification service
func initializeNotificationService(
	twilioConfig *config.TwilioConfig,
	smtpConfig *config.SMTPConfig,
	kapsoConfig *config.KapsoConfig,
	db *sql.DB,
	frontendBaseURL string,
) (notification.NotificationService, error) {
	if (twilioConfig.AccountSID == "" || twilioConfig.AuthToken == "") && (kapsoConfig.APIKey == "" || kapsoConfig.PhoneNumberID == "") {
		log.Println("Warning: Neither Twilio nor Kapso credentials configured — notifications disabled")
		return nil, nil
	}

	// Create repositories
	bookingRepo := repository.NewBookingRepository(db)
	eventRepo := repository.NewEventRepository(db)
	userRepo := repository.NewUserRepository(db)

	// Create and return the Twilio notification service
	svc := notification.NewTwilioNotificationService(
		twilioConfig,
		smtpConfig,
		kapsoConfig,
		bookingRepo,
		eventRepo,
		userRepo,
		recordWhatsapp(repository.NewWhatsappMessageRepository(db)),
	)

	svc.FrontendBaseURL = frontendBaseURL
	log.Println("✓ Notification service initialized (Twilio with Email)")
	return svc, nil
}

// recordWhatsapp stores each WhatsApp send, so Kapso's later delivery report can
// be matched to it. Best effort: a message that can't be recorded still goes out.
func recordWhatsapp(repo repository.WhatsappMessageRepository) func(context.Context, notification.SendResult) {
	return func(ctx context.Context, r notification.SendResult) {
		if r.MessageID == "" && r.Err == nil {
			return
		}
		if err := repo.RecordSend(ctx, r.MessageID, r.Kind, r.BookingID, r.Err); err != nil {
			log.Printf("[WHATSAPP] record %s message: %v", r.Kind, err)
		}
	}
}

// initializeReminderScheduler creates and returns a configured reminder scheduler
func initializeReminderScheduler(
	db *sql.DB,
	notifService notification.NotificationService,
	checkIntervalMins int,
	reminderMinsBefore int,
) *notification.ReminderScheduler {
	// Create repositories
	bookingRepo := repository.NewBookingRepository(db)
	eventRepo := repository.NewEventRepository(db)
	userRepo := repository.NewUserRepository(db)

	// Create scheduler
	scheduler := notification.NewReminderScheduler(
		bookingRepo,
		eventRepo,
		userRepo,
		notifService,
		reminderMinsBefore,
	)

	log.Printf("✓ Reminder scheduler initialized (check every %d min, remind %d min before)", checkIntervalMins, reminderMinsBefore)
	return scheduler
}

// boostMailer sends Event Boost emails over SMTP and, when a template is
// configured, budget payment links on WhatsApp (Kapso).
type boostMailer struct {
	svc          *notification.EmailService
	kapso        *notification.KapsoClient
	template     string
	templateLang string
}

func (m boostMailer) BoostEmail(to, subject, htmlBody string) error {
	return m.svc.SendEmail(to, subject, htmlBody)
}

func (m boostMailer) BoostPaymentWhatsApp(ctx context.Context, phone string, params map[string]string) error {
	if m.kapso == nil || m.template == "" {
		return nil
	}
	var ps []notification.TemplateParameter
	for _, k := range []string{"name", "event_name", "amount", "link", "expires"} {
		ps = append(ps, notification.TemplateParameter{Type: "text", ParameterName: k, Text: params[k]})
	}
	return m.kapso.SendTemplateMessage(ctx, phone, m.template, m.templateLang,
		[]notification.TemplateComponent{{Type: "body", Parameters: ps}})
}

func newBoostMailer(cfg *config.Config, notif notification.NotificationService) boostMailer {
	m := boostMailer{svc: notification.NewEmailService(&cfg.SMTP), template: cfg.Kapso.BoostPaymentTemplateName,
		templateLang: cfg.Kapso.BoostPaymentTemplateLang}
	if notif != nil {
		m.kapso = notif.GetKapsoClient()
	}
	return m
}
