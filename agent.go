package agentsdk

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/airlockrun/agentsdk/internal/binding"

	"github.com/airlockrun/agentsdk/wire"
	_ "github.com/lib/pq" // register "postgres" driver for agent.DB()
	"go.uber.org/zap"
)

// Config holds configuration for creating an Agent.
type Config struct {
	noUnkeyedLiterals

	Description string      // required — shown to users in the Airlock UI
	ToolUsage   []ToolUsage // ordered, access-scoped help for inspecting and using app tools
	// Icon identifies the app in the Airlock UI (app list, sidebar, header).
	// It accepts one emoji, including multi-codepoint sequences, not an image
	// URL, HTML, or an icon-library name. Choose an emoji for the app's domain.
	// Empty or invalid values leave the stored icon unchanged during sync.
	Icon         string
	Capabilities Capabilities
	// FileCache configures disposable local storage for immutable file reads.
	FileCache FileCacheConfig
}

type agentPhase uint8

const (
	agentDefining agentPhase = iota
	agentInitializing
	agentStarting
	agentRunning
	agentClosed
)

// Agent is a long-lived singleton, one per container. New creates it in the
// definition phase; Serve starts its runtime after registrations are complete.
type Agent struct {
	phaseM sync.RWMutex
	phase  agentPhase

	agentID      string
	apiURL       string
	token        string
	description  string
	icon         string
	capabilities Capabilities
	httpClient   *http.Client
	client       *airlockClient
	fileCache    *fileCache

	db               *AgentDB
	uiChangeTopics   map[string]uiChangeScope
	uiChangeStreams  chan struct{}
	uiChangesContext context.Context
	uiChangesCancel  context.CancelFunc
	uiChangeSignals  *uiChangeSignals
	databaseURL      string

	sensitiveSet  map[string]struct{}
	sensitiveM    sync.RWMutex
	registrationM sync.Mutex
	frozen        bool

	tools            map[string]*registeredTool
	agentDefinitions map[string]*registeredAgent
	webhooks         map[string]*Webhook
	jobs             map[jobKey]*registeredJob
	jobCrons         map[string]*registeredJobCron
	routes           map[string]*Route
	auths            map[string]*Connection
	mcps             map[string]*MCP
	apps             map[string]wire.AppDef
	changeHandlers   map[string]func(context.Context, ResourceChange) error
	envVars          map[string]*EnvVar
	envConfig        wire.EnvConfigSnapshot
	topics           map[string]*Topic
	staticAssets     map[string]*StaticAsset
	directories      []*directory // registration order; longest-prefix wins at lookup
	connectors       map[string]*Connector

	toolUsage        []ToolUsage
	suggestedPrompts []wire.SuggestedPrompt
	modelSlots       []*ModelSlot // named model slots; see RegisterModel
	startHooks       []startHook

	// Airlock-owned state: discovered server-side at sync time and pushed
	// back via syncResponse. /refresh re-runs sync to pick up changes
	// (e.g. MCP OAuth completion) without restarting the container.
	syncMu            sync.RWMutex
	promptData        wire.PromptData // platform URLs, filled by applySyncResponse
	publicStorageBase string          // base URL for AccessPublic zone reads (subdomain or host-level fallback)

	// bg holds the rolling "background" run used for model calls made with
	// no dispatcher-bound ctx. See background.go.
	bg backgroundState
}

// ErrAgentURLUnavailable means the agent's public URL is not available from
// the current value or context. Serve syncs with Airlock before accepting
// requests, so deployed handlers normally have a URL; tests that call Handler
// directly may need to sync first or omit absolute links.
var ErrAgentURLUnavailable = errors.New("agentsdk: agent URL is unavailable")

// AgentURL returns the agent's public origin, e.g. https://todo.example.com.
// Use relative paths such as "/auth" for links within the same agent UI; use
// AgentURL only when an absolute URL leaves the current request context, such
// as emails, third-party callbacks, or messages.
func (a *Agent) AgentURL() (string, error) {
	if !a.runtimeAvailable() {
		return "", a.runtimeUnavailable("AgentURL")
	}
	a.syncMu.RLock()
	defer a.syncMu.RUnlock()
	if a.promptData.AgentRouteURL == "" {
		return "", ErrAgentURLUnavailable
	}
	return a.promptData.AgentRouteURL, nil
}

// AgentURLFromContext returns AgentURL for the agent bound to ctx.
func AgentURLFromContext(ctx context.Context) (string, error) {
	a := AgentFromContext(ctx)
	if a == nil {
		return "", ErrAgentURLUnavailable
	}
	return a.AgentURL()
}

// AgentFromContext returns the *Agent associated with a handler's ctx.
// Returns nil if ctx wasn't produced by a handler (e.g. a plain
// context.Background() in test code).
func AgentFromContext(ctx context.Context) *Agent {
	if r := runFromContext(ctx); r != nil {
		return r.agent
	}
	if l := lazyRunFromContext(ctx); l != nil {
		return l.agent
	}
	return nil
}

// New creates an Agent for dependency wiring and registrations. It performs no
// database, network, credential, migration, or other runtime initialization;
// Serve starts the runtime after declarations are complete. Panics if
// Config.Description is empty.
func New(cfg Config) *Agent {
	if strings.TrimSpace(cfg.Description) == "" {
		panic("agentsdk: Config.Description is required")
	}
	return newAgentRegistrationState(cfg)
}

func (a *Agent) initializeRuntime(mode migrationMode, downTo int64) {
	agentID := requireEnv("AIRLOCK_AGENT_ID")
	apiURL := requireEnv("AIRLOCK_API_URL")
	token := requireEnv("AIRLOCK_AGENT_TOKEN")
	dsn := requireEnv("AIRLOCK_DB_URL")

	sqlDB, err := sql.Open("postgres", dsn)
	if err != nil {
		panic("agentsdk: failed to open database: " + err.Error())
	}
	if err := pingDatabase(sqlDB); err != nil {
		_ = sqlDB.Close()
		panic("agentsdk: failed to connect to database: " + err.Error())
	}

	a.agentID = agentID
	a.apiURL = apiURL
	a.token = token
	a.httpClient = &http.Client{}
	a.db.db = sqlDB
	a.databaseURL = dsn
	a.client = newAirlockClient(apiURL, token, a.httpClient)
	a.AddSensitive(token)
	a.runtimeInitialized()
	a.autoMigrate(mode, downTo)
}

func newAgentRegistrationState(cfg Config) *Agent {
	usage := make([]ToolUsage, len(cfg.ToolUsage))
	for i, entry := range cfg.ToolUsage {
		validateToolUsage(&entry)
		entry.Access = append([]Access(nil), entry.Access...)
		usage[i] = entry
	}
	uiContext, uiCancel := context.WithCancel(context.Background())
	a := &Agent{
		fileCache:        newFileCache(cfg.FileCache),
		phase:            agentDefining,
		description:      cfg.Description,
		toolUsage:        usage,
		icon:             cfg.Icon,
		capabilities:     cfg.Capabilities,
		sensitiveSet:     make(map[string]struct{}),
		tools:            make(map[string]*registeredTool),
		agentDefinitions: make(map[string]*registeredAgent),
		webhooks:         make(map[string]*Webhook),
		jobs:             make(map[jobKey]*registeredJob),
		jobCrons:         make(map[string]*registeredJobCron),
		routes:           make(map[string]*Route),
		auths:            make(map[string]*Connection),
		mcps:             make(map[string]*MCP),
		apps:             make(map[string]wire.AppDef),
		envVars:          make(map[string]*EnvVar),
		topics:           make(map[string]*Topic),
		staticAssets:     make(map[string]*StaticAsset),
		connectors:       make(map[string]*Connector),
		uiChangeTopics:   make(map[string]uiChangeScope),
		uiChangeStreams:  make(chan struct{}, 64),
		uiChangesContext: uiContext,
		uiChangesCancel:  uiCancel,
		uiChangeSignals:  newUIChangeSignals(),
	}
	a.db = &AgentDB{agent: a}
	// Framework-owned scratch directory — used by run_js output truncation
	// and generated media. Builders may RegisterDirectory("tmp", ...); the
	// register helper preserves the framework's caps (the description may
	// still be supplied) so both sides share the same directory.
	a.directories = append(a.directories, &directory{
		Path:           reservedTmpPath,
		Read:           AccessUser,
		Write:          AccessUser,
		List:           AccessUser,
		Description:    "Ephemeral scratch (auto-managed by the framework — truncated tool output, generated media).",
		RetentionHours: 72, // sweeper drops files older than 3 days
	})
	return a
}

func (a *Agent) runtimeUnavailable(operation string) error {
	return fmt.Errorf("agentsdk: %s is unavailable before the agent runtime starts", operation)
}

func (a *Agent) requireRuntime(operation string) {
	if !a.runtimeAvailable() {
		panic(a.runtimeUnavailable(operation).Error())
	}
}

func (a *Agent) runtimeAvailable() bool {
	a.phaseM.RLock()
	defer a.phaseM.RUnlock()
	return a.phase == agentStarting || a.phase == agentRunning
}

func (a *Agent) beginStart() error {
	a.phaseM.Lock()
	defer a.phaseM.Unlock()
	if a.phase != agentDefining {
		return errors.New("agentsdk: agent runtime can only start once")
	}
	a.phase = agentInitializing
	return nil
}

func (a *Agent) runtimeInitialized() {
	a.phaseM.Lock()
	defer a.phaseM.Unlock()
	if a.phase != agentInitializing {
		panic("agentsdk: invalid runtime initialization transition")
	}
	a.phase = agentStarting
}

func (a *Agent) finishStart() {
	a.phaseM.Lock()
	defer a.phaseM.Unlock()
	if a.phase != agentStarting {
		panic("agentsdk: invalid runtime start transition")
	}
	a.phase = agentRunning
}

func (a *Agent) markClosed() {
	a.phaseM.Lock()
	defer a.phaseM.Unlock()
	a.phase = agentClosed
}

// Logger returns the zap logger for the current handler invocation.
// Bind it once at handler entry — `log := a.Logger(ctx)` — and use it
// throughout; the ctx is consumed here to resolve the run, so callers
// don't thread it per line.
//
// When ctx carries a run, the returned logger is tagged with
// run_id/agent_id and tees every line two ways: structured JSON to
// container stdout (what an enterprise log pipeline scrapes) and a
// bounded per-run buffer that Airlock keeps as the run's log record
// (a failed run's copy also feeds the Fix-this-error builder). Outside
// a run (init, migrations, detached goroutines) it returns the plain
// stdout logger — no run to attach to.
// On LoggingOff HTTP routes, logging alone does not materialize a run or retain
// audit telemetry; the returned logger writes only to container stdout.
//
// It is a real *zap.Logger: use zap.String/zap.Int/zap.Error/... for
// structured fields, and the level-named methods (Info/Warn/Error/Debug)
// for severity.
func (a *Agent) Logger(ctx context.Context) *zap.Logger {
	if lazy := lazyRunFromContext(ctx); lazy != nil && lazy.loggingOff {
		return agentLogger()
	}
	if r := a.runForCall(ctx); r != nil {
		return r.runLogger()
	}
	return agentLogger()
}

// DB returns the Agent's owned database pool.
// AgentDB implements the same DBTX interface that sqlc-generated New()
// takes, so `mygen.New(agent.DB())` works unchanged. The wrapper is the
// extension point through which the framework can later record query
// activity onto the run carried by ctx.
func (a *Agent) DB() *AgentDB {
	return a.db
}

// Close releases the file cache and database pool. Serve calls Close
// when it stops; tests that call Start directly should also close the Agent.
func (a *Agent) Close() error {
	if !a.runtimeAvailable() {
		return a.runtimeUnavailable("Close")
	}
	return a.closeRuntime()
}

func (a *Agent) closeRuntime() error {
	a.markClosed()
	a.stopUIChanges()
	err := a.fileCache.close()
	if a.db == nil || a.db.db == nil {
		return err
	}
	return errors.Join(err, a.db.db.Close())
}

func pingDatabase(db *sql.DB) error {
	var err error
	for attempt := 1; attempt <= 3; attempt++ {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		err = db.PingContext(ctx)
		cancel()
		if err == nil || !isTransientConnError(err) {
			return err
		}
		if attempt < 3 {
			time.Sleep(time.Duration(attempt) * 150 * time.Millisecond)
		}
	}
	return err
}

// applySyncResponse atomically stores the platform-supplied promptData
// + MCP discovery results + public storage base URL returned by an
// Airlock sync round-trip. Called both at startup (from
// syncWithAirlock in sync.go) and on /refresh.
//
// A zero-value promptData is an incompatible wire response. Panic so the
// operator sees the sync failure instead of a broken empty system prompt.
func (a *Agent) applySyncResponse(resp wire.SyncResponse) {
	if resp.PromptData.AgentRouteURL == "" {
		panic("agentsdk: applySyncResponse: empty promptData.agentRouteUrl; Airlock and agentsdk versions are incompatible")
	}
	validateSyncedBindings(resp)
	a.syncMu.Lock()
	a.promptData = resp.PromptData
	a.publicStorageBase = resp.PublicStorageBase
	a.syncMu.Unlock()
}

func validateSyncedBindings(resp wire.SyncResponse) {
	seenJS := make(map[string]string)
	seenDirect := make(map[string]string)
	check := func(owner string, paths map[string]binding.Path) {
		for canonical, path := range paths {
			if js := path.JS(); js != "" {
				if previous, ok := seenJS[js]; ok {
					panic(fmt.Sprintf("agentsdk: synced capability collision %q between %s and %s", js, previous, owner))
				}
				seenJS[js] = owner + "/" + canonical
			}
			direct := path.Direct()
			if previous, ok := seenDirect[direct]; ok {
				panic(fmt.Sprintf("agentsdk: synced capability collision %q between %s and %s", direct, previous, owner))
			}
			seenDirect[direct] = owner + "/" + canonical
		}
	}
	for slug, schemas := range resp.MCPSchemas {
		names := make([]string, len(schemas))
		for i, schema := range schemas {
			names[i] = schema.Name
		}
		paths, err := binding.External(binding.MCP, slug, slug, names)
		if err != nil {
			panic(fmt.Sprintf("agentsdk: synced MCP %q: %v", slug, err))
		}
		check("mcp "+slug, paths)
	}
}

// publicStorageBaseSnapshot returns the cached public-storage base URL.
// Mutex-guarded so concurrent /refresh writes don't race the read.
func (a *Agent) publicStorageBaseSnapshot() string {
	a.syncMu.RLock()
	defer a.syncMu.RUnlock()
	return a.publicStorageBase
}

func requireEnv(key string) string {
	v := os.Getenv(key)
	if v == "" {
		panic("agentsdk: required environment variable " + key + " is not set")
	}
	return v
}
