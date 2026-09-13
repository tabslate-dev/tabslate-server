package app

import (
	"context"
	"fmt"
	"log"
	"net"
	"net/http"
	"time"

	"github.com/TabSlate-dev/TabSlate-server/billing"
	"github.com/TabSlate-dev/TabSlate-server/db"
	"github.com/TabSlate-dev/TabSlate-server/internal/authstate"
	"github.com/TabSlate-dev/TabSlate-server/internal/captcha"
	"github.com/TabSlate-dev/TabSlate-server/internal/handler"
	"github.com/TabSlate-dev/TabSlate-server/internal/infra"
	"github.com/TabSlate-dev/TabSlate-server/internal/mailer"
	"github.com/TabSlate-dev/TabSlate-server/internal/middleware"
	"github.com/TabSlate-dev/TabSlate-server/internal/search"
	"github.com/gin-contrib/cors"
	"github.com/gin-gonic/gin"
)

// Server is the HTTP server for the TabSlate backend.
// It is constructed with all dependencies injected so that the Cloud edition
// can reuse it with a different billing.Provider.
type Server struct {
	cfg          *Config
	db           *db.DB
	billing      billing.Provider
	captcha      *captcha.Verifier
	mailer       *mailer.Mailer
	search       *search.Client
	lifecycle    *handler.WorkspaceLifecycleService
	router       *gin.Engine
	ctx          context.Context
	infra        *infra.Providers
	infraCleanup func()
}

// New creates and configures the server. Captcha and mailer services are
// created automatically from Config so that external modules (Cloud) do not
// need to import internal packages. Call Run to start listening.
// ctx controls background goroutines (cleanup tasks); pass a context tied to
// the process lifetime, e.g. a signal-cancellable context from main.
func New(cfg *Config, database *db.DB, bp billing.Provider, ctx context.Context) *Server {
	if cfg.GinMode != "" {
		gin.SetMode(cfg.GinMode)
	}

	// Create captcha verifier from config.
	cv := captcha.New(cfg.ProsopoSecret, cfg.ProsopoServerURL)
	if cv.Enabled() {
		log.Println("prosopo captcha enabled")
	}

	// Create mailer from config.
	m := mailer.New(mailer.Config{
		Provider:       cfg.MailProvider,
		SMTPHost:       cfg.SMTPHost,
		SMTPPort:       cfg.SMTPPort,
		SMTPUser:       cfg.SMTPUser,
		SMTPPassword:   cfg.SMTPPassword,
		SMTPFrom:       cfg.SMTPFrom,
		ResendAPIKey:   cfg.ResendAPIKey,
		ResendFrom:     cfg.ResendFrom,
		SESAccessKeyID: cfg.SESAccessKeyID,
		SESSecretKey:   cfg.SESSecretKey,
		SESRegion:      cfg.SESRegion,
		SESFrom:        cfg.SESFrom,
	})
	if m.Enabled() {
		log.Printf("email provider: %s", cfg.MailProvider)
	} else {
		log.Println("email disabled — users will be auto-verified")
	}

	sc := search.New(cfg.MeiliSearchHost, cfg.MeiliSearchAPIKey)
	if sc != nil {
		log.Println("meilisearch search indexing enabled")
	} else {
		log.Println("meilisearch not configured — search indexing disabled")
	}

	infraProviders, infraCleanup, err := infra.New(cfg.RedisURL)
	if err != nil {
		log.Fatalf("infra: %v", err)
	}

	r := gin.Default()
	if err := r.SetTrustedProxies(cfg.TrustedProxies); err != nil {
		log.Fatalf("router: SetTrustedProxies: %v", err)
	}
	// Default cap for every request body; routes that need something
	// tighter (sync push, preferences) wrap the body reader again with a
	// smaller limit further down the chain.
	r.Use(middleware.MaxBodySize(1 << 20))

	s := &Server{
		cfg:          cfg,
		db:           database,
		billing:      bp,
		captcha:      cv,
		mailer:       m,
		search:       sc,
		router:       r,
		ctx:          ctx,
		infra:        infraProviders,
		infraCleanup: infraCleanup,
	}
	s.lifecycle = handler.NewWorkspaceLifecycleService(database, s.infra.Hub, s.search)
	s.setupCORS()
	s.setupRoutes()
	var cleanupBilling handler.CleanupBillingProvider = s.billing
	cleanupH := handler.NewCleanupHandler(database, cfg.TrashGraceDays, s.mailer, cleanupBilling, s.search, s.lifecycle)
	go cleanupH.Run(ctx)
	return s
}

// RegisterWebhook registers an additional POST route for billing webhooks.
// Called by the Cloud edition after New() to attach the Lago webhook handler.
func (s *Server) RegisterWebhook(path string, h gin.HandlerFunc) {
	s.router.POST(path, h)
}

// RegisterRoute registers a handler for any HTTP method. Used by the Cloud edition
// to inject edition-specific routes (e.g. GET /health/ping) after construction.
func (s *Server) RegisterRoute(method, path string, h gin.HandlerFunc) {
	s.router.Handle(method, path, h)
}

// HealthCheck probes server-owned dependencies and returns a map of
// component name -> error for every failing check.
// Redis is omitted when not configured (in-memory mode); MeiliSearch is
// omitted when not configured (s.search == nil).
func (s *Server) HealthCheck(ctx context.Context) map[string]error {
	result := map[string]error{}
	if err := s.db.Ping(ctx); err != nil {
		result["database"] = err
	}
	if err := s.infra.Ping(ctx); err != nil {
		result["redis"] = err
	}
	if err := s.search.Ping(ctx); err != nil {
		result["meilisearch"] = err
	}
	return result
}

// SyncSubscription updates the local subscriptions table to match the billing
// platform's state. Called by the Cloud edition when a Lago webhook confirms
// a plan change, so that billing-backed quota checks stay accurate.
//
// For active plans supply the Lago plan code (e.g. "pro") and status "active".
// For terminated/cancelled subscriptions, supply planCode "free" and status "active"
// to fall the user back to the free tier automatically.
func (s *Server) SyncSubscription(ctx context.Context, userID, planCode, status string) error {
	now := time.Now().Unix()
	_, err := s.db.Exec(ctx,
		`UPDATE subscriptions SET plan = $1, status = $2, updated_at = $3 WHERE user_id = $4`,
		planCode, status, now, userID,
	)
	if err != nil {
		return fmt.Errorf("sync subscription: %w", err)
	}
	return nil
}

// Run starts the HTTP server and blocks until the process context is cancelled.
func (s *Server) Run() {
	addr := ":" + s.cfg.Port
	ln, err := net.Listen("tcp4", addr)
	if err != nil {
		log.Fatalf("listen: %v", err)
	}

	httpSrv := &http.Server{
		Handler: s.router,
		// Bounds slow-header and slow-body attacks. WriteTimeout is
		// deliberately left unset (0): it would apply to the whole
		// connection lifetime, including the long-lived SSE stream at
		// GET /sync/stream, and cut it off after the timeout even while
		// actively used.
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	log.Printf("TabSlate server listening on %s", addr)

	go func() {
		if err := httpSrv.Serve(ln); err != nil && err != http.ErrServerClosed {
			log.Fatalf("serve: %v", err)
		}
	}()

	<-s.ctx.Done()
	log.Println("shutting down...")

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := httpSrv.Shutdown(shutdownCtx); err != nil {
		log.Printf("server shutdown: %v", err)
	}
	s.infraCleanup()
}

func (s *Server) setupCORS() {
	s.router.Use(cors.New(cors.Config{
		// Allow Chrome and Firefox extension origins and direct (empty) origins in dev
		AllowOriginFunc: func(origin string) bool {
			return origin == "" ||
				origin == "null" ||
				(len(origin) >= 19 && origin[:19] == "chrome-extension://") ||
				(len(origin) >= 16 && origin[:16] == "moz-extension://")
		},
		AllowMethods:     []string{"GET", "POST", "PUT", "DELETE", "OPTIONS"},
		AllowHeaders:     []string{"Origin", "Content-Type", "Authorization"},
		AllowCredentials: true,
	}))
}

func (s *Server) setupRoutes() {
	sessions := authstate.New(s.db, s.infra.Cache)
	authH := handler.NewAuthHandler(s.db, s.cfg.JWTSecret, s.billing, s.captcha, s.mailer,
		s.infra.Limiter, s.infra.Cache,
		s.cfg.RegisterCaptchaThreshold, s.cfg.RegisterCaptchaWindow,
		s.cfg.OTPCaptchaThreshold, s.cfg.OTPCaptchaWindow,
		s.cfg.AllowRegistration)
	captchaH := handler.NewCaptchaHandler(s.cfg.ProsopoBundleURL)
	wsH := handler.NewWorkspaceHandler(s.db, s.infra.Hub, s.billing, s.lifecycle)
	colH := handler.NewCollectionHandler(s.db, s.infra.Hub, s.billing)
	bmH := handler.NewBookmarkHandler(s.db, s.search, s.infra.Hub, s.billing)
	tagH := handler.NewTagHandler(s.db, s.infra.Hub, s.billing)
	syncH := handler.NewSyncHandler(s.db, s.search, s.infra.Hub, s.billing, s.lifecycle)
	searchH := handler.NewSearchHandler(s.db, s.search)
	sseH := handler.NewSSEHandler(s.infra.Hub, s.infra.Cache)
	billH := handler.NewBillingHandler(s.billing, s.infra.Cache, s.db)
	prefH := handler.NewPreferencesHandler(s.db)

	// ── Public routes ─────────────────────────────────────────────────────────
	s.router.GET("/captcha/widget", captchaH.Widget)
	s.router.GET("/captcha/widget.js", captchaH.WidgetJS)

	auth := s.router.Group("/auth")
	{
		auth.POST("/register", middleware.RateLimitByIP(s.infra.Limiter, s.cfg.RateLimitAuth, s.cfg.RateLimitAuthWindow), authH.Register)
		auth.POST("/login", middleware.RateLimitByIP(s.infra.Limiter, s.cfg.RateLimitAuth, s.cfg.RateLimitAuthWindow), authH.Login)
		auth.POST("/refresh", authH.Refresh)
		auth.POST("/verify-email", middleware.RateLimitByIP(s.infra.Limiter, s.cfg.RateLimitAuth, s.cfg.RateLimitAuthWindow), authH.VerifyEmail)
		auth.POST("/resend-verification", middleware.RateLimitByIP(s.infra.Limiter, s.cfg.RateLimitAuth, s.cfg.RateLimitAuthWindow), authH.ResendVerification)
		auth.POST("/forgot-password", middleware.RateLimitByIP(s.infra.Limiter, s.cfg.RateLimitAuth, s.cfg.RateLimitAuthWindow), authH.ForgotPassword)
		auth.POST("/reset-password", middleware.RateLimitByIP(s.infra.Limiter, s.cfg.RateLimitAuth, s.cfg.RateLimitAuthWindow), authH.ResetPassword)
		auth.GET("/login-captcha-status", authH.LoginCaptchaStatus)
		auth.GET("/otp-captcha-status", authH.OTPCaptchaStatus)
		auth.GET("/register-captcha-status", authH.RegisterCaptchaStatus)
	}

	// ── SSE stream — unauthenticated (SSE token auth inside handler) ─────────
	s.router.GET("/sync/stream", sseH.Stream)

	// ── Protected routes ──────────────────────────────────────────────────────
	api := s.router.Group("/")
	api.Use(middleware.Auth(s.cfg.JWTSecret, sessions))
	{
		// Exempt from RequireVerified: an unverified account must still be
		// able to check its own status and remove itself.
		api.GET("/auth/me", authH.Me)
		api.POST("/auth/logout", authH.Logout)
		api.POST("/auth/delete-account",
			middleware.RateLimitByIP(s.infra.Limiter, s.cfg.RateLimitAuth, s.cfg.RateLimitAuthWindow),
			authH.DeleteAccount,
		)

		// ── Verified-only routes ────────────────────────────────────────────────
		// Registration issues real tokens before email ownership is proven
		// (or immediately, when no mail provider is configured); this gate
		// keeps an unverified account from using the data-plane APIs with
		// those tokens.
		verified := api.Group("/")
		verified.Use(middleware.RequireVerified())
		{
			verified.GET("/preferences", prefH.Get)
			verified.PUT("/preferences", prefH.Update)

			verified.GET("/workspaces", wsH.List)
			verified.POST("/workspaces", wsH.Create)
			verified.PUT("/workspaces/:id", wsH.Update)
			verified.DELETE("/workspaces/:id", wsH.Delete)
			verified.POST("/workspaces/:id/restore", wsH.Restore)
			verified.DELETE("/workspaces/:id/permanent", wsH.PermanentlyDelete)

			verified.GET("/collections", colH.List)
			verified.POST("/collections", colH.Create)
			verified.PUT("/collections/:id", colH.Update)
			verified.DELETE("/collections/:id", colH.Delete)

			verified.GET("/bookmarks", bmH.List)
			verified.POST("/bookmarks", bmH.Create)
			verified.PUT("/bookmarks/:id", bmH.Update)
			verified.DELETE("/bookmarks/:id", bmH.Delete)

			verified.GET("/search", middleware.RateLimitByIP(s.infra.Limiter, s.cfg.RateLimitSearch, s.cfg.RateLimitSearchWindow), searchH.Search)

			verified.GET("/tags", tagH.List)
			verified.POST("/tags", tagH.Create)
			verified.PUT("/tags/:id", tagH.Update)
			verified.DELETE("/tags/:id", tagH.Delete)

			// Rate-limited per user (not just per IP): each token allows
			// opening one SSE stream, so bounding issuance rate also bounds
			// how fast one account can accumulate active streams.
			verified.POST("/auth/sse-token",
				middleware.RateLimitByUser(s.infra.Limiter, 30, 5*time.Minute),
				authH.IssueSSEToken,
			)

			verified.POST("/sync/push", func(c *gin.Context) {
				c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 512*1024)
				c.Next()
			}, middleware.RateLimitByIP(s.infra.Limiter, s.cfg.RateLimitSyncPush, s.cfg.RateLimitSyncPushWindow), syncH.Push)
			verified.GET("/sync/pull", middleware.RateLimitByIP(s.infra.Limiter, s.cfg.RateLimitSyncPull, s.cfg.RateLimitSyncPullWindow), syncH.Pull)

			// Billing — behaviour varies by provider (OSS vs Cloud)
			bill := verified.Group("/api")
			{
				bill.GET("/plan", billH.GetPlan)
				bill.GET("/subscription", billH.GetSubscription)
				bill.GET("/limits", billH.GetLimits)
				bill.POST("/checkout", billH.CreateCheckout)
				bill.GET("/invoices", billH.ListInvoices)
				bill.DELETE("/subscription", billH.CancelSubscription)
			}
		}
	}
}
