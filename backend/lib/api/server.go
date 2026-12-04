package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/moznion/go-optional"
	"github.com/rs/zerolog/log"
	"gorm.io/gorm"

	"github.com/AgentDrasil/asgard/backend/lib/agents/dispatch"
	"github.com/AgentDrasil/asgard/backend/lib/auth"
	"github.com/AgentDrasil/asgard/backend/lib/config"
	"github.com/AgentDrasil/asgard/backend/lib/dbmodels"
	"github.com/AgentDrasil/asgard/backend/lib/dirlock"
	"github.com/AgentDrasil/asgard/backend/lib/kms"
	"github.com/AgentDrasil/asgard/backend/lib/runnerfs"
	"github.com/AgentDrasil/asgard/backend/lib/trigger"
	"github.com/AgentDrasil/asgard/backend/lib/workflow"
	"github.com/AgentDrasil/asgard/pkg/agentspec"
	"github.com/AgentDrasil/asgard/pkg/metrics"
	"github.com/AgentDrasil/asgard/pkg/paths"
)

// ErrServerShutdownBeforeStart is returned by Start when Shutdown was called before or during Start.
var ErrServerShutdownBeforeStart = errors.New("server shut down before start completed")

// Server manages the HTTP server hosting agents.
type Server struct {
	conf                *config.Config
	configPath          string
	mu                  sync.RWMutex
	agents              []*agentspec.Agent
	agentSource         agentspec.Lister
	reloadMu            sync.Mutex // serializes reload() so a stale list never overwrites a newer one
	mux                 *http.ServeMux
	repo                *dbmodels.SessionRepository
	workflowRunRepo     *dbmodels.WorkflowRunRepository
	statusListeners     map[string][]*statusListener
	workflowEngine      *workflow.Engine
	cronManager         *trigger.WorkflowCronManager
	eventHub            *SessionEventHub
	diagnostics         *SystemDiagnostics
	compressionMetrics  *CompressionMetricsStore
	ctx                 context.Context
	cancel              context.CancelFunc
	resumeWG            sync.WaitGroup      // in-flight tryResumeWorkflow goroutines (tests wait on it before removing temp dirs)
	bgWG                sync.WaitGroup      // in-flight background execution/release goroutines (tests wait on it before removing temp dirs)
	spawnMu             sync.Mutex          // serialises the child-count check and start of a subagent spawn
	pushRetryDelays     []time.Duration     // overrides defaultPushRetryDelays (tests)
	subagentSig         subagentSignals     // subagent wait, waiting marks and finish pushes
	questions           questionBook        // open and answered subagent questions (in memory only)
	holds               holdBook            // runs held alive while their chat has live subagents
	callbackSvc         *callbackService    // the runner callback service (nil without a runner hub)
	askUserEscalateWait time.Duration       // overrides the wait of an escalated ask-user (tests; 0: maxSubagentWait)
	holdIdle            time.Duration       // overrides the idle cap of a hold (tests; 0: default)
	peerMu              sync.Mutex          // guards peerChains
	peerChains          map[string][]string // chatID -> agent ids on the active call-peer chain
	activeExecutions    sync.Map            // chatID -> *executionHandle (or legacy struct{} placeholder)
	// cancelledExecutions records chatIDs whose execution was aborted via the
	// stop API (chatID -> cancel time). It lets event handlers distinguish
	// cancellation-induced node failures from genuine errors.
	cancelledExecutions sync.Map
	funcRegistry        *workflow.FunctionRegistry
	customRunners       []workflow.NodeRunner
	publicSrv           *http.Server
	keybindingsMu       sync.Mutex
	shutdownStarted     chan struct{}
	shutdownOnce        sync.Once
	shutdownErr         error
	geminiAPIKey        string
	voiceAuthURL        string
	voiceHTTPClient     *http.Client
	runSingleAgentFn    singleAgentRunner
	auth                *auth.Service
	runners             RunnerRegistry
	// access stores users and runner assignments; users tracks login upserts.
	access *dbmodels.RunnerAccessRepository
	users  userTracker
	// runnerClient reaches a runner's RunnerService; fsResolver overrides chatFS.
	runnerClient runnerClientFunc
	fsResolver   func(chatID string) (runnerfs.FS, error)
	// dispatcher executes agent runs (the chat's runner in production).
	dispatcher dispatch.Dispatcher
	// activeRuns and injector serve send-now (mid-run injection); both are nil
	// without a runner hub, where nothing can be injected.
	activeRuns activeRunLookup
	injector   runInjector
	// requeueFn replaces SessionRepository.RequeueFront in tests (fault injection).
	requeueFn func(*dbmodels.QueuedMessage) error
	// queueParks (chatID -> queuePark) keeps queues whose consumer gave up from
	// being restarted in a loop.
	queueParks       sync.Map
	dirLocks         *dirlock.Manager
	cipher           kms.Cipher
	userProxyKeyRepo *dbmodels.UserProxyKeyRepository
	quotaCache       quotaCache
}

// singleAgentRunner abstracts the execution of a single CLI agent, allowing mock injection in tests.
type singleAgentRunner func(ctx context.Context, agent *agentspec.Agent, chatID string, req TriggerMessageRequest) (string, string, error)

// ServerOption mutates a Server during construction (functional options).
type ServerOption func(*Server)

// WithConfigPath sets the config file path for the Server.
func WithConfigPath(path string) ServerOption {
	return func(s *Server) {
		s.configPath = path
	}
}

// WithAgentSource sets where agent definitions are loaded from on (re)load,
// replacing the default directory scan of the configured agent dir.
func WithAgentSource(src agentspec.Lister) ServerOption {
	return func(s *Server) {
		s.agentSource = src
	}
}

// ConfigPath returns the server configuration file path.
func (s *Server) ConfigPath() string {
	if s == nil {
		return ""
	}
	return s.configPath
}

// WithFunctionRegistry replaces the Server's workflow function registry.
func WithFunctionRegistry(reg *workflow.FunctionRegistry) ServerOption {
	return func(s *Server) {
		s.funcRegistry = reg
	}
}

// WithFunction injects a single Go-native function into the Server's registry.
// The registry is lazily created with the process-wide default registry as
// parent so globally registered functions remain resolvable.
func WithFunction(name string, fn workflow.WorkflowFunction) ServerOption {
	return func(s *Server) {
		if s.funcRegistry == nil {
			s.funcRegistry = workflow.NewFunctionRegistryWithParent(workflow.DefaultFunctionRegistry())
		}
		s.funcRegistry.Register(name, fn)
	}
}

// WithNodeRunner injects a single custom NodeRunner, replacing the default
// runner for every NodeType it supports.
func WithNodeRunner(runner workflow.NodeRunner) ServerOption {
	return func(s *Server) {
		if runner == nil {
			return
		}
		s.customRunners = append(s.customRunners, runner)
	}
}

// WithCustomRunners injects multiple custom NodeRunners.
func WithCustomRunners(runners ...workflow.NodeRunner) ServerOption {
	return func(s *Server) {
		for _, runner := range runners {
			if runner == nil {
				continue
			}
			s.customRunners = append(s.customRunners, runner)
		}
	}
}

// WithDiagnostics sets the SystemDiagnostics instance for the Server.
func WithDiagnostics(d *SystemDiagnostics) ServerOption {
	return func(s *Server) {
		s.diagnostics = d
	}
}

// WithCompressionMetrics sets the CompressionMetricsStore for the Server.
func WithCompressionMetrics(m *CompressionMetricsStore) ServerOption {
	return func(s *Server) {
		s.compressionMetrics = m
	}
}

// CompressionMetrics returns the Server's CompressionMetricsStore instance.
func (s *Server) CompressionMetrics() *CompressionMetricsStore {
	if s == nil {
		return nil
	}
	return s.compressionMetrics
}

// Diagnostics returns the Server's SystemDiagnostics instance.
func (s *Server) Diagnostics() *SystemDiagnostics {
	if s == nil {
		return nil
	}
	return s.diagnostics
}

// WithVoiceAPIKey overrides the Gemini API key used for voice tokens.
func WithVoiceAPIKey(key string) ServerOption {
	return func(s *Server) {
		s.geminiAPIKey = key
	}
}

// WithVoiceAuthURL overrides the Google GenAI auth tokens endpoint for testing.
func WithVoiceAuthURL(url string) ServerOption {
	return func(s *Server) {
		s.voiceAuthURL = url
	}
}

// WithVoiceHTTPClient overrides the HTTP client used for fetching voice tokens.
func WithVoiceHTTPClient(client *http.Client) ServerOption {
	return func(s *Server) {
		s.voiceHTTPClient = client
	}
}

// WithAuthService injects the authentication service. A nil service (the
// default) leaves API routes unauthenticated.
func WithAuthService(svc *auth.Service) ServerOption {
	return func(s *Server) {
		s.auth = svc
	}
}

// AuthService returns the Server's authentication service, if any.
func (s *Server) AuthService() *auth.Service {
	if s == nil {
		return nil
	}
	return s.auth
}

// WithCipher injects a cipher into the Server.
func WithCipher(c kms.Cipher) ServerOption {
	return func(s *Server) {
		s.cipher = c
	}
}

// UserProxyKeyRepo returns the Server's UserProxyKeyRepository.
func (s *Server) UserProxyKeyRepo() *dbmodels.UserProxyKeyRepository {
	if s == nil {
		return nil
	}
	return s.userProxyKeyRepo
}

func (s *Server) requireRepo(w http.ResponseWriter) bool {
	if s.repo == nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_ = json.NewEncoder(w).Encode(map[string]string{
			"error": "database unavailable in degraded mode",
		})
		return false
	}
	return true
}

// New creates a new Server instance, loading all agents from the configured directory.
func New(conf *config.Config, dbConn *gorm.DB, opts ...ServerOption) (*Server, error) {
	var repo *dbmodels.SessionRepository
	var access *dbmodels.RunnerAccessRepository
	if dbConn != nil {
		repo = dbmodels.NewSessionRepository(dbConn)
		access = dbmodels.NewRunnerAccessRepository(dbConn)
	}

	geminiKey := ""
	if conf != nil {
		geminiKey = conf.GeminiAPIKey
	}
	if geminiKey == "" {
		geminiKey = os.Getenv("GEMINI_API_KEY")
	}

	ctx, cancel := context.WithCancel(context.Background())
	s := &Server{
		conf:            conf,
		repo:            repo,
		access:          access,
		eventHub:        NewSessionEventHub(),
		ctx:             ctx,
		cancel:          cancel,
		shutdownStarted: make(chan struct{}),
		peerChains:      map[string][]string{},
		geminiAPIKey:    geminiKey,
		voiceAuthURL:    DefaultGoogleAuthURL,
		voiceHTTPClient: &http.Client{Timeout: 10 * time.Second},
	}
	s.dirLocks = dirlock.NewManager(s.onDirLockChanged)
	s.runSingleAgentFn = s.runSingleAgent

	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}

	if s.runnerClient != nil || s.fsResolver != nil {
		// A runner-bound chat's transcript lives on its runner.
		if repo != nil {
			repo.SetFSResolver(s.chatFS)
		}
	}

	if repo != nil && s.runners != nil {
		go s.retryPendingQuotaResets()
	}

	if s.dispatcher == nil {
		// Without a runner hub (tests, embedded use) runs execute in-process.
		s.dispatcher = dispatch.NewLocal(s.conf)
	}

	if s.configPath == "" {
		s.configPath = paths.ConfigFile()
	}
	if s.conf != nil && s.conf.ConfigPath == "" {
		s.conf.ConfigPath = s.configPath
	}

	if s.diagnostics == nil {
		s.diagnostics = NewSystemDiagnostics()
	}

	// Production injects the etcd-backed source; the directory scan only
	// serves callers that do not run against etcd (tests).
	if s.agentSource == nil && s.conf != nil {
		s.agentSource = agentspec.NewLoader(s.conf.GetAgentDir())
	}

	if s.compressionMetrics == nil {
		s.compressionMetrics = NewCompressionMetricsStore("")
	}

	if s.cipher == nil {
		var kmsKey string
		if s.conf != nil {
			kmsKey = s.conf.KMSKeyName
		}
		c, err := kms.NewAutoCipher(ctx, kmsKey, nil)
		if err != nil {
			log.Warn().Err(err).Msg("failed to initialize auto cipher")
		} else {
			s.cipher = c
		}
	}
	if dbConn != nil && s.userProxyKeyRepo == nil {
		s.userProxyKeyRepo = dbmodels.NewUserProxyKeyRepository(dbConn, s.cipher)
	}

	// Build the auth service once, before the initial reload; reload() only
	// rebuilds the mux and must keep reusing this instance so a reload cannot
	// discard pending login state or repeat discovery.
	if s.auth == nil && s.conf != nil && s.conf.AuthConfig() != nil {
		svc, err := auth.New(ctx, s.conf.AuthConfig(), s.conf.Host)
		if err != nil {
			return nil, fmt.Errorf("failed to initialize authentication: %w", err)
		}
		s.auth = svc
	}

	workflowEngine, err := newWorkflowEngine(conf, s.agentSource, s, s.funcRegistry, s.resolveWorkflowDefinition, s.customRunners...)
	if err != nil {
		return nil, fmt.Errorf("failed to initialize workflow engine: %w", err)
	}
	s.wireAgentRunner(workflowEngine)
	s.workflowEngine = workflowEngine

	if repo != nil {
		if err := repo.ResetAllRunningAgents(); err != nil {
			log.Warn().Err(err).Msg("failed to reset stale running agents on startup")
		}
		// Single-agent quota suspensions are served by an in-memory waiter; a
		// crash orphans them, so retire any pending decision left in the DB.
		if err := repo.ResetOrphanedQuotaSuspensions("Server restarted while waiting for a quota decision; this request was cancelled. Please send your message again."); err != nil {
			log.Warn().Err(err).Msg("failed to reset orphaned quota suspensions on startup")
		}
		wfRepo := dbmodels.NewWorkflowRunRepository(dbConn)
		if s.runnerClient != nil || s.fsResolver != nil {
			wfRepo.SetFSResolver(s.chatFS)
		}
		s.workflowRunRepo = wfRepo
		if err := wfRepo.ResetAllRunningWorkflows(); err != nil {
			log.Warn().Err(err).Msg("failed to reset stale running workflows on startup")
		}
		workflowEngine.SetRunStore(newWorkflowRunStore(wfRepo))
		workflowEngine.SetHumanSuspender(s.suspendWorkflowHuman)
	}

	var pushCfg *config.FirebaseWebpushWebConfig
	if s.conf != nil {
		pushCfg = s.conf.FirebaseWebpushWeb
	}
	CheckPushNotificationSetup(pushCfg)

	cronMgr, err := trigger.NewWorkflowCronManager(repo, s.runWorkflowCronTrigger)
	if err != nil {
		return nil, fmt.Errorf("failed to initialize workflow cron manager: %w", err)
	}
	s.cronManager = cronMgr

	if err := s.reload(); err != nil {
		log.Warn().Err(err).Msg("failed to load initial agents, entering degraded mode")
		s.diagnostics.AddError("agent_load", err.Error())
		s.mu.Lock()
		s.agents = []*agentspec.Agent{}
		s.mux = s.buildMuxLocked()
		s.mu.Unlock()
	} else if s.repo != nil {
		if len(s.agents) == 0 {
			log.Warn().Msg("s.agents empty, skip orphan queue recovery")
		} else {
			s.recoverOrphanQueuedSessions()
		}
	}

	return s, nil
}

// recoverOrphanQueuedSessions recovers active execution for sessions with lingering queued messages after server startup.
func (s *Server) recoverOrphanQueuedSessions() {
	chatIDs, err := s.repo.GetChatIDsWithQueuedMessages()
	if err != nil {
		log.Error().Err(err).Msg("failed to get chat IDs with queued messages for orphan recovery")
		return
	}

	for _, chatID := range chatIDs {
		s.resumeQueuedChat(chatID)
	}
}

// authStatusPath is the public capability probe the frontend uses to decide
// whether to run the token flow at all. It must stay reachable without
// credentials: the client asks before it can possibly hold a token.
const authStatusPath = "/api/auth/status"

// documentCSP is the Content-Security-Policy applied to the SPA document.
//
// The only relaxation is style-src 'unsafe-inline', which is required by
// xterm.js (it injects a <style> element for the theme) and by Mermaid/Shiki,
// which render inline styles in their output. The security-critical directive,
// script-src, stays restricted to same-origin files: index.html loads the theme
// bootstrap as an external script precisely so no inline script is needed.
// script-src additionally allows 'wasm-unsafe-eval' (WebAssembly compilation
// only, not JS eval) because Shiki's default Oniguruma regex engine is a WASM
// module; without it syntax highlighting silently falls back to plain text.
// AudioWorklet processor modules loaded via blob: URLs also evaluate under
// script-src (worklets do not fall under worker-src per the CSP spec).
const documentCSP = "default-src 'self'; " +
	"script-src 'self' 'wasm-unsafe-eval' blob:; " +
	"style-src 'self' 'unsafe-inline'; " +
	"img-src 'self' data: blob:; " +
	"font-src 'self' data:; " +
	"media-src 'self' blob:; " +
	// 'self' covers the same-origin API, SSE and WSS endpoints. The explicit
	// origins are the Gemini Live WebSocket used by voice input, the Iconify
	// API that @iconify/vue fetches icon data from at runtime, and the
	// Firebase installation/registration endpoints used by FCM Web Push.
	"connect-src 'self' wss://generativelanguage.googleapis.com " +
	"https://api.iconify.design " +
	"https://firebaseinstallations.googleapis.com " +
	"https://fcmregistrations.googleapis.com; " +
	// The audio worklet and the in-app downloads use blob: URLs.
	"worker-src 'self' blob:; " +
	"frame-src 'self'; " +
	"frame-ancestors 'none'; " +
	"base-uri 'self'; " +
	"form-action 'self'; " +
	"object-src 'none'"

// isProtectedPath reports whether a request path requires authentication. The
// public prefixes are matched before the /api/ fallback so the capability probe
// and the auth endpoints are never guarded.
func isProtectedPath(path string) bool {
	switch {
	case path == authStatusPath:
		return false
	case strings.HasPrefix(path, "/auth/"):
		return false
	case path == "/team":
		return true
	default:
		return strings.HasPrefix(path, "/api/")
	}
}

// isAdminPath reports whether a request path requires the "admin" role.
func isAdminPath(path string) bool {
	return strings.HasPrefix(path, "/api/manage/") || path == "/api/system/logs"
}

// ServeHTTP delegates HTTP requests to the current active ServeMux, adding CORS support.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.setSecurityHeaders(w)
	s.setCORSHeaders(w, r)

	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}

	// Authentication runs after the OPTIONS short-circuit (so preflights are
	// never rejected) and before the mux, which covers every /api/*, /team and
	// metrics route in one place. The internal loopback server does not go
	// through here and stays unauthenticated.
	if s.auth != nil && isProtectedPath(r.URL.Path) {
		if !s.auth.Authenticate(w, r) {
			return // Authenticate already wrote the 401/403/503 response
		}
		s.trackUser(r)
		if isAdminPath(r.URL.Path) && !auth.HasRole(r.Context(), auth.AdminRole) {
			writeJSONError(w, http.StatusForbidden, "admin role required")
			return
		}
	}

	s.mu.RLock()
	mux := s.mux
	s.mu.RUnlock()
	mux.ServeHTTP(w, r)
}

// setSecurityHeaders applies response headers that hold for every route. The
// Content-Security-Policy is added separately by the static handler, which is
// the only place that can tell a document response from an asset.
func (s *Server) setSecurityHeaders(w http.ResponseWriter) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	// Prevents the bearer token carried in a URL from leaking through the
	// Referer header to third-party origins.
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Frame-Options", "DENY")
}

// setCORSHeaders applies the CORS response headers. When auth is enabled the
// allowed origin is restricted to the request's own host, because a wildcard is
// meaningless alongside a Bearer credential; when auth is disabled the historical
// permissive behaviour is preserved so existing integrations keep working.
func (s *Server) setCORSHeaders(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PATCH, PUT, DELETE, OPTIONS")
	w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, Accept, X-Requested-With")

	if s.auth == nil {
		// CORS wildcard is skipped for manage endpoints; they enforce an
		// explicit same-origin check instead.
		if !strings.HasPrefix(r.URL.Path, "/api/manage/") {
			w.Header().Set("Access-Control-Allow-Origin", "*")
		}
		return
	}

	origin := r.Header.Get("Origin")
	if origin == "" {
		return
	}
	w.Header().Add("Vary", "Origin")
	if checkManageOrigin(r) == nil {
		w.Header().Set("Access-Control-Allow-Origin", origin)
	}
}

func (s *Server) buildMuxLocked() *http.ServeMux {
	mux := http.NewServeMux()

	for _, agent := range s.agents {
		log.Info().Msgf("Registered agent %s (%s)", agent.Config.Name, agent.Config.ID)
	}

	mux.HandleFunc("GET /team", s.handleTeam)
	mux.HandleFunc("GET /api/system/status", s.handleSystemStatus)
	mux.HandleFunc("GET /api/system/logs", s.handleSystemLogs)
	mux.HandleFunc("DELETE /api/system/logs", s.handleClearSystemLogs)
	mux.HandleFunc("GET "+metrics.EndpointPath, s.handleGetCompressionMetrics)
	mux.HandleFunc("GET /api/user/proxy-keys", s.handleGetUserProxyKeys)
	mux.HandleFunc("POST /api/user/proxy-keys", s.handleSaveUserProxyKey)
	mux.HandleFunc("DELETE /api/user/proxy-keys/{key_name}", s.handleDeleteUserProxyKey)
	mux.HandleFunc("GET /api/keybindings", s.handleGetKeybindings)
	mux.HandleFunc("PUT /api/manage/keybindings", s.handleSaveManageKeybindings)
	mux.HandleFunc("GET /api/agents", s.handleAgents)
	mux.HandleFunc("GET /api/config", s.handleConfig)
	mux.HandleFunc("GET /api/quota", s.handleQuota)
	mux.HandleFunc("GET /api/runners", s.handleRunners)
	mux.HandleFunc("GET /api/manage/runners", s.handleManageRunners)
	mux.HandleFunc("PUT /api/manage/runners/{node}/users", s.handleSetRunnerUsers)
	mux.HandleFunc("GET /api/manage/users/{subject}/avatar", s.auth.HandleUserAvatar)
	mux.HandleFunc("GET /api/subdirs", s.handleSubdirs)
	mux.HandleFunc("GET /api/git/diff", s.handleGitDiff)
	mux.HandleFunc("GET /api/git/log", s.handleGitLog)
	mux.HandleFunc("POST /api/git/push", s.handleGitPush)
	mux.HandleFunc("POST /api/git/pull", s.handleGitPull)
	mux.HandleFunc("GET /api/sessions", s.handleSessions)
	mux.HandleFunc("GET /api/sessions/{id}", s.handleGetSessionByID)
	mux.HandleFunc("GET /api/sessions/{id}/queue", s.handleGetQueue)
	mux.HandleFunc("POST /api/sessions/{id}/queue", s.handleEnqueueMessage)
	mux.HandleFunc("PATCH /api/sessions/{id}/queue/{messageId}", s.handleUpdateQueuedMessage)
	mux.HandleFunc("DELETE /api/sessions/{id}/queue/{messageId}", s.handleDeleteQueuedMessage)
	mux.HandleFunc("POST /api/sessions/{id}/queue/{messageId}/send-now", s.handleSendQueuedNow)
	mux.HandleFunc("DELETE /api/sessions/{id}/queue", s.handleClearQueue)
	mux.HandleFunc("POST /api/sessions/{id}/stop", s.handleStopSession)
	mux.HandleFunc("POST /api/workflows/{runID}/stop", s.handleStopWorkflowRun)
	mux.HandleFunc("POST /api/sessions/{id}/archive", s.handleArchiveSession)
	mux.HandleFunc("POST /api/sessions/{id}/unlock", s.handleUnlockSession)
	mux.HandleFunc("GET /api/sessions/{id}/events", s.handleSessionEvents)
	mux.HandleFunc("POST /api/sessions/{id}/attachments", s.handleSessionAttachmentsUpload)
	mux.HandleFunc("GET /api/sessions/{id}/attachments/{filename}", s.handleSessionAttachmentDownload)
	mux.HandleFunc("POST /api/agents/{id}/message", s.handleTriggerMessage)
	mux.HandleFunc("POST /api/workflows/{runID}/redrive", s.handleWorkflowRedrive)
	mux.HandleFunc("GET /api/sessions/{id}/workflows", s.handleSessionWorkflowRuns)
	mux.HandleFunc("POST /api/sessions", s.handleSessions)
	mux.HandleFunc("DELETE /api/sessions", s.handleSessions)
	mux.HandleFunc("/api/ask-user", s.handleAskUser)
	mux.HandleFunc("/api/ask-user/reply", s.handleAskUserReply)
	mux.HandleFunc("POST /api/push/tokens", s.handleRegisterPushToken)
	mux.HandleFunc("/api/ttyd/{session_id...}", s.handleTTYD)
	mux.HandleFunc("GET /api/v1/workspace/file", s.handleWorkspaceFile)
	mux.HandleFunc("GET /api/files/tree", s.handleFilesTree)
	mux.HandleFunc("GET /api/files/content", s.handleFilesContent)
	mux.HandleFunc("GET /api/files/search", s.handleFilesSearch)
	mux.HandleFunc("POST /api/voice/token", s.handleCreateVoiceToken)

	// Public capability probe (registered regardless of whether auth is
	// enabled) and, when enabled, the OAuth endpoints.
	mux.HandleFunc("GET "+authStatusPath, s.handleAuthStatus)
	s.auth.RegisterRoutes(mux)
	// Protected by the auth middleware; both are 404 while auth is disabled.
	mux.HandleFunc("GET /api/auth/me", s.auth.HandleMe)
	mux.HandleFunc("GET "+auth.AvatarPath, s.auth.HandleAvatar)

	if s.conf != nil && s.conf.WebUIPath != "" {
		fs := http.FileServer(http.Dir(s.conf.WebUIPath))
		mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
			path := filepath.Join(s.conf.WebUIPath, filepath.Clean(r.URL.Path))
			info, err := os.Stat(path)
			if err == nil && !info.IsDir() {
				if strings.HasSuffix(path, ".html") {
					w.Header().Set("Content-Security-Policy", documentCSP)
					// The shell references content-hashed assets, so a stale cached
					// copy would keep loading the previous build (and its CSP).
					w.Header().Set("Cache-Control", "no-cache")
				}
				fs.ServeHTTP(w, r)
				return
			}
			w.Header().Set("Content-Security-Policy", documentCSP)
			w.Header().Set("Cache-Control", "no-cache")
			http.ServeFile(w, r, filepath.Join(s.conf.WebUIPath, "index.html"))
		})
		log.Info().Msgf("Registered static Web UI hosting from %s at /", s.conf.WebUIPath)
	}

	return mux
}

// authStatusResponse is the body of the public capability probe.
type authStatusResponse struct {
	Enabled bool `json:"enabled"`
}

// handleAuthStatus reports whether the server requires authentication so the
// frontend can choose between the token flow and its external-SSO fallback. It
// deliberately exposes nothing else (no issuer, no role requirement).
func (s *Server) handleAuthStatus(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(authStatusResponse{Enabled: s.auth != nil})
}

// Start starts the public HTTP server. It shuts down gracefully on
// SIGINT/SIGTERM or when the Server's root context is canceled.
func (s *Server) Start() error {
	// ── Public server ────────────────────────────────────────────────────────
	publicSrv := &http.Server{
		Addr:    fmt.Sprintf(":%d", s.conf.Port),
		Handler: s,
	}

	s.mu.Lock()
	s.publicSrv = publicSrv
	s.mu.Unlock()

	select {
	case <-s.shutdownStarted:
		// Shutdown was called before or during handle registration; clean up immediately.
		_ = publicSrv.Close()
		return ErrServerShutdownBeforeStart
	default:
	}

	serverErrors := make(chan error, 1)

	go func() {
		log.Info().Msgf("Starting public HTTP server on %s", publicSrv.Addr)
		if err := publicSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			serverErrors <- err
		}
	}()

	// Channel to listen for interrupt/terminate signals
	shutdownSignals := make(chan os.Signal, 1)
	signal.Notify(shutdownSignals, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(shutdownSignals)

	select {
	case err := <-serverErrors:
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if shErr := s.Shutdown(shutdownCtx); shErr != nil {
			log.Error().Err(shErr).Msg("Failed to shut down servers after error")
		}
		return fmt.Errorf("server error: %w", err)

	case sig := <-shutdownSignals:
		log.Info().Msgf("Shutdown signal received: %v. Starting graceful shutdown...", sig)

		shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()

		if err := s.Shutdown(shutdownCtx); err != nil {
			return err
		}
		log.Info().Msg("Servers gracefully stopped")

	case <-s.ctx.Done():
		log.Info().Msg("Server context canceled. Starting graceful shutdown...")

		shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()

		if err := s.Shutdown(shutdownCtx); err != nil {
			return err
		}
		log.Info().Msg("Servers gracefully stopped")
	}

	return nil
}

// Shutdown gracefully stops the HTTP servers and the event hub. It is idempotent:
// only the first invocation performs the shutdown; subsequent calls return the
// cached result without side effects.
func (s *Server) Shutdown(ctx context.Context) error {
	if s == nil {
		return nil
	}
	s.shutdownOnce.Do(func() {
		var errs []error

		if s.shutdownStarted != nil {
			close(s.shutdownStarted)
		}

		if s.cancel != nil {
			s.cancel()
		}

		s.mu.RLock()
		publicSrv := s.publicSrv
		s.mu.RUnlock()

		if publicSrv != nil {
			if err := publicSrv.Shutdown(ctx); err != nil {
				errs = append(errs, fmt.Errorf("public server graceful shutdown failed: %w", err))
			}
		}
		if s.eventHub != nil {
			s.eventHub.Close()
		}
		if s.cronManager != nil {
			if err := s.cronManager.Shutdown(); err != nil {
				errs = append(errs, fmt.Errorf("cron manager shutdown failed: %w", err))
			}
		}

		s.shutdownErr = errors.Join(errs...)
	})
	return s.shutdownErr
}

// runWorkflowCronTrigger executes a scheduled workflow on behalf of WorkflowCronManager,
// participating in the activeExecutions mutual-exclusion guard. The run dir is
// resolved from the agent's configured run_dirs (first entry) so scheduled runs
// record a meaningful working directory instead of the backend process cwd.
func (s *Server) runWorkflowCronTrigger(ctx context.Context, agent *agentspec.Agent, chatID, prompt string, headless bool) error {
	agentID := ""
	if agent != nil {
		agentID = agent.Config.ID
	}
	if s.chatRunnerOffline(chatID) {
		log.Warn().Str("chatId", chatID).Msg("skip cron cycle: runner offline")
		return nil
	}
	execCtx, handle, running := s.beginExecution(chatID, agentID, true)
	if running {
		log.Warn().Str("chatId", chatID).Msg("skip cron cycle: execution already in flight")
		return nil
	}
	defer s.releaseExecution(chatID)
	defer handle.cancel()

	req := TriggerMessageRequest{Prompt: prompt, Headless: headless}
	if len(agent.Config.RunDirs) > 0 {
		req.RunDir = agent.Config.RunDirs[0]
		if s.repo != nil {
			if err := s.repo.UpdateAgentSession(chatID, agent.Config.ID, "", "", optional.Some(req.RunDir)); err != nil {
				log.Warn().Err(err).Str("chat_id", chatID).Msg("failed to update cron session run dir")
			}
		}
	}
	_, _, err := s.runWorkflow(execCtx, agent, chatID, req)
	return err
}

// Context returns the Server's root context (canceled on shutdown).
func (s *Server) Context() context.Context {
	if s == nil || s.ctx == nil {
		return context.Background()
	}
	return s.ctx
}

// EventHub returns the Server's SessionEventHub instance.
func (s *Server) EventHub() *SessionEventHub {
	return s.eventHub
}

// PublishSessionEvent broadcasts a session event if the event hub is initialized.
func (s *Server) PublishSessionEvent(chatID string, ev SessionEvent) {
	if s == nil || s.eventHub == nil || chatID == "" {
		return
	}
	s.eventHub.Publish(chatID, ev)
}

// BroadcastSessionEvent sends an event to all active session topics if the event hub is initialized.
func (s *Server) BroadcastSessionEvent(ev SessionEvent) {
	if s == nil || s.eventHub == nil {
		return
	}
	s.eventHub.Broadcast(ev)
}

// goBg runs fn in a background goroutine tracked by bgWG so callers (and test
// teardowns) can wait for in-flight async work to finish before cleaning up.
func (s *Server) goBg(fn func()) {
	s.bgWG.Add(1)
	go func() {
		defer s.bgWG.Done()
		fn()
	}()
}

func (s *Server) isSessionRunning(sess *dbmodels.Session) bool {
	if sess == nil {
		return false
	}
	if sess.ChatID != "" {
		if _, running := s.activeExecutions.Load(sess.ChatID); running {
			return true
		}
	}
	if s.workflowEngine != nil && sess.ChatID != "" {
		if s.workflowEngine.IsSessionExecuting(sess.ChatID) {
			return true
		}
	}
	if sess.IsRunning() {
		return true
	}
	if s.workflowRunRepo != nil && sess.ChatID != "" {
		if running, err := s.workflowRunRepo.HasRunningRunBySession(sess.ChatID); err == nil && running {
			return true
		}
	}
	return false
}

// quotaRetryInterval paces the retry of deferred quota resets.
var quotaRetryInterval = 60 * time.Second

// retryPendingQuotaResets retries the quota resets that could not finish
// (transient runner errors while the runner stayed connected, so no
// RunnerOnline event follows) for every online runner, until shutdown.
func (s *Server) retryPendingQuotaResets() {
	t := time.NewTicker(quotaRetryInterval)
	defer t.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-t.C:
			for _, id := range s.repo.PendingQuotaRunners() {
				if s.runnerOnline(id) {
					s.repo.ResetPendingQuotaSuspensions(id)
				}
			}
		}
	}
}

// onDirLockChanged is the dir lock's change hook.
func (s *Server) onDirLockChanged(chatID string) {
	s.subagentSig.locksChanged(s)
	// A writable subagent waiting for or taking the checkout changes state.
	go s.publishSubagentState(chatID)
	s.BroadcastSessionEvent(SessionEvent{
		ChatID: chatID,
		Type:   EventTypeStatus,
		Payload: map[string]any{
			"dirLock": s.dirLocks.StatusForChat(chatID),
		},
	})
}
