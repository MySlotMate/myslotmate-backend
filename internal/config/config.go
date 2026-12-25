package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/joho/godotenv"
)

type FirebaseConfig struct {
	CredentialsFile string
	ProjectID       string
}

// S3Config holds AWS S3 settings for file uploads.
type S3Config struct {
	Bucket    string
	Region    string
	AccessKey string
	SecretKey string
}

// TwilioConfig holds Twilio credentials for SMS and WhatsApp messaging.
type TwilioConfig struct {
	AccountSID       string
	AuthToken        string
	PhoneNumber      string // Twilio phone number for SMS
	WhatsappNumber   string // Twilio WhatsApp number (usually +1... number)
	TemplateEventSID string // Event reminder template SID (optional)
}

// SMTPConfig holds SMTP server settings for sending emails.
type SMTPConfig struct {
	Host     string
	Port     int
	User     string
	Password string
	FromName string // Sender name (e.g., "MySlotMate")
	// From is the sender address. Empty means User (fine for Gmail; providers
	// like Resend log in with a fixed user name and send from a verified address).
	From string
}

// DatabaseConfig holds PostgreSQL connection settings.
type DatabaseConfig struct {
	URL string // DATABASE_URL, Postgres connection string
}

type SetuConfig struct {
	BaseURL           string
	ClientID          string
	ClientSecret      string
	ProductInstanceID string
}

// AadharConfig controls which KYC strategy implementation to use.
type AadharConfig struct {
	Provider string // setu | mock
	MockOTP  string
	MockName string
}

// RazorpayConfig holds Razorpay Standard payment collection credentials.
type RazorpayConfig struct {
	KeyID                string
	KeySecret            string
	WebhookSecret        string // legacy/shared webhook secret fallback
	PaymentWebhookSecret string // payment collection webhook secret
}

// CashfreeConfig holds Cashfree payout credentials.
type CashfreeConfig struct {
	BaseURL       string
	ClientID      string
	ClientSecret  string
	PublicKey     string // PEM-encoded RSA public key for signature generation
	WebhookSecret string
	APIVersion    string
	// PAYOUT_ENCRYPTION_KEY: base64 of the 32-byte key that encrypts host bank
	// account numbers at rest. Must be the same value in the Node port.
	AccountEncryptionKey string
}

// GeminiConfig holds Gemini API credentials for the RAG chatbot.
type GeminiConfig struct {
	APIKey             string
	EmbeddingDimension int
}

// PineconeConfig holds Pinecone vector database credentials
type PineconeConfig struct {
	APIKey      string
	Host        string
	IndexName   string
	Environment string
}

// KapsoConfig holds Kapso AI WhatsApp notifications settings.
type KapsoConfig struct {
	APIKey               string
	PhoneNumberID        string
	TicketTemplateName   string
	TicketTemplateLang   string
	ReminderTemplateName string
	ReminderTemplateLang string
	// ReminderTemplateParams names the reminder template's three variables
	// (guest, event, time) in order. Empty = the template uses {{1}} {{2}} {{3}}.
	ReminderTemplateParams []string
	// WebhookSecret signs Kapso's delivery reports (POST /webhooks/kapso).
	WebhookSecret string
	// Messages we start ourselves need an approved template; a plain text only
	// arrives if the person messaged us in the last 24 hours.
	PassConfirmTemplateName  string // name, event_name, sessions, valid_until
	PassConfirmTemplateLang  string
	PassExpiringTemplateName string // name, event_name, sessions, valid_until, link
	PassExpiringTemplateLang string
	AnnouncementTemplateName string // name, event_name, message
	AnnouncementTemplateLang string
	HostAlertTemplateName    string
	HostAlertTemplateLang    string
	// Boost budget payment links on WhatsApp. Empty name = email only. The
	// approved template takes named body parameters name, event_name,
	// amount, link and expires.
	BoostPaymentTemplateName string
	BoostPaymentTemplateLang string
	// Marketing blasts to users who have no open 24-hour session window: only an
	// approved marketing template can reach them.
	MarketingTemplateName string
	MarketingTemplateLang string
	// MarketingTemplateHasImage must match the approved template exactly: an
	// IMAGE header requires a header parameter, and a template without one
	// rejects any header we send. Flipping this is how a v2 with a photo is
	// switched on.
	MarketingTemplateHasImage bool
	// RSVP join requests: one template tells the host someone applied, the
	// other tells the guest they were approved. Both must exist and be approved
	// in the WhatsApp Business account before they can deliver outside the
	// 24-hour session window.
	JoinRequestTemplateName  string
	JoinRequestTemplateLang  string
	JoinApprovedTemplateName string
	JoinApprovedTemplateLang string
}

// MessageCentralConfig holds Message Central VerifyNow credentials.
type MessageCentralConfig struct {
	CustomerID string
	Password   string
}

// AdminAuthConfig holds credentials and signing settings for the static
// admin-dashboard login. The dashboard authenticates with a fixed
// username/password and receives a signed JWT used for subsequent requests.
type AdminAuthConfig struct {
	Username  string        // ADMIN_USERNAME — static login identifier (email or username)
	Password  string        // ADMIN_PASSWORD — static login password
	JWTSecret string        // ADMIN_JWT_SECRET — HMAC secret used to sign session tokens
	TokenTTL  time.Duration // session token lifetime (from ADMIN_TOKEN_TTL_HOURS)

	// Optional second login for the marketing team: it can only use the
	// admin panel's Event marketing section. Disabled unless both are set.
	MarketingUsername string // MARKETING_USERNAME
	MarketingPassword string // MARKETING_PASSWORD
}

type Config struct {
	HTTPPort        string
	AdminEmail      string
	FrontendBaseURL string // FRONTEND_BASE_URL, public site root used to build event links
	AdminAuth       AdminAuthConfig
	Firebase        FirebaseConfig
	Database        DatabaseConfig
	Aadhar          AadharConfig
	Setu            SetuConfig
	Razorpay        RazorpayConfig
	Cashfree        CashfreeConfig
	S3              S3Config
	Twilio          TwilioConfig
	SMTP            SMTPConfig
	Gemini          GeminiConfig
	Pinecone        PineconeConfig
	Kapso           KapsoConfig
	MessageCentral  MessageCentralConfig
}

// Load reads configuration from environment variables (optionally via .env).
func Load() (*Config, error) {
	// Load .env if present; ignore errors because it's optional.
	_ = godotenv.Load()

	cfg := &Config{
		HTTPPort:        getEnv("HTTP_PORT", "8080"),
		AdminEmail:      getEnv("ADMIN_EMAIL", ""),
		FrontendBaseURL: strings.TrimRight(getEnv("FRONTEND_BASE_URL", "https://myslotmate.com"), "/"),
		AdminAuth: AdminAuthConfig{
			Username:  getEnv("ADMIN_USERNAME", "admin@myslotmate.com"),
			Password:  getEnv("ADMIN_PASSWORD", "Admin@12345"),
			JWTSecret: getEnv("ADMIN_JWT_SECRET", "dev-insecure-admin-secret-change-me"),
			TokenTTL:  time.Duration(parseEnvInt("ADMIN_TOKEN_TTL_HOURS", 12)) * time.Hour,

			MarketingUsername: getEnv("MARKETING_USERNAME", ""),
			MarketingPassword: getEnv("MARKETING_PASSWORD", ""),
		},
		Firebase: FirebaseConfig{
			CredentialsFile: getEnv("FIREBASE_CREDENTIALS_FILE", "config/firebase-service-account.json"),
			ProjectID:       getEnv("FIREBASE_PROJECT_ID", "myslotmate-25994"),
		},
		S3: S3Config{
			Bucket:    getEnv("AWS_S3_BUCKET", ""),
			Region:    getEnv("AWS_S3_REGION", "ap-south-1"),
			AccessKey: getEnv("AWS_ACCESS_KEY_ID", ""),
			SecretKey: getEnv("AWS_SECRET_ACCESS_KEY", ""),
		},
		Database: DatabaseConfig{
			URL: getEnv("DATABASE_URL", ""),
		},
		Aadhar: AadharConfig{
			Provider: getEnv("AADHAR_PROVIDER", "setu"),
			MockOTP:  getEnv("AADHAR_MOCK_OTP", "123456"),
			MockName: getEnv("AADHAR_MOCK_NAME", "Test User"),
		},
		Setu: SetuConfig{
			BaseURL:           getEnv("SETU_BASE_URL", "https://uat.setu.co"),
			ClientID:          getEnv("SETU_CLIENT_ID", ""),
			ClientSecret:      getEnv("SETU_CLIENT_SECRET", ""),
			ProductInstanceID: getEnv("SETU_PRODUCT_INSTANCE_ID", ""),
		},
		Razorpay: RazorpayConfig{
			KeyID:                getEnv("RAZORPAY_KEY_ID", ""),
			KeySecret:            getEnv("RAZORPAY_KEY_SECRET", ""),
			WebhookSecret:        getEnv("RAZORPAY_WEBHOOK_SECRET", ""),
			PaymentWebhookSecret: getEnv("RAZORPAY_PAYMENT_WEBHOOK_SECRET", ""),
		},
		Cashfree: CashfreeConfig{
			// Prefer the explicit payout API base URL; fall back to legacy CASHFREE_BASE_URL.
			BaseURL: func() string {
				if v := getEnv("CASHFREE_PAYOUT_BASE_URL", ""); v != "" {
					fmt.Printf("[CONFIG] Using CASHFREE_PAYOUT_BASE_URL: %s\n", v)
					return v
				}
				return getEnv("CASHFREE_BASE_URL", "https://payout-api.cashfree.com")
			}(),
			ClientID:      getEnv("CASHFREE_CLIENT_ID", ""),
			ClientSecret:  getEnv("CASHFREE_CLIENT_SECRET", ""),
			WebhookSecret: getEnv("CASHFREE_WEBHOOK_SECRET", ""),
			APIVersion:    getEnv("CASHFREE_API_VERSION", "2024-01-01"),
			PublicKey:     loadPublicKey(getEnv("CASHFREE_PUBLIC_KEY_FILE", "config/cashfree-public-key.pem")),

			AccountEncryptionKey: getEnv("PAYOUT_ENCRYPTION_KEY", ""),
		},
		Twilio: TwilioConfig{
			AccountSID:       getEnv("TWILIO_ACCOUNT_SID", ""),
			AuthToken:        getEnv("TWILIO_AUTH_TOKEN", ""),
			PhoneNumber:      getEnv("TWILIO_PHONE_NUMBER", ""),
			WhatsappNumber:   getEnv("TWILIO_WHATSAPP_NUMBER", ""),
			TemplateEventSID: getEnv("TWILIO_TEMPLATE_EVENT_SID", ""),
		},
		SMTP: SMTPConfig{
			Host:     getEnv("SMTP_HOST", ""),
			Port:     parseEnvInt("SMTP_PORT", 587),
			User:     getEnv("SMTP_USER", ""),
			Password: getEnv("SMTP_PASSWORD", ""),
			FromName: getEnv("SMTP_FROM_NAME", "MySlotMate"),
			From:     getEnv("SMTP_FROM", ""),
		},
		Gemini: GeminiConfig{
			APIKey:             getEnv("GEMINI_API_KEY", ""),
			EmbeddingDimension: parseEnvInt("GEMINI_EMBEDDING_DIMENSION", 1536),
		},
		Pinecone: PineconeConfig{
			APIKey:      getEnv("PINECONE_API_KEY", ""),
			Host:        getEnv("PINECONE_HOST", ""),
			IndexName:   getEnv("PINECONE_INDEX_NAME", "myslotmate-rag"),
			Environment: getEnv("PINECONE_ENVIRONMENT", "us-east-1"),
		},
		Kapso: KapsoConfig{
			APIKey:                    getEnv("KAPSO_API_KEY", ""),
			PhoneNumberID:             getEnv("KAPSO_PHONE_NUMBER_ID", ""),
			TicketTemplateName:        getEnv("KAPSO_TICKET_TEMPLATE_NAME", "ticket_confirmation"),
			TicketTemplateLang:        getEnv("KAPSO_TICKET_TEMPLATE_LANG", "en_US"),
			ReminderTemplateName:      getEnv("KAPSO_REMINDER_TEMPLATE_NAME", "event_reminder"),
			ReminderTemplateLang:      getEnv("KAPSO_REMINDER_TEMPLATE_LANG", "en_US"),
			ReminderTemplateParams:    splitList(getEnv("KAPSO_REMINDER_TEMPLATE_PARAMS", "")),
			WebhookSecret:             getEnv("KAPSO_WEBHOOK_SECRET", ""),
			PassConfirmTemplateName:   getEnv("KAPSO_PASS_CONFIRM_TEMPLATE_NAME", "pass_confirmation"),
			PassConfirmTemplateLang:   getEnv("KAPSO_PASS_CONFIRM_TEMPLATE_LANG", "en_US"),
			PassExpiringTemplateName:  getEnv("KAPSO_PASS_EXPIRING_TEMPLATE_NAME", "pass_expiring"),
			PassExpiringTemplateLang:  getEnv("KAPSO_PASS_EXPIRING_TEMPLATE_LANG", "en_US"),
			AnnouncementTemplateName:  getEnv("KAPSO_ANNOUNCEMENT_TEMPLATE_NAME", "event_announcement"),
			AnnouncementTemplateLang:  getEnv("KAPSO_ANNOUNCEMENT_TEMPLATE_LANG", "en_US"),
			HostAlertTemplateName:     getEnv("KAPSO_HOST_ALERT_TEMPLATE_NAME", "host_application_alert"),
			HostAlertTemplateLang:     getEnv("KAPSO_HOST_ALERT_TEMPLATE_LANG", "en_US"),
			BoostPaymentTemplateName:  getEnv("KAPSO_BOOST_PAYMENT_TEMPLATE_NAME", ""),
			BoostPaymentTemplateLang:  getEnv("KAPSO_BOOST_PAYMENT_TEMPLATE_LANG", "en_US"),
			MarketingTemplateName:     getEnv("KAPSO_MARKETING_TEMPLATE_NAME", "event_promo"),
			MarketingTemplateLang:     getEnv("KAPSO_MARKETING_TEMPLATE_LANG", "en_US"),
			MarketingTemplateHasImage: getEnv("KAPSO_MARKETING_TEMPLATE_HAS_IMAGE", "false") == "true",

			JoinRequestTemplateName:  getEnv("KAPSO_JOIN_REQUEST_TEMPLATE_NAME", "join_request_received"),
			JoinRequestTemplateLang:  getEnv("KAPSO_JOIN_REQUEST_TEMPLATE_LANG", "en_US"),
			JoinApprovedTemplateName: getEnv("KAPSO_JOIN_APPROVED_TEMPLATE_NAME", "join_request_approved"),
			JoinApprovedTemplateLang: getEnv("KAPSO_JOIN_APPROVED_TEMPLATE_LANG", "en_US"),
		},
		MessageCentral: MessageCentralConfig{
			CustomerID: getEnv("MSGCENTRAL_CUSTOMER_ID", ""),
			Password:   getEnv("MSGCENTRAL_PASSWORD", ""),
		},
	}

	// Log Cashfree public key status
	if cfg.Cashfree.PublicKey == "" {
		fmt.Printf("[CONFIG] ERROR: Cashfree public key is EMPTY!\n")
	} else {
		fmt.Printf("[CONFIG] Cashfree public key loaded successfully (length=%d)\n", len(cfg.Cashfree.PublicKey))
	}

	return cfg, nil
}

func getEnv(key, fallback string) string {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		return v
	}
	return fallback
}

func parseEnvInt(key string, fallback int) int {
	v := os.Getenv(key)
	if v == "" {
		return fallback
	}
	parsed, err := strconv.Atoi(v)
	if err != nil {
		return fallback
	}
	return parsed
}

// loadPublicKey loads the Cashfree public key from an environment variable or PEM file.
// If the file doesn't exist or can't be read, returns an empty string.
func loadPublicKey(filePath string) string {
	// First, try to load from environment variable directly (for production/containerized deployments)
	if pubKey := os.Getenv("CASHFREE_PUBLIC_KEY"); pubKey != "" {
		fmt.Printf("[CONFIG] Loaded Cashfree public key from CASHFREE_PUBLIC_KEY environment variable (length=%d)\n", len(pubKey))
		// Handle escaped newlines from dotenv
		pubKey = strings.ReplaceAll(pubKey, "\\n", "\n")
		fmt.Printf("[CONFIG] After newline processing: length=%d\n", len(pubKey))
		return pubKey
	}

	// Try to read from the specified file path
	data, err := os.ReadFile(filePath)
	if err == nil {
		fmt.Printf("[CONFIG] Loaded Cashfree public key from file: %s\n", filePath)
		return string(data)
	}

	// Try alternative paths in case working directory is different
	alternativePaths := []string{
		filePath,
		"./config/cashfree-public-key.pem",
		"../config/cashfree-public-key.pem",
		"../../config/cashfree-public-key.pem",
		"/app/config/cashfree-public-key.pem",
	}

	for _, path := range alternativePaths {
		if path == filePath {
			continue // Skip the one we already tried
		}
		data, err := os.ReadFile(path)
		if err == nil {
			fmt.Printf("[CONFIG] Loaded Cashfree public key from alternative path: %s\n", path)
			return string(data)
		}
	}

	fmt.Printf("[CONFIG] Warning: could not load Cashfree public key from %s or alternative paths\n", filePath)
	return ""
}

// splitList reads a comma-separated setting; empty gives nil.
func splitList(v string) []string {
	var out []string
	for _, p := range strings.Split(v, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}
