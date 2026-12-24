package bdd

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/chirino/memory-service/internal/buildcaps"
	"github.com/chirino/memory-service/internal/cmd/serve"
	"github.com/chirino/memory-service/internal/config"
	"github.com/chirino/memory-service/internal/testutil/cucumber"
	"github.com/chirino/memory-service/internal/testutil/testmongo"
	"github.com/chirino/memory-service/internal/testutil/testqdrant"
	"github.com/chirino/memory-service/internal/testutil/testredis"
	"github.com/cucumber/godog"
	"github.com/stretchr/testify/require"
)

// mongoSkipFeatures lists feature files that cannot run on MongoDB.
var mongoSkipFeatures = map[string]bool{
	"sse-events-rest.feature":        true,
	"sse-events-replay-rest.feature": true,
}

func TestFeaturesMongo(t *testing.T) {
	var missing []string
	if !buildcaps.MongoDB {
		missing = append(missing, "mongo")
	}
	if !buildcaps.Redis {
		missing = append(missing, "redis")
	}
	if !buildcaps.Qdrant {
		missing = append(missing, "qdrant")
	}
	if len(missing) > 0 {
		requireCapabilities(t, missing...)
	}

	mongoURL := testmongo.StartMongo(t)
	redisURL := testredis.StartRedis(t)
	qdrantHost := testqdrant.StartQdrant(t)
	prom := NewMockPrometheus(t)

	cfg := defaultBDDConfig()
	cfg.Mode = config.ModeTesting
	cfg.DatastoreType = "mongo"
	cfg.AttachType = "fs"
	cfg.AttachFSDir = t.TempDir()
	cfg.DBURL = mongoURL
	cfg.CacheType = "redis"
	cfg.RedisURL = redisURL
	cfg.VectorType = "qdrant"
	cfg.QdrantHost = qdrantHost
	cfg.EncryptionDBDisabled = true
	cfg.EncryptionAttachmentsDisabled = true
	cfg.AdminUsers = bddAdminUsers()
	cfg.AuditorUsers = bddAuditorUsers()
	cfg.IndexerUsers = bddIndexerUsers()
	cfg.PrometheusURL = prom.Server.URL
	cfg.Listener.Port = 0
	cfg.Listener.EnableTLS = false
	ctx := config.WithContext(context.Background(), &cfg)

	srv, err := serve.StartServer(ctx, &cfg)
	require.NoError(t, err)
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })

	apiURL := fmt.Sprintf("http://localhost:%d", srv.Running.Port)
	grpcAddr := fmt.Sprintf("localhost:%d", srv.Running.Port)

	// Discover feature files: main REST features/ + features-qdrant/ + features-encrypted/
	resourcesDir := "testdata"
	featureFiles := collectRESTFeatureFiles(t, resourcesDir, mongoSkipFeatures)

	// Add subdirectory features
	subdirPatterns := []string{"features-qdrant", "features-encrypted"}
	for _, subdir := range subdirPatterns {
		subFiles, _ := filepath.Glob(filepath.Join(resourcesDir, subdir, "*.feature"))
		featureFiles = append(featureFiles, subFiles...)
	}
	featureFiles = append(featureFiles, filepath.Join(resourcesDir, "features-grpc", "entries-seq-retry-grpc.feature"))
	featureFiles = append(featureFiles, filepath.Join(resourcesDir, "features-grpc", "memories-grpc.feature"))
	featureFiles = append(featureFiles, filepath.Join(resourcesDir, "features-grpc", "sharing-grpc.feature"))
	featureFiles = append(featureFiles, filepath.Join(resourcesDir, "features-grpc", "attachment-idempotency-grpc.feature"))
	featureFiles = append(featureFiles,
		filepath.Join(resourcesDir, "features-mongo", "entries-seq-retry-archive-rest.feature"),
		filepath.Join(resourcesDir, "features-mongo", "entries-seq-retry-archive-grpc.feature"),
	)
	featureFiles = filterSerialFeatures(featureFiles, false)
	require.NotEmpty(t, featureFiles, "No feature files found")

	// Configure godog options
	opts := cucumber.DefaultOptions()
	opts.Concurrency = bddScenarioConcurrency()
	for _, arg := range os.Args[1:] {
		if arg == "-test.v=true" || arg == "-test.v" || arg == "-v" {
			opts.Format = "pretty"
		}
	}

	for _, featurePath := range featureFiles {
		name := strings.TrimSuffix(filepath.Base(featurePath), ".feature")
		if mongoSkipFeatures[name] {
			t.Run(name, func(t *testing.T) {
				t.Skipf("Skipped: requires Postgres-only features")
			})
			continue
		}
		t.Run(name, func(t *testing.T) {
			clearFeatureDB(t, &MongoTestDB{DBURL: mongoURL})

			o := opts
			o.TestingT = t
			o.Paths = []string{featurePath}
			defer cucumber.ApplyReportOptions(&o, t.Name())()

			suite := cucumber.NewTestSuite()
			suite.APIURL = apiURL
			suite.TestingT = t
			suite.Context = &cfg
			suite.DB = &MongoTestDB{DBURL: mongoURL}
			suite.Extra["mockPrometheus"] = prom
			suite.Extra["grpcAddr"] = grpcAddr

			status := godog.TestSuite{
				Name:                name,
				Options:             &o,
				ScenarioInitializer: suite.InitializeScenario,
			}.Run()
			if status != 0 {
				t.Fail()
			}
		})
	}
}
