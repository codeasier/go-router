package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/codeasier/go-router/internal/adminapi"
	"github.com/codeasier/go-router/internal/attemptlog"
	"github.com/codeasier/go-router/internal/server"
	"github.com/codeasier/go-router/internal/singlepilot"
	adminstore "github.com/codeasier/go-router/internal/store"
	"github.com/codeasier/go-router/internal/version"
)

func main() { os.Exit(run()) }

// Return before exiting so owned journals close on listener failures, too.
func run() int {
	addr := flag.String("addr", ":20128", "inference listen address")
	adminAddr := flag.String("admin-addr", "", "optional management listener (numeric loopback address:port; requires -node-id and GO_ROUTER_MANAGEMENT_KEY)")
	adminConfigWrite := flag.Bool("management-config-write", false, "enable Linux configuration writes on -admin-addr; requires -config and GO_ROUTER_MANAGEMENT_WRITE_KEY")
	adminStore := flag.String("admin-store", "", "optional SQLite database for the minimal admin API on -admin-addr (providers, connections, usage summaries); requires -admin-addr")
	managedVolce := flag.Bool("managed-volce-chat", false, "serve native VolceAPI from managed configuration; requires -management-config-write, -generic-chat-journal and GO_ROUTER_VOLCE_CHAT_KEY")
	nodeID := flag.String("node-id", "", "stable, non-secret node ID for the management listener")
	configPath := flag.String("config", "", "optional local node metadata JSON; reload with SIGHUP on Unix unless managed writes are enabled")
	syntheticDir := flag.String("synthetic-journal", "", "opt in to local synthetic Chat using an initialized private journal directory; requires -config and numeric loopback -addr")
	genericBase := flag.String("generic-chat-base-url", "", "enable one operator-configured HTTPS Chat upstream; numeric loopback -addr only")
	genericProvider := flag.String("generic-chat-provider", "", "generic provider namespace")
	genericModels := flag.String("generic-chat-models", "", "comma-separated upstream model IDs")
	genericProtocol := flag.String("generic-chat-protocol", "", "custom connection upstream protocol: chat (default) or responses")
	chatMaxInFlight := flag.Int("chat-max-in-flight", singlepilot.DefaultMaxInFlight, "maximum admitted provider Chat/Responses/Messages requests (1-16384)")
	genericJournal := flag.String("generic-chat-journal", "", "existing private dispatch journal for the Chat pilot")
	var chatAliases chatAliasFlags
	flag.Var(&chatAliases, "chat-model-alias", "repeatable bare=canonical-provider/model for already configured Chat")
	volceModels := flag.String("volce-chat-models", "", "enable VolceAPI native Chat with these comma-separated upstream models")
	xaiModels := flag.String("xai-chat-models", "", "enable xAI API-key native Chat with these comma-separated models")
	xaiResponses := flag.Bool("xai-responses", false, "enable the text and ordinary function-call Responses translator for configured xAI API-key Chat models")
	var codex codexOptions
	codex.flags(flag.CommandLine)
	xiaomiModels := flag.String("xiaomi-chat-models", "", "enable Xiaomi Token Plan native Chat with these comma-separated models")
	xiaomiRegion := flag.String("xiaomi-chat-region", "", "Xiaomi Token Plan region: sgp (default), cn or ams")
	openCodeModels := flag.String("opencode-go-chat-models", "", "enable OpenCode Go API-key native Chat with these comma-separated models")
	openCodeConnection := flag.String("opencode-go-chat-connection", "", "stable, nonsecret operator connection ID for OpenCode Go Chat")
	initJournal := flag.String("init-synthetic-journal", "", "exclusively initialize a journal in an existing absolute private directory and exit")
	initChatJournal := flag.String("init-generic-chat-journal", "", "exclusively initialize a generic Chat journal and exit")
	initProviderJournal := flag.String("init-provider-journal", "", "exclusively initialize a provider dispatch journal and exit")
	var embeddings embeddingOptions
	embeddings.flags(flag.CommandLine)
	metricsAddr := flag.String("metrics-addr", "", "optional Prometheus metrics listener (numeric loopback address:port); serves /metrics and, with -pprof, /debug/pprof")
	pprofEnabled := flag.Bool("pprof", false, "mount /debug/pprof on -metrics-addr; disabled by default")
	drainTimeout := flag.Duration("drain-timeout", 10*time.Second, "graceful drain deadline for in-flight responses (1s to 10m)")
	ingressRate := flag.Float64("ingress-rate-limit", 0, "inference request rate limit in requests per second; 0 disables limiting (at most 100000)")
	ingressBurst := flag.Int("ingress-rate-burst", 0, "inference rate limit burst capacity in requests; 0 derives it from -ingress-rate-limit (1 to 100000)")
	allowPrivate := flag.Bool("allow-private-upstreams", false, "permit loopback, private, link-local, shared, reserved and multicast upstream addresses for operator-configured base URLs; development and test only")
	showVersion := flag.Bool("version", false, "print version and exit")
	printConfig := flag.Bool("print-config", false, "print the effective configuration with secrets redacted and exit")
	// applyConfiguration resolves this flag and GO_ROUTER_CONFIG_FILE.
	_ = flag.String("config-file", "", "optional YAML startup configuration file of serving flags; a command-line flag and then GO_ROUTER_<FLAG> override it")
	flag.Parse()
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	sources, err := applyConfiguration(flag.CommandLine)
	if err != nil {
		// The diagnostic names the flag or variable and never echoes a value.
		logger.Error("invalid configuration", "err", err)
		return 1
	}
	embeddings.allowPrivateUpstream = *allowPrivate

	if codex.loginRequested(flag.CommandLine) {
		if err := codex.login(flag.CommandLine); err != nil {
			logger.Error("Codex OAuth login failed", "err", err)
			return 1
		}
		return 0
	}
	if chatAliases.invalid {
		logger.Error("invalid explicit Chat model alias configuration")
		return 1
	}
	initProviderRequested := false
	flag.Visit(func(f *flag.Flag) {
		if f.Name == "init-provider-journal" {
			initProviderRequested = true
		}
	})
	if *initJournal != "" || *initChatJournal != "" || initProviderRequested {
		dir := *initJournal
		if *initChatJournal != "" {
			dir = *initChatJournal
		}
		if initProviderRequested {
			dir = *initProviderJournal
		}
		if flag.NFlag() != 1 || flag.NArg() != 0 {
			logger.Error("journal initialization is a standalone operation")
			return 1
		}
		j, err := attemptlog.Create(dir)
		if err != nil || j.Close() != nil {
			logger.Error("could not initialize dispatch journal")
			return 1
		}
		return 0
	}
	if *showVersion {
		fmt.Printf("go-router %s (commit %s, built %s)\n", version.Version, version.Commit, version.Date)
		return 0
	}
	if *printConfig {
		// Nothing has been opened yet: no listener, no journal, no upstream.
		export, err := exportConfiguration(flag.CommandLine, sources)
		if err != nil {
			logger.Error("could not export the effective configuration", "err", err)
			return 1
		}
		fmt.Println(string(export))
		return 0
	}

	// An explicitly empty native flag is a configuration error, not permission
	// to silently start the default empty server.
	emptyOpenCodeFlag := false
	flag.Visit(func(f *flag.Flag) {
		if (f.Name == "opencode-go-chat-models" || f.Name == "opencode-go-chat-connection") && f.Value.String() == "" {
			emptyOpenCodeFlag = true
		}
	})
	if emptyOpenCodeFlag {
		logger.Error("explicit OpenCode Go Chat flags must be nonempty")
		return 1
	}
	var key string
	var serviceKeys []string
	if *adminAddr != "" {
		key = os.Getenv("GO_ROUTER_MANAGEMENT_KEY")
		if raw, ok := os.LookupEnv("GO_ROUTER_MANAGEMENT_SERVICE_KEYS"); ok {
			// An explicitly set variable is a configuration statement, so an
			// empty or malformed entry is an error rather than a silent skip.
			serviceKeys = strings.Split(raw, ",")
		}
	}
	if *adminStore != "" && *adminAddr == "" {
		logger.Error("admin store requires the management listener")
		return 1
	}
	ingressAuth, err := ingressAuthenticator()
	if err != nil {
		// A fixed message: no key, path or value may reach the log.
		logger.Error("invalid ingress authentication configuration")
		return 1
	}
	if ingressAuth == nil && !loopbackListen(*addr) {
		logger.Warn("inference listener is not loopback and ingress authentication is not configured")
	}
	limiter, err := ingressLimiter(*ingressRate, *ingressBurst)
	if err != nil {
		// A fixed message: no configured value may reach the log.
		logger.Error("invalid ingress rate limit configuration")
		return 1
	}
	obs := newNodeObservability(logger).withIngress(ingressAuth).withLimiter(limiter)
	if *pprofEnabled && *metricsAddr == "" {
		logger.Error("pprof requires the metrics listener")
		return 1
	}
	if *drainTimeout < time.Second || *drainTimeout > 10*time.Minute {
		logger.Error("drain timeout must be between 1s and 10m")
		return 1
	}
	var metricsServer *server.Server
	if *metricsAddr != "" {
		metricsOptions := server.MetricsOptions{Addr: *metricsAddr, Metrics: obs.metrics, Pprof: *pprofEnabled}
		// Refuse a bad listener configuration before anything else is opened.
		if err := server.ValidateMetricsOptions(metricsOptions); err != nil {
			logger.Error("invalid metrics listener configuration", "err", err)
			return 1
		}
		if port, ok := listenPort(*metricsAddr); ok {
			if inferencePort, known := listenPort(*addr); known && inferencePort == port {
				logger.Error("metrics listener must not reuse the inference port")
				return 1
			}
			if *adminAddr != "" {
				if adminPort, known := listenPort(*adminAddr); known && adminPort == port {
					logger.Error("metrics listener must not reuse the management port")
					return 1
				}
			}
		}
		built, err := server.NewMetricsListener(metricsOptions)
		if err != nil {
			logger.Error("invalid metrics listener configuration", "err", err)
			return 1
		}
		metricsServer = built
	}
	var config *localConfiguration
	if *configPath != "" {
		config = newLocalConfiguration(*configPath, key)
	}
	inference := server.NewWithOptions(*addr, obs.inference())
	providerMode := false
	genericEnabled := *genericBase != "" || *genericProvider != "" || *genericModels != ""
	nativeChatEnabled := *volceModels != "" || *xaiModels != "" || *xiaomiModels != "" || *openCodeModels != ""
	var protocolSet, admissionSet bool
	flag.Visit(func(f *flag.Flag) {
		protocolSet = protocolSet || f.Name == "generic-chat-protocol"
		admissionSet = admissionSet || f.Name == "chat-max-in-flight"
	})
	if protocolSet && (!genericEnabled || (*genericProtocol != "chat" && *genericProtocol != "responses")) {
		logger.Error("generic-chat-protocol requires a generic connection and must be chat or responses")
		return 1
	}
	if *chatMaxInFlight < 1 || *chatMaxInFlight > singlepilot.MaxInFlightLimit || admissionSet && !genericEnabled && !nativeChatEnabled && !*managedVolce {
		logger.Error("chat-max-in-flight requires provider Chat and a limit from 1 to 16384")
		return 1
	}
	chatSettings := providerChatSettings{upstreamProtocol: *genericProtocol, maxInFlight: *chatMaxInFlight, allowPrivateUpstream: *allowPrivate}
	if len(chatAliases.definitions) != 0 && !genericEnabled && !nativeChatEnabled {
		logger.Error("Chat model aliases require explicitly configured Chat")
		return 1
	}
	headers, headersConfigured := os.LookupEnv("GO_ROUTER_GENERIC_CHAT_HEADERS_JSON")
	if headersConfigured && !genericEnabled {
		logger.Error("generic Chat outbound headers require the generic Chat pilot")
		return 1
	}
	embeddingsEnabled, modeErr := embeddingMode(flag.CommandLine)
	if modeErr != nil {
		logger.Error("invalid Embeddings serving mode", "err", modeErr)
		return 1
	}
	if *allowPrivate && !genericEnabled && !embeddingsEnabled {
		logger.Error("allow-private-upstreams requires an operator-configured upstream base URL")
		return 1
	}
	if *managedVolce {
		_, proxyConfigured := os.LookupEnv("GO_ROUTER_GENERIC_CHAT_STRICT_PROXY_URL")
		if !*adminConfigWrite || *genericJournal == "" || *syntheticDir != "" || genericEnabled || nativeChatEnabled ||
			*openCodeConnection != "" || *xiaomiRegion != "" || *xaiResponses || codex.requested(flag.CommandLine) || embeddingsEnabled || proxyConfigured {
			logger.Error("managed VolceAPI requires a journal, configuration writes and no other provider mode")
			return 1
		}
	}
	if *adminConfigWrite {
		if config == nil || *adminAddr == "" || (!*managedVolce && *syntheticDir == "") || embeddingsEnabled || flag.NArg() != 0 {
			logger.Error("managed configuration writes require -admin-addr, -config and a supported serving mode")
			return 1
		}
		config.writeKey = os.Getenv("GO_ROUTER_MANAGEMENT_WRITE_KEY")
		if *managedVolce {
			config.providerKey = os.Getenv("GO_ROUTER_VOLCE_CHAT_KEY")
			if config.providerKey == key || config.providerKey == config.writeKey || config.containsConfigSecret(*nodeID) {
				logger.Error("managed VolceAPI requires distinct credentials and a nonsecret node ID")
				return 1
			}
		}
		store, err := openManagedConfig(*configPath)
		if err != nil {
			logger.Error("cannot open managed node configuration directory", "err", err)
			return 1
		}
		defer store.Close()
		config.managed = &managedConfiguration{store: store}
	}
	var headersJSON *string
	if headersConfigured {
		headersJSON = &headers
	}
	if *xaiResponses && (*xaiModels == "" || flag.NArg() != 0) {
		logger.Error("xAI Responses requires xai-chat-models and no positional arguments")
		return 1
	}
	if *managedVolce {
		pilot, cleanup, err := prepareManagedVolce(*addr, *genericJournal, config, *chatMaxInFlight, obs)
		if err != nil {
			logger.Error("invalid managed VolceAPI configuration")
			return 1
		}
		inference = pilot
		providerMode = true
		defer cleanup()
	} else if codex.requested(flag.CommandLine) {
		if *syntheticDir != "" || *configPath != "" || *adminAddr != "" || *nodeID != "" || embeddingsEnabled || flag.NArg() != 0 {
			logger.Error("Codex requires local provider mode without synthetic, node configuration, management, Embeddings or positional arguments")
			return 1
		}
		var chat singlepilot.Routes
		if genericEnabled || nativeChatEnabled || *xiaomiRegion != "" || *openCodeConnection != "" || *genericJournal != "" {
			var cleanup func()
			var err error
			chat, cleanup, err = openProviderChat(*genericProvider, *genericModels, *genericBase, *volceModels, *xaiModels, *xiaomiModels, *xiaomiRegion, *genericJournal, headersJSON, openCodeGoFlags{models: *openCodeModels, connectionID: *openCodeConnection}, nil, *xaiResponses, chatSettings, obs, chatAliases.definitions...)
			if err != nil {
				logger.Error("invalid provider Chat configuration", "err", err)
				return 1
			}
			defer cleanup()
		}
		pilot, cleanup, err := prepareCodex(*addr, codex, chat, obs, chatAliases.definitions...)
		if err != nil {
			logger.Error("invalid Codex configuration", "err", err)
			return 1
		}
		inference = pilot
		providerMode = true
		defer cleanup()
	} else if embeddingsEnabled {
		var chat *embeddingChatFlags
		if genericEnabled || *genericJournal != "" || *volceModels != "" {
			chat = &embeddingChatFlags{
				provider: *genericProvider, models: *genericModels, base: *genericBase,
				journal: *genericJournal, headersJSON: headersJSON, volceModels: *volceModels, aliases: chatAliases.definitions,
				settings: chatSettings,
			}
		}
		pilot, cleanup, err := prepareEmbeddings(*addr, embeddings, chat, obs)
		if err != nil {
			logger.Error("invalid Embeddings configuration", "err", err)
			return 1
		}
		inference = pilot
		providerMode = true
		defer cleanup()
	} else if genericEnabled || *volceModels != "" || *xaiModels != "" || *xiaomiModels != "" || *xiaomiRegion != "" || *openCodeModels != "" || *openCodeConnection != "" || *genericJournal != "" {
		if *syntheticDir != "" || *configPath != "" || *adminAddr != "" || *nodeID != "" {
			logger.Error("provider Chat cannot be combined with synthetic, node configuration or management modes")
			return 1
		}
		// This executable has no trusted xAI OAuth provisioning/refresh adapter.
		// Static xAI flags must never implicitly opt in to OAuth.
		pilot, cleanup, err := prepareProviderChat(*addr, *genericProvider, *genericModels, *genericBase, *volceModels, *xaiModels, *xiaomiModels, *xiaomiRegion, *genericJournal, headersJSON, openCodeGoFlags{models: *openCodeModels, connectionID: *openCodeConnection}, nil, *xaiResponses, chatSettings, obs, chatAliases.definitions...)
		if err != nil {
			logger.Error("invalid provider Chat configuration", "err", err)
			return 1
		}
		inference = pilot
		providerMode = true
		defer cleanup()
	}
	if *syntheticDir != "" {
		var cleanup func()
		var err error
		inference, cleanup, err = prepareSynthetic(*addr, *syntheticDir, config, logger, obs)
		if err != nil {
			logger.Error("invalid synthetic configuration", "err", err)
			return 1
		}
		defer cleanup()
	}
	var reloads <-chan os.Signal
	if config != nil {
		var stopReload func()
		reloads, stopReload = reloadNotifications()
		defer stopReload()
		if config.managed != nil {
			// Catch SIGHUP without reloading: the HTTP writer owns this file.
			reloads = nil
		}
		if _, err := config.load(context.Background()); err != nil {
			logger.Error("invalid node configuration")
			return 1
		}
	}

	switch {
	case config != nil:
		// Readiness follows the published snapshot: no routable provider
		// configuration means the node is not ready, whatever the process state.
		if ready, reason := config.ready(); ready {
			obs.publishReadiness(true, "")
		} else {
			obs.publishReadiness(false, reason)
		}
	case providerMode:
		// Flag-configured modes refuse to start on invalid configuration, so a
		// running process has already proven routable routes.
		obs.publishReadiness(true, "")
	default:
		obs.publishReadiness(false, "no provider configuration")
	}

	var management *server.Server
	if *adminAddr != "" {
		managementObservability := obs.listener()
		opts := server.ManagementOptions{
			Addr:          *adminAddr,
			NodeID:        *nodeID,
			Key:           key,
			ServiceKeys:   serviceKeys,
			Identity:      config.identity,
			Observability: &managementObservability,
			Capabilities:  nodeCapabilities(flag.CommandLine),
		}
		if *adminConfigWrite {
			opts.WriteKey = config.writeKey
			opts.Config = &server.ManagementConfig{
				Validate: config.validateManaged,
				Apply:    config.applyManaged,
			}
		} else if *adminStore != "" {
			// The admin API is the write surface here: without this key every
			// mutation answers 403.
			opts.WriteKey = os.Getenv("GO_ROUTER_MANAGEMENT_WRITE_KEY")
		}
		// Refuse a bad listener configuration before opening any database.
		if err := server.ValidateManagementOptions(opts); err != nil {
			logger.Error("invalid management configuration", "err", err)
			return 1
		}
		if *adminStore != "" {
			db, err := adminstore.Open(context.Background(), adminstore.Options{Path: *adminStore})
			if err != nil {
				logger.Error("cannot open admin store", "err", err)
				return 1
			}
			defer db.Close()
			version, err := db.Version(context.Background())
			if err != nil {
				logger.Error("cannot read admin store schema version", "err", err)
				return 1
			}
			if version < adminstore.HeadVersion() {
				// The database belongs to go-router, and the migration is one
				// checksummed transaction that refuses anything it cannot verify.
				if err := db.Migrate(context.Background()); err != nil {
					logger.Error("cannot migrate admin store", "err", err)
					return 1
				}
				logger.Info("migrated admin store", "from", version, "to", adminstore.HeadVersion())
			}
			api, err := adminapi.New(db)
			if err != nil {
				logger.Error("cannot build the admin API", "err", err)
				return 1
			}
			opts.Admin = api
		}
		admin, err := server.NewManagementWithOptions(opts)
		if err != nil {
			logger.Error("invalid management configuration", "err", err)
			return 1
		}
		management = admin
	} else if *nodeID != "" {
		logger.Error("node ID requires a management listener")
		return 1
	}

	servers := []*server.Server{inference}
	if management != nil {
		servers = append(servers, management)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	// Run file reloads off the HTTP/shutdown path. A slow local read must
	// not delay shutting down the listeners, and cancellation prevents a
	// candidate returned by an interrupted read from being published.
	reloadCtx, stopReloading := context.WithCancel(ctx)
	defer stopReloading()
	if reloads != nil {
		go config.watch(reloadCtx, reloads, logger, func(changed bool, err error) {
			result := "unchanged"
			switch {
			case err != nil:
				result = "rejected"
			case changed:
				result = "applied"
			}
			if obs.metrics != nil {
				obs.metrics.ObserveConfigReload(result)
			}
			if ready, reason := config.ready(); ready {
				obs.publishReadiness(true, "")
			} else {
				obs.publishReadiness(false, reason)
			}
		})
	}
	logger.Info("starting go-router", "addr", *addr, "version", version.Version)
	if err := serve(ctx, servers, metricsServer, func() {
		stopReloading()
		config.fence()
	}, obs, *drainTimeout); err != nil {
		logger.Error("server failed", "err", err)
		return 1
	}
	logger.Info("stopped")
	return 0
}

// serve runs every listener and drains them together. A drain gates new requests
// and flips readiness before any listener closes, so an in-flight response is
// never truncated: Shutdown waits for it up to drainTimeout. The metrics
// listener closes last so a scraper can observe the drain itself.
func serve(ctx context.Context, servers []*server.Server, metricsServer *server.Server, beforeDrain func(), obs nodeObservability, drainTimeout time.Duration) error {
	errCh := make(chan error, len(servers)+1)
	for _, srv := range servers {
		go func() { errCh <- srv.ListenAndServe() }()
	}
	if metricsServer != nil {
		go func() { errCh <- metricsServer.ListenAndServe() }()
	}

	var failure error
	select {
	case <-ctx.Done():
	case err := <-errCh:
		if !errors.Is(err, http.ErrServerClosed) {
			failure = err
		}
	}

	beforeDrain()
	obs.beginDrain()
	started := time.Now()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), drainTimeout)
	defer cancel()
	// Drain every listener concurrently. One shared deadline must not let a slow
	// inference stream consume the whole budget and truncate a management reply.
	results := make(chan error, len(servers))
	for _, srv := range servers {
		go func(s *server.Server) { results <- s.Shutdown(shutdownCtx) }(srv)
	}
	forced := false
	for range servers {
		if err := <-results; err != nil {
			failure = errors.Join(failure, err)
			if errors.Is(err, context.DeadlineExceeded) {
				forced = true
			}
		}
	}
	obs.observeDrain(time.Since(started), forced)
	if metricsServer != nil {
		metricsCtx, cancelMetrics := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancelMetrics()
		failure = errors.Join(failure, metricsServer.Shutdown(metricsCtx))
	}
	return failure
}
