package serve

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/charmbracelet/log"
	"github.com/chirino/memory-service/internal/config"
	"github.com/chirino/memory-service/internal/dataencryption"
	"github.com/chirino/memory-service/internal/episodic"
	pb "github.com/chirino/memory-service/internal/generated/pb/memory/v1"
	grpcserver "github.com/chirino/memory-service/internal/grpc"
	"github.com/chirino/memory-service/internal/knowledge"
	"github.com/chirino/memory-service/internal/plugin/attach/encrypt"
	routedeveloper "github.com/chirino/memory-service/internal/plugin/route/developer"
	routeknowledge "github.com/chirino/memory-service/internal/plugin/route/knowledge"
	routesystem "github.com/chirino/memory-service/internal/plugin/route/system"
	storemetrics "github.com/chirino/memory-service/internal/plugin/store/metrics"
	registryattach "github.com/chirino/memory-service/internal/registry/attach"
	registrycache "github.com/chirino/memory-service/internal/registry/cache"
	registryembed "github.com/chirino/memory-service/internal/registry/embed"
	registryepisodic "github.com/chirino/memory-service/internal/registry/episodic"
	registryeventbus "github.com/chirino/memory-service/internal/registry/eventbus"
	registrymigrate "github.com/chirino/memory-service/internal/registry/migrate"
	registryroute "github.com/chirino/memory-service/internal/registry/route"
	registrystore "github.com/chirino/memory-service/internal/registry/store"
	registryvector "github.com/chirino/memory-service/internal/registry/vector"
	internalresumer "github.com/chirino/memory-service/internal/resumer"
	"github.com/chirino/memory-service/internal/security"
	"github.com/chirino/memory-service/internal/service"
	"github.com/chirino/memory-service/internal/tracing"
	"github.com/gin-gonic/gin"
	"go.opentelemetry.io/contrib/propagators/autoprop"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
	nooptrace "go.opentelemetry.io/otel/trace/noop"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Server holds the running server and its subsystems.
type Server struct {
	Config          *config.Config
	Store           registrystore.MemoryStore
	Router          *gin.Engine
	GRPCServer      *grpc.Server
	Running         *RunningServers
	TokenResolver   *security.TokenResolver
	closeManagement func(context.Context) error
	tracerProvider  *sdktrace.TracerProvider
	tp              trace.TracerProvider
	inboundProp     propagation.TextMapPropagator
	outboundProp    propagation.TextMapPropagator
}

// GetTokenResolver returns the TokenResolver used by this server, or nil if not yet built.
// Used by embedded MCP to call ConfigureEmbeddedMCP after BuildServer.
func GetTokenResolver(s *Server) *security.TokenResolver {
	if s == nil {
		return nil
	}
	return s.TokenResolver
}

// Shutdown gracefully shuts down the server.
// Order: management listener → main listener drain → tracer provider flush.
// Both listeners are drained before provider shutdown so that spans ending
// during either drain are exported rather than silently dropped.
// All three error values are joined and returned together.
func (s *Server) Shutdown(ctx context.Context) error {
	var mgmtErr error
	if s.closeManagement != nil {
		mgmtErr = s.closeManagement(ctx)
	}
	var runErr error
	if s.Running != nil {
		runErr = s.Running.Close(ctx)
	}
	var providerErr error
	if s.tracerProvider != nil {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		providerErr = s.tracerProvider.Shutdown(shutdownCtx)
	}
	return errors.Join(mgmtErr, runErr, providerErr)
}

// buildTracerProvider constructs a server-scoped TracerProvider.
//
// Tracing is enabled when either OTEL_EXPORTER_OTLP_ENDPOINT or
// OTEL_EXPORTER_OTLP_TRACES_ENDPOINT is set; when neither is set a noop
// provider is returned so the service behaves identically to before for
// untraced deployments.
//
// The resource merges the SDK default (service.name, telemetry.sdk.*) with any
// environment-supplied attributes (OTEL_SERVICE_NAME, OTEL_RESOURCE_ATTRIBUTES)
// so that operators can override the default service.name while the SDK default
// is preserved when no override is set.
//
// The QueryRedactingExporter wrapper is applied around the OTLP exporter to
// strip url.full query strings (presigned S3 signatures, OAuth tokens) before
// they leave the process.
//
// The participation-only sampler (ParentBased(NeverSample())) is preserved:
// memory-service never originates a trace and must only join sampled upstream
// traces.
func buildTracerProvider(ctx context.Context) (trace.TracerProvider, *sdktrace.TracerProvider, error) {
	endpoint := os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT")
	if endpoint == "" {
		endpoint = os.Getenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT")
	}
	if endpoint == "" {
		return nooptrace.NewTracerProvider(), nil, nil
	}
	exporter, err := otlptracehttp.New(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("tracing: create OTLP exporter: %w", err)
	}
	res, err := buildResource(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("tracing: create resource: %w", err)
	}
	sdkTP := sdktrace.NewTracerProvider(
		sdktrace.WithBatcher(tracing.NewQueryRedactingExporter(exporter)),
		sdktrace.WithResource(res),
		sdktrace.WithSampler(sdktrace.ParentBased(sdktrace.NeverSample())),
	)
	return sdkTP, sdkTP, nil
}

// buildResource constructs the OTel resource for this process by merging the
// SDK default resource (service.name, telemetry.sdk.*) with any
// environment-supplied attributes (OTEL_SERVICE_NAME, OTEL_RESOURCE_ATTRIBUTES).
// Environment values win the merge; SDK defaults are preserved when the
// corresponding env var is unset.
//
// Using resource.New(WithFromEnv()) alone silently drops resource.Default() so
// service.name is empty in untraced deployments without OTEL_SERVICE_NAME.
func buildResource(ctx context.Context) (*resource.Resource, error) {
	envRes, err := resource.New(ctx, resource.WithFromEnv())
	if err != nil {
		return nil, err
	}
	// Merge: env values (b) overwrite SDK defaults (a).
	merged, mergeErr := resource.Merge(resource.Default(), envRes)
	if mergeErr != nil {
		return nil, mergeErr
	}
	return merged, nil
}

// buildTracerProviderWithExporter constructs a TracerProvider that routes spans
// through QueryRedactingExporter into the provided exporter using a
// SimpleSpanProcessor (synchronous, no batching). It is used only in tests
// that need to inspect exported spans without a live OTLP endpoint.
// The resource is built by buildResource so OTEL_SERVICE_NAME is honoured and
// the SDK default service.name is preserved when the env var is unset.
func buildTracerProviderWithExporter(exporter sdktrace.SpanExporter) *sdktrace.TracerProvider {
	res, _ := buildResource(context.Background())
	return sdktrace.NewTracerProvider(
		sdktrace.WithSyncer(tracing.NewQueryRedactingExporter(exporter)),
		sdktrace.WithResource(res),
		sdktrace.WithSampler(sdktrace.AlwaysSample()),
	)
}

// buildInboundPropagator constructs the server's inbound TextMapPropagator.
// It reads OTEL_PROPAGATORS to select propagator formats (tracecontext, b3,
// jaeger, etc.). When OTEL_PROPAGATORS is unset the default is tracecontext
// and baggage, matching the previous hardcoded behaviour.
// The result is wrapped in ParticipatingPropagator so that Inject is a no-op
// on untraced requests — preventing phantom trace IDs from being forwarded to
// downstream services.
func buildInboundPropagator() propagation.TextMapPropagator {
	return tracing.NewParticipatingPropagator(autoprop.NewTextMapPropagator())
}

// buildOutboundPropagator constructs the propagator used by outbound clients
// (OpenAI, Qdrant, Infinispan, episodicQdrant, attachment source-URL, Prometheus stats).
// It honours OTEL_PROPAGATORS (via the same autoprop base as inbound) and strips
// the baggage key so internal baggage is never forwarded to third-party services.
// Inject is gated by ParticipatingPropagator so untraced requests inject nothing.
func buildOutboundPropagator() propagation.TextMapPropagator {
	return tracing.NewParticipatingPropagator(
		tracing.WithNoBaggage(autoprop.NewTextMapPropagator()),
	)
}

func resolveAttachmentStoreName(cfg *config.Config) (string, error) {
	return config.ResolveAttachmentStoreName(cfg)
}

// BuildServer initializes all subsystems without binding any network listeners.
func BuildServer(ctx context.Context, cfg *config.Config) (*Server, error) {
	// Initialize Prometheus metrics before startup validation because validation
	// can record unsafe-config acknowledgements. BDD starts scenario servers
	// concurrently under the race detector, so all goroutines must pass through
	// the metrics sync.Once before any validation path reads metric collectors.
	metricsLabels, err := security.ParseMetricsLabels(cfg.MetricsLabels)
	if err != nil {
		return nil, fmt.Errorf("invalid --metrics-labels: %w", err)
	}
	security.InitMetrics(metricsLabels)

	if err := validateStartupConfig(cfg); err != nil {
		return nil, err
	}
	if err := resolveUnixSocketAuth(cfg); err != nil {
		return nil, err
	}
	log.Info("Initializing memory service",
		"httpPort", cfg.Listener.Port,
		"httpSocket", strings.TrimSpace(cfg.Listener.UnixSocket),
		"db", cfg.DatastoreType,
		"cache", cfg.CacheType,
		"vector", cfg.VectorType,
		"embedding", cfg.EmbedType,
	)

	// Build a server-scoped TracerProvider. When OTEL_EXPORTER_OTLP_ENDPOINT is unset this
	// returns a noop provider so the service behaves identically to before for untraced requests.
	tp, sdkTP, err := buildTracerProvider(ctx)
	if err != nil {
		return nil, err
	}
	inboundProp := buildInboundPropagator()
	outboundProp := buildOutboundPropagator()
	// Thread the provider and outbound propagator into the loader context so plugin
	// loaders can retrieve them via ProviderFromContextOrNoop and
	// OutboundPropagatorFromContext.
	ctx = tracing.WithProviderContext(ctx, tp)
	ctx = tracing.WithOutboundPropagatorContext(ctx, outboundProp)

	// Initialize embedder early so vector store migrations can use the detected dimension
	var embedder registryembed.Embedder
	if cfg.SearchSemanticEnabled && cfg.EmbedType != "" && cfg.EmbedType != "none" {
		embedLoader, err := registryembed.Select(cfg.EmbedType)
		if err != nil {
			log.Warn("Embedder not available", "err", err)
		} else {
			embedder, err = embedLoader(ctx)
			if err != nil {
				log.Warn("Failed to initialize embedder", "err", err)
			} else if embedder != nil {
				// Update config with detected dimension for vector store initialization
				if cfg.OpenAIDimensions <= 0 {
					cfg.OpenAIDimensions = embedder.Dimension()
					log.Info("Auto-detected embedding dimension", "dimension", cfg.OpenAIDimensions)
					// Update the context with the modified config so migrations see the detected dimension
					ctx = config.WithContext(ctx, cfg)
				}
			}
		}
	}

	// Run migrations
	if err := registrymigrate.RunAll(ctx); err != nil {
		return nil, fmt.Errorf("migrations failed: %w", err)
	}

	// Initialize encryption service and inject into context so store loaders can read it.
	encSvc, err := dataencryption.New(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("failed to initialize encryption service: %w", err)
	}
	ctx = dataencryption.WithContext(ctx, encSvc)

	// S3 direct download bypasses the server, so encrypted attachments cannot be
	// decrypted on the fly. Fail fast when both options are active.
	if cfg.S3DirectDownload && encSvc.IsPrimaryReal() {
		return nil, fmt.Errorf("MEMORY_SERVICE_ATTACHMENTS_S3_DIRECT_DOWNLOAD=true is incompatible with encryption provider %q; S3 direct downloads bypass the server so attachments cannot be decrypted on the fly — disable direct download or use encryption-kind=plain", cfg.EncryptionProviders)
	}

	// Initialize cache and inject into context so store loaders can read it.
	if cacheLoader, err := registrycache.Select(cfg.CacheType); err != nil {
		log.Warn("Cache not available", "cache", cfg.CacheType, "err", err)
	} else if entriesCache, err := cacheLoader(ctx); err != nil {
		log.Warn("Failed to initialize cache", "cache", cfg.CacheType, "err", err)
	} else {
		ctx = registrycache.WithEntriesCacheContext(ctx, entriesCache)
	}

	// Initialize event bus
	eventBusLoader, err := registryeventbus.Select(cfg.EventBusType)
	if err != nil {
		return nil, fmt.Errorf("failed to select event bus: %w", err)
	}
	eventBus, err := eventBusLoader(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to initialize event bus: %w", err)
	}

	// Initialize store
	storeLoader, err := registrystore.Select(cfg.DatastoreType)
	if err != nil {
		return nil, err
	}
	primaryStore, err := storeLoader(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to initialize store: %w", err)
	}
	store := storemetrics.Wrap(primaryStore)

	// Set up gin
	gin.SetMode(gin.ReleaseMode)
	rateLimiter, err := security.NewRateLimiter(cfg)
	if err != nil {
		return nil, fmt.Errorf("rate limit configuration error: %w", err)
	}
	router, err := newConfiguredRouter(cfg, tp, inboundProp, outboundProp, routerOptions{
		rateLimiter:    rateLimiter,
		includePublic:  true,
		trustedProxies: cfg.TrustedProxyCIDRs,
	})
	if err != nil {
		return nil, err
	}

	// Initialize attachment store (optional).
	// "db" is a Java-parity alias: resolve to the store matching the configured datastore.
	var attachStore registryattach.AttachmentStore
	attachStoreName, err := resolveAttachmentStoreName(cfg)
	if err != nil {
		return nil, err
	}
	if attachStoreName != "" {
		attachLoader, err := registryattach.Select(attachStoreName)
		if err != nil {
			log.Warn("Attachment store not available", "err", err)
		} else {
			attachStore, err = attachLoader(ctx)
			if err != nil {
				log.Warn("Failed to initialize attachment store", "err", err)
			}
		}
	}
	// Wrap with encryption when the primary provider is real (not plain) and attachment
	// encryption is not explicitly disabled.
	if attachStore != nil && encSvc.IsPrimaryReal() && !cfg.EncryptionAttachmentsDisabled {
		attachStore, err = encrypt.Wrap(attachStore, encSvc)
		if err != nil {
			return nil, fmt.Errorf("failed to initialize attachment encryption: %w", err)
		}
	}

	// Initialize vector store (optional, for semantic search)
	// Note: embedder was already initialized earlier before migrations
	var vectorStore registryvector.VectorStore
	if cfg.VectorType == "sqlite" && cfg.DatastoreType != "sqlite" {
		return nil, fmt.Errorf("vector-kind=%q requires db-kind=sqlite", cfg.VectorType)
	}
	if cfg.SearchSemanticEnabled && cfg.VectorType != "" && cfg.VectorType != "none" {
		if embedder == nil {
			return nil, fmt.Errorf("vector store %q requires an embedding provider: set --embedding-kind to a value other than 'none'", cfg.VectorType)
		}
		vectorLoader, err := registryvector.Select(cfg.VectorType)
		if err != nil {
			log.Warn("Vector store not available", "err", err)
		} else {
			vectorStore, err = vectorLoader(ctx)
			if err != nil {
				log.Warn("Failed to initialize vector store", "err", err)
			}
		}
	}

	// Initialize response recorder store and cache-backed locator resolution.
	locatorStore, err := internalresumer.NewLocatorStore(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("failed to initialize response recorder locator store: %w", err)
	}
	resumerEnabled := locatorStore.Available()
	resumer := internalresumer.NewTempFileStore(cfg.ResolvedTempDir(), cfg.ResumerTempFileRetention, locatorStore)

	// Create shared token resolver and auth middleware.
	resolver, err := security.NewTokenResolver(cfg)
	if err != nil {
		return nil, fmt.Errorf("auth configuration error: %w", err)
	}
	auth := security.AuthMiddlewareWithAuthFailureRateLimiter(resolver, rateLimiter)
	authenticatedRateLimit := security.AuthenticatedRateLimitMiddleware(rateLimiter)
	userIDAsserter := security.NewUserIDAsserter(cfg.TrustedUserIDClients)
	// Store resolver on Server so callers like embedded MCP can configure it after build.
	var builtServer Server
	builtServer.TokenResolver = resolver

	// Initialize and mount episodic memory store + routes.
	episodicStore, episodicPolicy, err := initEpisodic(ctx, cfg, primaryStore)
	if err != nil {
		return nil, err
	}
	episodicTTL := service.NewEpisodicTTLService(episodicStore, store, eventBus, cfg.EpisodicTTLInterval, cfg.EpisodicEvictionBatchSize, cfg.EpisodicTombstoneRetention)
	episodicIdx := service.NewEpisodicIndexer(episodicStore, embedder, cfg.EpisodicIndexingInterval, cfg.EpisodicIndexingBatchSize)

	attachSigningKeys, signingKeysErr := encSvc.AttachmentSigningKeys(ctx)
	if signingKeysErr != nil {
		log.Warn("Attachment signing keys unavailable; signed download URLs disabled", "err", signingKeysErr)
	}

	// Register generated wrappers on the public router.
	registerAPIRoutes(router, auth, authenticatedRateLimit, userIDAsserter.HTTPMiddleware(), cfg, store, attachStore, attachSigningKeys, embedder, vectorStore, resumer, resumerEnabled, episodicStore, episodicPolicy, episodicIdx, eventBus)

	// Register developer frontend routes when enabled.
	if cfg.DeveloperFrontendEnabled {
		if err := routedeveloper.RegisterRoutes(router, cfg); err != nil {
			return nil, fmt.Errorf("failed to register developer frontend routes: %w", err)
		}
		log.Info("Developer frontend enabled", "path", "/developer", "dir", cfg.DeveloperFrontendDir)
	}

	if starter, ok := store.(interface {
		StartOutboxRelay(context.Context, registryeventbus.EventBus) error
	}); ok {
		if err := starter.StartOutboxRelay(ctx, eventBus); err != nil {
			return nil, fmt.Errorf("Failed to start outbox relay: %w", err)
		}
	}

	// Start background services
	indexer := service.NewBackgroundIndexer(store, embedder, vectorStore, cfg.VectorIndexerBatchSize)
	go indexer.Start(ctx)

	evictionSvc := service.NewEvictionService(store, eventBus, cfg.EvictionBatchSize, cfg.EvictionBatchDelay)
	go evictionSvc.Start(ctx)

	taskProc := service.NewTaskProcessor(store, vectorStore)
	taskProc.SetEpisodicStore(episodicStore, encSvc)
	taskProc.SetAttachmentStore(attachStore)
	go taskProc.Start(ctx)

	attachmentCleanup := service.NewAttachmentCleanupService(store, attachStore, cfg.AttachmentCleanupInterval)
	go attachmentCleanup.Start(ctx)

	go episodicTTL.Start(ctx)

	go episodicIdx.Start(ctx)

	// Set up knowledge clustering (if enabled). Clustering runs inside the
	// BackgroundIndexer after each embedding batch — no separate goroutine.
	if cfg.KnowledgeClusteringEnabled && cfg.DatastoreType == "postgres" && cfg.DBURL != "" && cfg.VectorType == "pgvector" && vectorStore != nil && vectorStore.IsEnabled() {
		knowledgeStore, err := knowledge.OpenPostgresKnowledgeStore(ctx, cfg.DBURL)
		if err != nil {
			log.Warn("Knowledge clustering: failed to open store", "err", err)
		} else {
			clusterer := knowledge.NewClusterer(
				knowledgeStore,
				cfg.KnowledgeClusteringDecay,
				10, // keywords per cluster
				knowledge.DBSCANConfig{
					Epsilon:   cfg.KnowledgeClusteringEpsilon,
					MinPoints: cfg.KnowledgeClusteringMinPts,
				},
			)
			indexer.SetClusterer(clusterer)

			// Register knowledge REST routes.
			knowledgeHandler := &routeknowledge.Handler{
				Store:     knowledgeStore,
				Clusterer: clusterer,
			}
			knowledgeHandler.RegisterRoutes(router, auth, authenticatedRateLimit)

			log.Info("Knowledge clustering enabled",
				"epsilon", cfg.KnowledgeClusteringEpsilon,
				"minPts", cfg.KnowledgeClusteringMinPts,
			)
		}
	}

	// Set up gRPC server with auth interceptors.
	grpcServer := grpc.NewServer(
		grpc.ChainUnaryInterceptor(grpcUnaryInterceptors(tp, inboundProp, outboundProp, resolver, rateLimiter, userIDAsserter, cfg)...),
		grpc.ChainStreamInterceptor(
			tracing.GRPCStreamServerInterceptor(tp, inboundProp, outboundProp),
			security.GRPCRequestIDStreamInterceptor(),
			security.GRPCOperationStreamInterceptor(),
			security.GRPCSourceRateLimitStreamInterceptor(rateLimiter),
			security.GRPCStreamInterceptorWithRateLimiter(resolver, rateLimiter),
			userIDAsserter.GRPCStreamInterceptor(),
			security.GRPCIdentityRateLimitStreamInterceptor(rateLimiter),
		),
	)
	pb.RegisterSystemServiceServer(grpcServer, &grpcserver.SystemServer{Config: cfg, Store: store})
	pb.RegisterConversationsServiceServer(grpcServer, &grpcserver.ConversationsServer{Store: store, EventBus: eventBus})
	pb.RegisterEntriesServiceServer(grpcServer, &grpcserver.EntriesServer{Store: store, EventBus: eventBus})
	pb.RegisterAdminEntriesServiceServer(grpcServer, &grpcserver.AdminEntriesServer{Store: store})
	pb.RegisterAdminConversationsServiceServer(grpcServer, &grpcserver.AdminConversationsServer{Store: store, Config: cfg})
	pb.RegisterConversationMembershipsServiceServer(grpcServer, &grpcserver.MembershipsServer{Store: store, EventBus: eventBus})
	pb.RegisterOwnershipTransfersServiceServer(grpcServer, &grpcserver.TransfersServer{Store: store})
	pb.RegisterSearchServiceServer(grpcServer, &grpcserver.SearchServer{Store: store, Config: cfg, Embedder: embedder, VectorStore: vectorStore})
	pb.RegisterMemoriesServiceServer(grpcServer, &grpcserver.MemoriesServer{
		Store:       episodicStore,
		Policy:      episodicPolicy,
		Config:      cfg,
		Embedder:    embedder,
		MemoryStore: store,
		EventBus:    eventBus,
	})
	pb.RegisterAdminMemoriesServiceServer(grpcServer, &grpcserver.AdminMemoriesServer{
		Store:       episodicStore,
		Policy:      episodicPolicy,
		Config:      cfg,
		Embedder:    embedder,
		MemoryStore: store,
		EventBus:    eventBus,
	})
	pb.RegisterAttachmentsServiceServer(grpcServer, &grpcserver.AttachmentsServer{
		Store:       store,
		AttachStore: attachStore,
		MaxBodySize: cfg.AttachmentMaxSize,
		Config:      cfg,
		SigningKeys: attachSigningKeys,
	})
	pb.RegisterResponseRecorderServiceServer(grpcServer, &grpcserver.ResponseRecorderServer{
		Resumer:  resumer,
		Store:    store,
		Config:   cfg,
		Enabled:  resumerEnabled,
		EventBus: eventBus,
	})
	pb.RegisterEventStreamServiceServer(grpcServer, &grpcserver.EventStreamServer{
		Store:          store,
		EventBus:       eventBus,
		Config:         cfg,
		UserIDAsserter: userIDAsserter,
		RateLimiter:    rateLimiter,
		EpisodicStore:  episodicStore,
	})
	pb.RegisterAdminCheckpointServiceServer(grpcServer, &grpcserver.AdminCheckpointServer{Store: store})
	pb.RegisterAdminMemoryKindServiceServer(grpcServer, &grpcserver.AdminMemoryKindServer{
		Store:     episodicStore,
		MainStore: store,
		Config:    cfg,
	})

	builtServer.Config = cfg
	builtServer.Store = store
	builtServer.Router = router
	builtServer.GRPCServer = grpcServer
	builtServer.tracerProvider = sdkTP
	builtServer.tp = tp
	builtServer.inboundProp = inboundProp
	builtServer.outboundProp = outboundProp
	return &builtServer, nil
}

type grpcPageRequest interface {
	GetPage() *pb.PageRequest
}

type grpcLimitRequest interface {
	GetLimit() int32
}

// grpcUnaryInterceptors returns the unary interceptor chain in execution order. Tests build the
// chain through this function so they exercise the production order.
func grpcUnaryInterceptors(
	tp trace.TracerProvider,
	inboundProp, outboundProp propagation.TextMapPropagator,
	resolver *security.TokenResolver,
	rateLimiter *security.RateLimiter,
	userIDAsserter *security.UserIDAsserter,
	cfg *config.Config,
) []grpc.UnaryServerInterceptor {
	return []grpc.UnaryServerInterceptor{
		tracing.GRPCUnaryServerInterceptor(tp, inboundProp, outboundProp),
		security.GRPCRequestIDUnaryInterceptor(),
		security.GRPCOperationUnaryInterceptor(),
		security.GRPCSourceRateLimitUnaryInterceptor(rateLimiter),
		security.GRPCUnaryInterceptorWithRateLimiter(resolver, rateLimiter),
		// Must follow authentication so the caller identity is available to the audit record.
		security.GRPCAdminAuditUnaryInterceptor(),
		userIDAsserter.GRPCUnaryInterceptor(),
		security.GRPCIdentityRateLimitUnaryInterceptor(rateLimiter),
		maxPageSizeUnaryInterceptor(cfg),
	}
}

func maxPageSizeUnaryInterceptor(cfg *config.Config) grpc.UnaryServerInterceptor {
	maxPageSize := cfg.EffectiveMaxPageSize()
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		ctx = config.WithContext(ctx, cfg)
		if paged, ok := req.(grpcPageRequest); ok && paged.GetPage() != nil {
			requested := paged.GetPage().GetPageSize()
			if requested < 0 || int64(requested) > int64(maxPageSize) {
				return nil, status.Errorf(codes.InvalidArgument, "page size must be between 1 and %d", maxPageSize)
			}
		}
		if limited, ok := req.(grpcLimitRequest); ok && limited.GetLimit() != 0 {
			requested := limited.GetLimit()
			if requested < 0 || int64(requested) > int64(maxPageSize) {
				return nil, status.Errorf(codes.InvalidArgument, "page size must be between 1 and %d", maxPageSize)
			}
		}
		return handler(ctx, req)
	}
}

// StartServer initializes all subsystems and starts HTTP+gRPC on a single port.
// Use cfg.HTTPPort=0 for a random port. Actual port: Server.Running.Port.
func StartServer(ctx context.Context, cfg *config.Config) (*Server, error) {
	srv, err := BuildServer(ctx, cfg)
	if err != nil {
		return nil, err
	}
	if err := validateManagementRouteExposure(cfg); err != nil {
		return nil, err
	}
	if err := validateNetworkTransportConfig(cfg); err != nil {
		return nil, err
	}

	if cfg.ManagementListenerEnabled {
		closeManagement, err := startManagementRoutes(cfg, srv.tp, srv.inboundProp, srv.outboundProp)
		if err != nil {
			return nil, err
		}
		srv.closeManagement = closeManagement
	} else {
		if err := loadManagementRoutes(srv.Router); err != nil {
			return nil, err
		}
	}

	// Start single-port HTTP+gRPC
	running, err := StartSinglePortHTTPAndGRPC(ctx, cfg.Listener, srv.Router, srv.GRPCServer)
	if err != nil {
		return nil, err
	}
	srv.Running = running

	log.Info("Server listening",
		"addr", srv.Running.Endpoint,
		"network", srv.Running.Network,
		"port", srv.Running.Port,
		"plaintext", cfg.Listener.EnablePlainText,
		"tls", cfg.Listener.EnableTLS,
	)

	routesystem.MarkReady()
	return srv, nil
}

type routerOptions struct {
	rateLimiter    *security.RateLimiter
	includePublic  bool
	trustedProxies string
}

// newConfiguredRouter creates a Gin router and attaches the base middleware chain.
// Both the public and management routers share this identical factory and base chain order,
// with tracing.HTTPMiddleware at position 1. Where public and management routers differ,
// routerOptions supplies the parameters without diverging the shared ordering.
func newConfiguredRouter(
	cfg *config.Config,
	tp trace.TracerProvider,
	inboundProp propagation.TextMapPropagator,
	outboundProp propagation.TextMapPropagator,
	opts routerOptions,
) (*gin.Engine, error) {
	router := newGinRouter()
	// gin.New() trusts every proxy until SetTrustedProxies is called, so both branches
	// must call it even with no CIDRs configured; otherwise ClientIP honors spoofed
	// X-Forwarded-For/X-Real-IP headers.
	if opts.includePublic {
		trustedProxies, err := parseTrustedProxyCIDRs(opts.trustedProxies)
		if err != nil {
			return nil, err
		}
		if err := router.SetTrustedProxies(trustedProxies); err != nil {
			return nil, fmt.Errorf("failed to configure trusted proxies: %w", err)
		}
	} else {
		_ = router.SetTrustedProxies(nil)
	}

	// 1. Tracing
	router.Use(tracing.HTTPMiddleware(tp, inboundProp, outboundProp))
	// 2. Request ID
	router.Use(security.RequestIDMiddleware())
	// 3. Operation Event
	if opts.includePublic {
		if cfg.ManagementAccessLog {
			router.Use(security.OperationEventMiddleware())
		} else {
			router.Use(security.OperationEventMiddleware("/health", "/ready", "/metrics"))
		}
	} else if cfg.ManagementAccessLog {
		router.Use(security.OperationEventMiddleware())
	}
	// 4. Recovery
	router.Use(security.OperationRecoveryMiddleware())
	// 5. Error Envelope
	router.Use(security.ErrorEnvelopeMiddleware())
	// 6. Source Rate Limiter (public only)
	if opts.includePublic && opts.rateLimiter != nil {
		router.Use(security.SourceRateLimitMiddleware(opts.rateLimiter))
	}
	// 7. Security Headers
	router.Use(securityHeadersMiddleware())
	// 8. Public-only tail middlewares
	if opts.includePublic {
		router.Use(security.MetricsMiddleware())
		router.Use(security.AdminAuditMiddleware(cfg.RequireJustification))
		router.Use(bodyReadTimeoutMiddleware(cfg.BodyReadTimeout, cfg.AttachmentBodyReadTimeout))
		router.Use(maxBodySizeMiddleware(cfg.MaxBodySize))
		router.Use(maxPageSizeMiddleware(cfg))
		if cfg.CORSEnabled {
			router.Use(corsMiddleware(cfg.CORSOrigins))
		}
	}

	return router, nil
}

// buildManagementRouter constructs the Gin router used by the management
// listener.  Callers must register routes after calling this function.
// tp, inboundProp, and outboundProp are used to mount the OTel HTTP middleware
// so that the management router participates in upstream traces (issue #523).
func buildManagementRouter(cfg *config.Config, tp trace.TracerProvider, inboundProp, outboundProp propagation.TextMapPropagator) (*gin.Engine, error) {
	return newConfiguredRouter(cfg, tp, inboundProp, outboundProp, routerOptions{
		includePublic: false,
	})
}

func startManagementRoutes(cfg *config.Config, tp trace.TracerProvider, inboundProp, outboundProp propagation.TextMapPropagator) (func(context.Context) error, error) {
	if !cfg.ManagementListenerEnabled {
		return nil, nil
	}

	mgmtRouter, err := buildManagementRouter(cfg, tp, inboundProp, outboundProp)
	if err != nil {
		return nil, fmt.Errorf("failed to configure management router: %w", err)
	}
	if err := loadManagementRoutes(mgmtRouter); err != nil {
		return nil, err
	}
	// Management listener shares TLS cert/key with the main listener.
	mgmtCfg := cfg.ManagementListener
	mgmtCfg.TLSCertFile = cfg.Listener.TLSCertFile
	mgmtCfg.TLSKeyFile = cfg.Listener.TLSKeyFile
	mgmtCfg.TLSSelfSigned = cfg.Listener.TLSSelfSigned
	_, closeManagement, err := startManagementServer(mgmtCfg, mgmtRouter)
	if err != nil {
		return nil, fmt.Errorf("failed to start management server: %w", err)
	}
	return closeManagement, nil
}

func loadManagementRoutes(router *gin.Engine) error {
	for _, loader := range registryroute.ManagementRouteLoaders() {
		if err := loader(router); err != nil {
			return fmt.Errorf("failed to load management routes: %w", err)
		}
	}
	return nil
}

// initEpisodic initializes the episodic memory store and OPA policy engine.
// Returns nil, nil, nil when the episodic store is not available for the configured datastore.
func initEpisodic(ctx context.Context, cfg *config.Config, primaryStore registrystore.MemoryStore) (registryepisodic.EpisodicStore, *episodic.PolicyEngine, error) {
	type colocatedEpisodicStoreProvider interface {
		NewEpisodicStore(context.Context) (registryepisodic.EpisodicStore, error)
	}

	var eStore registryepisodic.EpisodicStore
	var err error
	if provider, ok := primaryStore.(colocatedEpisodicStoreProvider); ok {
		eStore, err = provider.NewEpisodicStore(ctx)
	} else {
		var loader registryepisodic.Loader
		loader, err = registryepisodic.Select(cfg.DatastoreType)
		if err != nil {
			log.Warn("Episodic store not available for datastore", "datastore", cfg.DatastoreType, "err", err)
			return nil, nil, nil
		}
		eStore, err = loader(ctx)
	}
	if err != nil {
		log.Warn("Failed to initialize episodic store", "err", err)
		return nil, nil, nil
	}

	policy, err := episodic.NewPolicyEngine(ctx, cfg.PolicyImportPath)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to initialize episodic OPA policy engine: %w", err)
	}
	if err := episodic.ImportKindVersions(ctx, eStore, cfg.PolicyImportPath); err != nil {
		return nil, nil, fmt.Errorf("failed to import episodic memory kinds: %w", err)
	}
	return eStore, policy, nil
}
