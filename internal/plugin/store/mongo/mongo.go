//go:build !nomongo

package mongo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/chirino/memory-service/internal/service/eventstream"
	"reflect"
	"sort"
	"strings"
	"time"

	"github.com/charmbracelet/log"
	"github.com/chirino/memory-service/internal/config"
	"github.com/chirino/memory-service/internal/dataencryption"
	coreepisodic "github.com/chirino/memory-service/internal/episodic"
	"github.com/chirino/memory-service/internal/model"
	registrycache "github.com/chirino/memory-service/internal/registry/cache"
	registrymigrate "github.com/chirino/memory-service/internal/registry/migrate"
	registrystore "github.com/chirino/memory-service/internal/registry/store"
	"github.com/chirino/memory-service/internal/security"
	"github.com/chirino/memory-service/internal/txscope"
	"github.com/google/uuid"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

func init() {
	registrystore.Register(registrystore.Plugin{
		Name: "mongo",
		Loader: func(ctx context.Context) (registrystore.MemoryStore, error) {
			cfg := config.FromContext(ctx)
			opts := options.Client().ApplyURI(cfg.DBURL)
			if cfg.DBMaxOpenConns > 0 {
				opts.SetMaxPoolSize(uint64(cfg.DBMaxOpenConns))
			}
			if cfg.DBMaxIdleConns > 0 {
				opts.SetMinPoolSize(uint64(cfg.DBMaxIdleConns))
			}
			client, err := mongo.Connect(opts)
			if err != nil {
				return nil, fmt.Errorf("failed to connect to MongoDB: %w", err)
			}
			if err := client.Ping(ctx, nil); err != nil {
				return nil, fmt.Errorf("failed to ping MongoDB: %w", err)
			}
			if err := requireMongoTransactionTopology(ctx, client); err != nil {
				return nil, err
			}

			dbName := "memory_service"
			store := &MongoStore{
				client:       client,
				db:           client.Database(dbName),
				cfg:          cfg,
				entriesCache: registrycache.EntriesCacheFromContext(ctx),
			}
			if !cfg.EncryptionDBDisabled {
				store.enc = dataencryption.FromContext(ctx)
			}
			return store, nil
		},
	})

	registrymigrate.Register(registrymigrate.Plugin{Order: 100, Migrator: &mongoMigrator{}})
}

type mongoMigrator struct{}

func (m *mongoMigrator) Name() string { return "mongo-schema" }
func (m *mongoMigrator) Migrate(ctx context.Context) error {
	cfg := config.FromContext(ctx)
	if cfg != nil && !cfg.DatastoreMigrateAtStart {
		return nil
	}
	if cfg.DatastoreType != "mongo" {
		return nil // skip if not using mongo
	}

	log.Info("Running migration", "name", m.Name())
	client, err := mongo.Connect(options.Client().ApplyURI(cfg.DBURL))
	if err != nil {
		return fmt.Errorf("mongo migration: failed to connect: %w", err)
	}
	defer client.Disconnect(ctx)

	db := client.Database("memory_service")
	if err := mongoRequireCurrentSchemaOrEmpty(ctx, db); err != nil {
		return err
	}
	obsoleteDefaults, err := db.ListCollectionNames(ctx, bson.M{"name": "memory_kind_defaults"})
	if err != nil {
		return fmt.Errorf("mongo migration: inspect obsolete memory kind defaults: %w", err)
	}
	if len(obsoleteDefaults) > 0 {
		if err := db.Collection("memory_kind_defaults").Drop(ctx); err != nil {
			return fmt.Errorf("mongo migration: drop obsolete memory kind defaults: %w", err)
		}
	}

	// Create collections with indexes
	collections := map[string][]mongo.IndexModel{
		"schema_metadata": {},
		"conversation_groups": {
			{Keys: bson.D{{Key: "archived_at", Value: 1}}},
		},
		"conversations": {
			{Keys: bson.D{{Key: "conversation_group_id", Value: 1}}},
			{Keys: bson.D{{Key: "owner_user_id", Value: 1}}},
			{Keys: bson.D{{Key: "archived_at", Value: 1}}},
			{Keys: bson.D{{Key: "created_at", Value: 1}, {Key: "_id", Value: 1}}},
			{Keys: bson.D{{Key: "updated_at", Value: 1}, {Key: "_id", Value: 1}}},
			{Keys: bson.D{{Key: "conversation_group_id", Value: 1}, {Key: "created_at", Value: 1}}},
			{Keys: bson.D{{Key: "started_by_conversation_id", Value: 1}}, Options: options.Index().SetSparse(true)},
			// Wildcard index on metadata fields enables efficient key-value filter lookups (metadata.key = value).
			{
				Keys:    bson.D{{Key: "metadata.$**", Value: 1}},
				Options: options.Index().SetName("conversations_metadata_wildcard"),
			},
		},
		"conversation_memberships": conversationMembershipIndexes(),
		"conversation_ancestry": {
			{Keys: bson.D{{Key: "conversation_group_id", Value: 1}, {Key: "_id", Value: 1}}},
			{Keys: bson.D{{Key: "conversation_group_id", Value: 1}, {Key: "parent_conversation_id", Value: 1}, {Key: "_id", Value: 1}}},
			{Keys: bson.D{{Key: "conversation_group_id", Value: 1}, {Key: "ancestors.conversation_id", Value: 1}}},
		},
		"entries": {
			{Keys: bson.D{{Key: "conversation_group_id", Value: 1}, {Key: "conversation_id", Value: 1}}},
			{Keys: bson.D{{Key: "conversation_group_id", Value: 1}, {Key: "created_at", Value: 1}, {Key: "seq", Value: 1}, {Key: "_id", Value: 1}}},
			{Keys: bson.D{{Key: "conversation_group_id", Value: 1}, {Key: "channel", Value: 1}, {Key: "created_at", Value: 1}, {Key: "seq", Value: 1}, {Key: "_id", Value: 1}}},
			{Keys: bson.D{{Key: "conversation_group_id", Value: 1}, {Key: "channel", Value: 1}, {Key: "seq", Value: 1}, {Key: "_id", Value: 1}}},
			// Branch/channel/order index for bounded backward and tail history reads (Enhancement 109).
			{Keys: bson.D{{Key: "conversation_id", Value: 1}, {Key: "channel", Value: 1}, {Key: "created_at", Value: 1}, {Key: "seq", Value: 1}, {Key: "_id", Value: 1}}},
			{Keys: bson.D{{Key: "channel", Value: 1}}},
			{Keys: bson.D{{Key: "indexed_at", Value: 1}}},
			{Keys: bson.D{{Key: "indexed_content", Value: "text"}}},
			{
				Keys: bson.D{{Key: "conversation_id", Value: 1}, {Key: "seq", Value: 1}},
				Options: options.Index().
					SetUnique(true).
					SetName("unique_entry_conversation_seq").
					SetPartialFilterExpression(bson.M{"seq": bson.M{"$exists": true}}),
			},
		},
		"conversation_ownership_transfers": {
			{Keys: bson.D{{Key: "from_user_id", Value: 1}}},
			{Keys: bson.D{{Key: "to_user_id", Value: 1}}},
			{
				Keys:    bson.D{{Key: "conversation_group_id", Value: 1}},
				Options: options.Index().SetUnique(true).SetName("unique_transfer_per_conversation"),
			},
		},
		"attachments": {
			{Keys: bson.D{{Key: "entry_id", Value: 1}}},
			{Keys: bson.D{{Key: "user_id", Value: 1}}},
			{Keys: bson.D{{Key: "archived_at", Value: 1}}},
		},
		"outbox_events": {
			{Keys: bson.D{{Key: "created_at", Value: 1}, {Key: "_id", Value: 1}}},
			{Keys: bson.D{{Key: "kind", Value: 1}, {Key: "created_at", Value: 1}, {Key: "_id", Value: 1}}},
			{Keys: bson.D{{Key: "event_seq", Value: 1}}, Options: options.Index().SetUnique(true).SetSparse(true).SetName("outbox_event_seq")},
			{Keys: bson.D{{Key: "resume_token", Value: 1}}, Options: options.Index().SetSparse(true).SetName("outbox_resume_token")},
		},
		"tasks": {
			{Keys: bson.D{{Key: "retry_at", Value: 1}, {Key: "created_at", Value: 1}}},
			{Keys: bson.D{{Key: "processing_at", Value: 1}}},
			{
				Keys:    bson.D{{Key: "task_name", Value: 1}},
				Options: options.Index().SetUnique(true).SetSparse(true),
			},
		},
		"admin_checkpoints": {
			{
				Keys:    bson.D{{Key: "client_id", Value: 1}},
				Options: options.Index().SetUnique(true),
			},
		},
		"encryption_deks": {
			{
				Keys:    bson.D{{Key: "provider", Value: 1}},
				Options: options.Index().SetUnique(true),
			},
		},
		"memories": {
			{
				Keys: bson.D{{Key: "namespace", Value: 1}, {Key: "key", Value: 1}},
				Options: options.Index().SetName("memories_active_idx").SetUnique(true).
					SetPartialFilterExpression(bson.M{"archived_at": nil}),
			},
			{
				Keys:    bson.D{{Key: "expires_at", Value: 1}},
				Options: options.Index().SetSparse(true),
			},
			{
				Keys:    bson.D{{Key: "indexed_at", Value: 1}},
				Options: options.Index().SetSparse(true),
			},
			{Keys: bson.D{{Key: "namespace", Value: 1}, {Key: "key", Value: 1}, {Key: "revision", Value: 1}}},
			{
				Keys: bson.D{{Key: "namespace", Value: 1}, {Key: "created_at", Value: 1}, {Key: "_id", Value: 1}},
				Options: options.Index().
					SetPartialFilterExpression(bson.M{"kind": bson.M{"$in": bson.A{0, 1}}}),
			},
			{
				Keys: bson.D{{Key: "namespace", Value: 1}, {Key: "archived_at", Value: 1}, {Key: "_id", Value: 1}},
				Options: options.Index().
					SetPartialFilterExpression(bson.M{"deleted_reason": bson.M{"$in": bson.A{1, 2}}}),
			},
			// Enhancement 115: compound index for migration scans (memory_kind, namespace, _id).
			{
				Keys:    bson.D{{Key: "memory_kind", Value: 1}, {Key: "namespace", Value: 1}, {Key: "_id", Value: 1}},
				Options: options.Index().SetName("memories_kind_version_idx"),
			},
			{
				Keys:    bson.D{{Key: "memory_kind", Value: 1}, {Key: "created_at", Value: 1}, {Key: "_id", Value: 1}},
				Options: options.Index().SetName("memories_kind_cursor_idx"),
			},
		},
		"memory_usage_stats": {
			{
				Keys:    bson.D{{Key: "namespace", Value: 1}, {Key: "key", Value: 1}},
				Options: options.Index().SetUnique(true),
			},
			{Keys: bson.D{{Key: "fetch_count", Value: -1}}},
			{Keys: bson.D{{Key: "last_fetched_at", Value: -1}}},
		},
		"memory_vectors": {
			{
				Keys:    bson.D{{Key: "memory_id", Value: 1}, {Key: "field_name", Value: 1}},
				Options: options.Index().SetUnique(true),
			},
			{Keys: bson.D{{Key: "namespace", Value: 1}}},
			{
				Keys:    bson.D{{Key: "policy_attributes", Value: 1}},
				Options: options.Index().SetSparse(true),
			},
		},
		// Enhancement 115: immutable schema version definitions.
		"memory_kind_versions": {
			{Keys: bson.D{{Key: "created_at", Value: 1}}},
		},
		// Enhancement 115: online migration job records.
		"memory_kind_migrations": {
			{Keys: bson.D{{Key: "state", Value: 1}, {Key: "created_at", Value: 1}}},
			{
				Keys: bson.D{{Key: "source", Value: 1}},
				Options: options.Index().
					SetName("memory_kind_migrations_active_source_idx").
					SetUnique(true).
					SetPartialFilterExpression(bson.M{"state": bson.M{"$in": bson.A{"queued", "running", "canceling"}}}),
			},
		},
	}

	for name, indexes := range collections {
		// Ensure collection exists
		db.CreateCollection(ctx, name)
		if name == "memories" {
			_ = db.Collection(name).Indexes().DropOne(ctx, "namespace_1_key_1_archived_at_1")
		}
		if len(indexes) > 0 {
			if _, err := db.Collection(name).Indexes().CreateMany(ctx, indexes); err != nil {
				return fmt.Errorf("mongo migration: failed to create indexes for %s: %w", name, err)
			}
		}
	}
	_ = db.Collection("entries").Indexes().DropOne(ctx, "conversation_group_id_1_created_at_1")
	// Seed the embedded built-in default schema version (idempotent).
	now := time.Now().UTC()
	defaultKind, err := coreepisodic.BuiltinDefaultKindVersion(ctx)
	if err != nil {
		return fmt.Errorf("mongo migration: load built-in default memory kind: %w", err)
	}
	defaultKind.CreatedAt = now
	defaultKindDoc := schemaVersionToDoc(defaultKind)
	if _, err := db.Collection("memory_kind_versions").UpdateOne(
		ctx,
		bson.M{"_id": defaultKind.Name},
		bson.M{"$setOnInsert": defaultKindDoc},
		options.UpdateOne().SetUpsert(true),
	); err != nil {
		return fmt.Errorf("mongo migration: seed default memory kind: %w", err)
	}
	if _, err := db.Collection("schema_metadata").UpdateOne(
		ctx,
		bson.M{"_id": "core_schema_version"},
		bson.M{"$set": bson.M{"value": "2", "updated_at": time.Now()}},
		options.UpdateOne().SetUpsert(true),
	); err != nil {
		return fmt.Errorf("mongo migration: failed to write schema metadata: %w", err)
	}

	if err := mongoCleanupOrphanConversationAncestry(ctx, db, 1000); err != nil {
		log.Warn("MongoDB orphan conversation ancestry cleanup failed", "err", err)
	}

	log.Info("MongoDB schema migration complete")
	return nil
}

func conversationMembershipIndexes() []mongo.IndexModel {
	return []mongo.IndexModel{
		{
			Keys:    bson.D{{Key: "conversation_group_id", Value: 1}, {Key: "user_id", Value: 1}},
			Options: options.Index().SetUnique(true),
		},
		{
			Keys:    bson.D{{Key: "user_id", Value: 1}, {Key: "conversation_group_id", Value: 1}},
			Options: options.Index().SetName("conversation_memberships_user_group"),
		},
	}
}

func mongoRequireCurrentSchemaOrEmpty(ctx context.Context, db *mongo.Database) error {
	const expectedVersion = "2"
	names, err := db.ListCollectionNames(ctx, bson.M{})
	if err != nil {
		return fmt.Errorf("mongo migration: failed to inspect collections: %w", err)
	}
	hasMetadata := false
	hasCoreCollection := false
	coreCollections := map[string]bool{
		"conversation_groups":              true,
		"conversations":                    true,
		"conversation_memberships":         true,
		"entries":                          true,
		"conversation_ownership_transfers": true,
		"attachments":                      true,
		"outbox_events":                    true,
		"tasks":                            true,
		"admin_checkpoints":                true,
		"memories":                         true,
		"memory_usage_stats":               true,
		"memory_vectors":                   true,
	}
	for _, name := range names {
		if name == "schema_metadata" {
			hasMetadata = true
			continue
		}
		if coreCollections[name] {
			hasCoreCollection = true
		}
	}
	if !hasMetadata {
		if hasCoreCollection {
			return fmt.Errorf("mongo migration: existing unversioned MongoDB schema detected; reset the datastore before starting schema version %s", expectedVersion)
		}
		return nil
	}

	var meta struct {
		Value string `bson:"value"`
	}
	err = db.Collection("schema_metadata").FindOne(ctx, bson.M{"_id": "core_schema_version"}).Decode(&meta)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return fmt.Errorf("mongo migration: schema metadata is missing core_schema_version; reset the datastore before starting schema version %s", expectedVersion)
	}
	if err != nil {
		return fmt.Errorf("mongo migration: failed to read schema metadata: %w", err)
	}
	if meta.Value != expectedVersion {
		return fmt.Errorf("mongo migration: unsupported MongoDB schema version %s; reset the datastore before starting schema version %s", meta.Value, expectedVersion)
	}
	return nil
}

func mongoCleanupOrphanConversationAncestry(ctx context.Context, db *mongo.Database, limit int64) error {
	cur, err := db.Collection("conversation_ancestry").Find(ctx, bson.M{}, options.Find().SetProjection(bson.M{"_id": 1}).SetLimit(limit))
	if err != nil {
		return err
	}
	defer cur.Close(ctx)
	for cur.Next(ctx) {
		var doc struct {
			ID string `bson:"_id"`
		}
		if err := cur.Decode(&doc); err != nil {
			return err
		}
		count, err := db.Collection("conversations").CountDocuments(ctx, bson.M{"_id": doc.ID})
		if err != nil {
			return err
		}
		if count == 0 {
			_, _ = db.Collection("conversation_ancestry").DeleteOne(ctx, bson.M{"_id": doc.ID})
		}
	}
	return cur.Err()
}

// MongoStore implements MemoryStore using MongoDB.
type MongoStore struct {
	client                       *mongo.Client
	db                           *mongo.Database
	cfg                          *config.Config
	enc                          *dataencryption.Service
	entriesCache                 registrycache.MemoryEntriesCache
	maxBSONDocumentSizeOverride  int
	appendBatchPatchBeforeApply  func() error              // test-only patch failure hook; nil in production
	metadataPatchBeforeUpdate    func()                    // test-only synchronization hook; nil in production
	materializeBeforeTransaction func(bson.ObjectID) error // test-only fault-injection hook; nil in production
	afterConversationMissing     func() error              // test-only synchronization hook; nil in production
	beforeConversationInsert     func() error              // test-only fault-injection hook; nil in production
	beforeMembershipInsert       func() error              // test-only fault-injection hook; nil in production
	afterAttachmentCloneRead     func() error              // test-only synchronization hook; nil in production
	afterAttachmentDeleteCount   func() error              // test-only synchronization hook; nil in production
	afterAttachmentCreateLookup  func() error              // test-only synchronization hook; nil in production
}

const mongoAfterCommitTimeout = 5 * time.Second

func runMongoAfterCommitActions(ctx context.Context, scope *txscope.AfterCommitScope) {
	if scope == nil {
		return
	}
	actionCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), mongoAfterCommitTimeout)
	defer cancel()
	scope.Run(actionCtx)
}

func (s *MongoStore) OutboxEnabled() bool {
	return s != nil && s.cfg != nil && s.cfg.OutboxEnabled
}

func (s *MongoStore) InReadTx(ctx context.Context, fn func(context.Context) error) error {
	return fn(txscope.WithIntent(ctx, txscope.IntentRead))
}

// InWriteTx executes fn inside a MongoDB session transaction for atomic write operations.
// OutboxEnabled controls durable event streaming and change-stream relays, while
// InWriteTx ensures datastore write atomicity independently.
func (s *MongoStore) InWriteTx(ctx context.Context, fn func(context.Context) error) error {
	if session := mongo.SessionFromContext(ctx); session != nil && session.TransactionRunning() {
		return fn(txscope.WithIntent(ctx, txscope.IntentWrite))
	}
	session, err := s.client.StartSession()
	if err != nil {
		return fmt.Errorf("start MongoDB write transaction: %w", err)
	}
	defer session.EndSession(ctx)
	var committedScope *txscope.AfterCommitScope
	_, err = session.WithTransaction(ctx, func(txCtx context.Context) (any, error) {
		txCtx, attemptScope := txscope.WithAfterCommitScope(txscope.WithIntent(txCtx, txscope.IntentWrite))
		if err := fn(txCtx); err != nil {
			return nil, err
		}
		committedScope = attemptScope
		return nil, nil
	})
	if err == nil {
		runMongoAfterCommitActions(ctx, committedScope)
	}
	return err
}

// ForceImport is a no-op variable that can be referenced to ensure this package's init() runs.
var ForceImport = 0

// --- Encryption helpers ---

const conversationTitleFieldDomain = "conversation.title"
const entryContentFieldDomain = "entry.content"

func (s *MongoStore) encryptConversationTitle(conversationID string, title string) ([]byte, error) {
	if s.enc == nil {
		return []byte(title), nil
	}
	return s.enc.EncryptField([]byte(title), conversationTitleFieldDomain, conversationID)
}

func (s *MongoStore) decryptConversationTitle(conversationID string, data []byte) (string, error) {
	if s.enc == nil || data == nil {
		return string(data), nil
	}
	plain, err := s.enc.DecryptField(data, conversationTitleFieldDomain, conversationID)
	if err != nil {
		return "", err
	}
	return string(plain), nil
}

func (s *MongoStore) encryptEntryContent(entryID string, content []byte) ([]byte, error) {
	if s.enc == nil || content == nil {
		return content, nil
	}
	return s.enc.EncryptField(content, entryContentFieldDomain, strings.ToLower(entryID))
}

func (s *MongoStore) decryptEntryContent(entryID string, data []byte) ([]byte, error) {
	if s.enc == nil || data == nil {
		return data, nil
	}
	return s.enc.DecryptField(data, entryContentFieldDomain, strings.ToLower(entryID))
}

// --- MongoDB document types ---

type groupDoc struct {
	AppendPatch   *appendPatchReceipt `bson:"append_patch,omitempty"`
	PatchRevision int64               `bson:"patch_revision"`
	ID            string              `bson:"_id"`
	CreatedAt     time.Time           `bson:"created_at"`
	ArchivedAt    *time.Time          `bson:"archived_at,omitempty"`
}

type convDoc struct {
	AppendPatch             *appendPatchReceipt `bson:"append_patch,omitempty"`
	PatchRevision           int64               `bson:"patch_revision"`
	ID                      string              `bson:"_id"`
	Title                   []byte              `bson:"title"`
	OwnerUserID             string              `bson:"owner_user_id"`
	ClientID                string              `bson:"client_id"`
	AgentID                 *string             `bson:"agent_id,omitempty"`
	Metadata                map[string]any      `bson:"metadata"`
	ConversationGroupID     string              `bson:"conversation_group_id"`
	ForkedAtConversationID  *string             `bson:"-"`
	ForkedAtEntryID         *uuid.UUID          `bson:"-"`
	StartedByConversationID *string             `bson:"started_by_conversation_id,omitempty"`
	StartedByEntryID        *string             `bson:"started_by_entry_id,omitempty"`
	CreatedAt               time.Time           `bson:"created_at"`
	UpdatedAt               time.Time           `bson:"updated_at"`
	ArchivedAt              *time.Time          `bson:"archived_at,omitempty"`
}

type ancestryAncestorDoc struct {
	ConversationID string  `bson:"conversation_id"`
	Depth          int     `bson:"depth"`
	BeforeEntryID  *string `bson:"before_entry_id,omitempty"`
}

type conversationAncestryDoc struct {
	ID                   string                `bson:"_id"`
	ConversationGroupID  string                `bson:"conversation_group_id"`
	ParentConversationID *string               `bson:"parent_conversation_id,omitempty"`
	ForkedAtEntryID      *string               `bson:"forked_at_entry_id,omitempty"`
	Ancestors            []ancestryAncestorDoc `bson:"ancestors"`
}

func (c convDoc) toModel() model.Conversation {
	return model.Conversation{
		ID:                      c.ID,
		Title:                   c.Title,
		OwnerUserID:             c.OwnerUserID,
		ClientID:                c.ClientID,
		AgentID:                 c.AgentID,
		Metadata:                c.Metadata,
		ConversationGroupID:     strToUUID(c.ConversationGroupID),
		ForkedAtConversationID:  c.ForkedAtConversationID,
		ForkedAtEntryID:         c.ForkedAtEntryID,
		StartedByConversationID: c.StartedByConversationID,
		StartedByEntryID:        ptrStrToUUID(c.StartedByEntryID),
		CreatedAt:               c.CreatedAt,
		UpdatedAt:               c.UpdatedAt,
		ArchivedAt:              c.ArchivedAt,
	}
}

type memberDoc struct {
	ConversationGroupID string            `bson:"conversation_group_id"`
	UserID              string            `bson:"user_id"`
	AccessLevel         model.AccessLevel `bson:"access_level"`
	CreatedAt           time.Time         `bson:"created_at"`
}

type entryDoc struct {
	AppendBatchPatchChanged  bool       `bson:"append_batch_patch_changed,omitempty"`
	AppendBatchPatchArchived *bool      `bson:"append_batch_patch_archived,omitempty"`
	AppendBatchComplete      bool       `bson:"append_batch_complete,omitempty"`
	AppendBatch              []byte     `bson:"append_batch,omitempty"`
	ID                       string     `bson:"_id"`
	ConversationID           string     `bson:"conversation_id"`
	ConversationGroupID      string     `bson:"conversation_group_id"`
	UserID                   *string    `bson:"user_id,omitempty"`
	ClientID                 *string    `bson:"client_id,omitempty"`
	AgentID                  *string    `bson:"agent_id,omitempty"`
	Channel                  string     `bson:"channel"`
	Epoch                    *int64     `bson:"epoch,omitempty"`
	Seq                      *uint32    `bson:"seq,omitempty"`
	ContentType              string     `bson:"content_type"`
	Content                  []byte     `bson:"content"`
	IndexedContent           *string    `bson:"indexed_content,omitempty"`
	IndexedAt                *time.Time `bson:"indexed_at,omitempty"`
	Role                     *string    `bson:"role,omitempty"`
	CreatedAt                time.Time  `bson:"created_at"`
}

// entrySearchDoc is a flat struct (not using bson:",inline") to avoid mongo-driver v2
// inline decoding issues with _id fields in embedded structs.
type entrySearchDoc struct {
	ID                  string     `bson:"_id"`
	ConversationID      string     `bson:"conversation_id"`
	ConversationGroupID string     `bson:"conversation_group_id"`
	UserID              *string    `bson:"user_id,omitempty"`
	ClientID            *string    `bson:"client_id,omitempty"`
	AgentID             *string    `bson:"agent_id,omitempty"`
	Channel             string     `bson:"channel"`
	Epoch               *int64     `bson:"epoch,omitempty"`
	Seq                 *uint32    `bson:"seq,omitempty"`
	ContentType         string     `bson:"content_type"`
	Content             []byte     `bson:"content"`
	IndexedContent      *string    `bson:"indexed_content,omitempty"`
	IndexedAt           *time.Time `bson:"indexed_at,omitempty"`
	Role                *string    `bson:"role,omitempty"`
	CreatedAt           time.Time  `bson:"created_at"`
	TextScore           float64    `bson:"score"`
}

func (d entrySearchDoc) asEntryDoc() entryDoc {
	return entryDoc{
		ID:                  d.ID,
		ConversationID:      d.ConversationID,
		ConversationGroupID: d.ConversationGroupID,
		UserID:              d.UserID,
		ClientID:            d.ClientID,
		AgentID:             d.AgentID,
		Channel:             d.Channel,
		Epoch:               d.Epoch,
		Seq:                 d.Seq,
		ContentType:         d.ContentType,
		Content:             d.Content,
		IndexedContent:      d.IndexedContent,
		IndexedAt:           d.IndexedAt,
		Role:                d.Role,
		CreatedAt:           d.CreatedAt,
	}
}

type transferDoc struct {
	ID                  string    `bson:"_id"`
	ConversationGroupID string    `bson:"conversation_group_id"`
	FromUserID          string    `bson:"from_user_id"`
	ToUserID            string    `bson:"to_user_id"`
	CreatedAt           time.Time `bson:"created_at"`
}

type attachmentDoc struct {
	ID          string     `bson:"_id"`
	StorageKey  *string    `bson:"storage_key,omitempty"`
	Filename    *string    `bson:"filename,omitempty"`
	ContentType string     `bson:"content_type"`
	Size        *int64     `bson:"size,omitempty"`
	SHA256      *string    `bson:"sha256,omitempty"`
	UserID      string     `bson:"user_id"`
	EntryID     *string    `bson:"entry_id,omitempty"`
	Status      string     `bson:"status"`
	SourceURL   *string    `bson:"source_url,omitempty"`
	AttemptID   *string    `bson:"attempt_id,omitempty"`
	ExpiresAt   *time.Time `bson:"expires_at,omitempty"`
	CreatedAt   time.Time  `bson:"created_at"`
	ArchivedAt  *time.Time `bson:"archived_at,omitempty"`
}

// --- Collection accessors ---

func (s *MongoStore) groups() *mongo.Collection        { return s.db.Collection("conversation_groups") }
func (s *MongoStore) conversations() *mongo.Collection { return s.db.Collection("conversations") }
func (s *MongoStore) conversationAncestry() *mongo.Collection {
	return s.db.Collection("conversation_ancestry")
}
func (s *MongoStore) memberships() *mongo.Collection {
	return s.db.Collection("conversation_memberships")
}
func (s *MongoStore) entries() *mongo.Collection { return s.db.Collection("entries") }
func (s *MongoStore) outboxEvents() *mongo.Collection {
	return s.db.Collection("outbox_events")
}
func (s *MongoStore) transfers() *mongo.Collection {
	return s.db.Collection("conversation_ownership_transfers")
}
func (s *MongoStore) attachments() *mongo.Collection { return s.db.Collection("attachments") }

// --- UUID helpers ---

func uuidToStr(id uuid.UUID) string { return id.String() }
func strToUUID(s string) uuid.UUID  { u, _ := uuid.Parse(s); return u }
func ptrUUIDToStr(id *uuid.UUID) *string {
	if id == nil {
		return nil
	}
	s := id.String()
	return &s
}

func ptrConversationIDToStr(id *string) *string {
	if id == nil {
		return nil
	}
	s := string(*id)
	return &s
}

func ptrStrToUUID(s *string) *uuid.UUID {
	if s == nil {
		return nil
	}
	u := strToUUID(*s)
	return &u
}

func ptrStrToConversationID(s *string) *string {
	if s == nil {
		return nil
	}
	id := string(*s)
	return &id
}

func scopedAgentCacheKey(clientID, agentID string) string {
	return clientID + "\x00" + agentID
}

func valueOrEmpty(ptr *string) string {
	if ptr == nil {
		return ""
	}
	return *ptr
}

func (s *MongoStore) hydrateConversationFork(ctx context.Context, doc *convDoc) error {
	var ancestry conversationAncestryDoc
	err := s.conversationAncestry().FindOne(ctx, bson.M{"_id": doc.ID}).Decode(&ancestry)
	if errors.Is(err, mongo.ErrNoDocuments) {
		doc.ForkedAtConversationID = nil
		doc.ForkedAtEntryID = nil
	} else if err != nil {
		return fmt.Errorf("failed to load conversation ancestry: %w", err)
	} else {
		doc.ForkedAtConversationID = ptrStrToConversationID(ancestry.ParentConversationID)
		doc.ForkedAtEntryID = ptrStrToUUID(ancestry.ForkedAtEntryID)
	}
	return s.hydrateConversationLineage(ctx, doc)
}

func (s *MongoStore) hydrateConversationLineage(ctx context.Context, doc *convDoc) error {
	if doc.StartedByConversationID != nil {
		return nil
	}
	var lineage convDoc
	err := s.conversations().FindOne(ctx, bson.M{
		"conversation_group_id":      doc.ConversationGroupID,
		"started_by_conversation_id": bson.M{"$exists": true},
	}, options.FindOne().SetProjection(bson.M{
		"started_by_conversation_id": 1,
		"started_by_entry_id":        1,
	})).Decode(&lineage)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("failed to load conversation lineage: %w", err)
	}
	doc.StartedByConversationID = lineage.StartedByConversationID
	doc.StartedByEntryID = lineage.StartedByEntryID
	return nil
}

func (s *MongoStore) conversationSummaryFromDoc(ctx context.Context, doc convDoc, access model.AccessLevel) (registrystore.ConversationSummary, error) {
	if err := s.hydrateConversationFork(ctx, &doc); err != nil {
		return registrystore.ConversationSummary{}, err
	}
	title, err := s.decryptConversationTitle(doc.ID, doc.Title)
	if err != nil {
		return registrystore.ConversationSummary{}, fmt.Errorf("decrypt conversation title: %w", err)
	}
	return registrystore.ConversationSummary{
		ID:                      string(doc.ID),
		Title:                   title,
		OwnerUserID:             doc.OwnerUserID,
		ClientID:                doc.ClientID,
		AgentID:                 doc.AgentID,
		Metadata:                doc.Metadata,
		ConversationGroupID:     strToUUID(doc.ConversationGroupID),
		ForkedAtConversationID:  ptrStrToConversationID(doc.ForkedAtConversationID),
		ForkedAtEntryID:         doc.ForkedAtEntryID,
		StartedByConversationID: ptrStrToConversationID(doc.StartedByConversationID),
		StartedByEntryID:        ptrStrToUUID(doc.StartedByEntryID),
		CreatedAt:               doc.CreatedAt,
		UpdatedAt:               doc.UpdatedAt,
		ArchivedAt:              doc.ArchivedAt,
		AccessLevel:             access,
	}, nil
}

func (s *MongoStore) rootConversationIDs(ctx context.Context, groupIDs []string) ([]string, error) {
	filter := bson.M{"parent_conversation_id": bson.M{"$exists": false}}
	if len(groupIDs) > 0 {
		filter["conversation_group_id"] = bson.M{"$in": groupIDs}
	}
	cur, err := s.conversationAncestry().Find(ctx, filter, options.Find().SetProjection(bson.M{"_id": 1}))
	if err != nil {
		return nil, fmt.Errorf("failed to list root conversation ancestry: %w", err)
	}
	var docs []struct {
		ID string `bson:"_id"`
	}
	if err := cur.All(ctx, &docs); err != nil {
		return nil, fmt.Errorf("failed to decode root conversation ancestry: %w", err)
	}
	ids := make([]string, 0, len(docs))
	for _, doc := range docs {
		ids = append(ids, doc.ID)
	}
	return ids, nil
}

func (s *MongoStore) createConversationAncestryDoc(ctx context.Context, convID, groupID string, sourceConv *convDoc, forkedAtEntryID *uuid.UUID, anchorOwnerDepth *int) (conversationAncestryDoc, error) {
	doc := conversationAncestryDoc{
		ID:                  convID,
		ConversationGroupID: groupID,
		Ancestors: []ancestryAncestorDoc{{
			ConversationID: convID,
			Depth:          0,
		}},
	}
	if sourceConv == nil {
		return doc, nil
	}

	parentID := sourceConv.ID
	doc.ParentConversationID = &parentID
	doc.ForkedAtEntryID = ptrUUIDToStr(forkedAtEntryID)

	var parentAncestry conversationAncestryDoc
	if err := s.conversationAncestry().FindOne(ctx, bson.M{"_id": sourceConv.ID, "conversation_group_id": groupID}).Decode(&parentAncestry); err != nil {
		return conversationAncestryDoc{}, fmt.Errorf("failed to load parent conversation ancestry: %w", err)
	}
	if len(parentAncestry.Ancestors) == 0 {
		return conversationAncestryDoc{}, fmt.Errorf("parent conversation ancestry is missing: %s", sourceConv.ID)
	}

	parentSegments := make([]model.ConversationAncestrySegment, 0, len(parentAncestry.Ancestors))
	for _, parentRow := range parentAncestry.Ancestors {
		var beforeEntryID *uuid.UUID
		if parentRow.BeforeEntryID != nil {
			parsed, err := uuid.Parse(*parentRow.BeforeEntryID)
			if err != nil {
				return conversationAncestryDoc{}, fmt.Errorf("parent conversation ancestry contains invalid before_entry_id %q: %w", *parentRow.BeforeEntryID, err)
			}
			beforeEntryID = &parsed
		}
		parentSegments = append(parentSegments, model.ConversationAncestrySegment{
			ConversationID:  parentRow.ConversationID,
			Depth:           parentRow.Depth,
			BeforeEntryID:   beforeEntryID,
			ForkedAtEntryID: nil,
		})
	}
	segments, err := model.BuildConversationAncestrySegments(convID, parentSegments, forkedAtEntryID, anchorOwnerDepth)
	if err != nil {
		return conversationAncestryDoc{}, err
	}
	for _, segment := range segments[1:] {
		doc.Ancestors = append(doc.Ancestors, ancestryAncestorDoc{
			ConversationID: segment.ConversationID,
			Depth:          segment.Depth,
			BeforeEntryID:  ptrUUIDToStr(segment.BeforeEntryID),
		})
	}
	if err := s.validateConversationAncestryDocSize(ctx, doc); err != nil {
		return conversationAncestryDoc{}, err
	}
	return doc, nil
}

func (s *MongoStore) validateConversationAncestryDocSize(ctx context.Context, doc conversationAncestryDoc) error {
	raw, err := bson.Marshal(doc)
	if err != nil {
		return fmt.Errorf("failed to encode conversation ancestry: %w", err)
	}
	maxSize := s.maxBSONDocumentSize(ctx)
	if len(raw) >= maxSize {
		return &registrystore.ValidationError{Field: "forkedAtConversationId", Message: fmt.Sprintf("conversation ancestry document exceeds MongoDB maximum BSON document size (%d bytes)", maxSize)}
	}
	return nil
}

func (s *MongoStore) maxBSONDocumentSize(ctx context.Context) int {
	const defaultMaxBSONDocumentSize = 16 * 1024 * 1024
	if s.maxBSONDocumentSizeOverride > 0 {
		return s.maxBSONDocumentSizeOverride
	}
	var hello struct {
		MaxBSONObjectSize int32 `bson:"maxBsonObjectSize"`
	}
	if err := s.db.RunCommand(ctx, bson.D{{Key: "hello", Value: 1}}).Decode(&hello); err == nil && hello.MaxBSONObjectSize > 0 {
		return int(hello.MaxBSONObjectSize)
	}
	return defaultMaxBSONDocumentSize
}

func (s *MongoStore) visibleAncestryDepthForEntry(ctx context.Context, target convDoc, entry entryDoc) (*int, error) {
	var ancestry conversationAncestryDoc
	if err := s.conversationAncestry().FindOne(ctx, bson.M{"_id": target.ID, "conversation_group_id": target.ConversationGroupID}).Decode(&ancestry); err != nil {
		return nil, fmt.Errorf("failed to load fork ancestry: %w", err)
	}
	for _, row := range ancestry.Ancestors {
		if row.ConversationID != entry.ConversationID {
			continue
		}
		if row.Depth > 0 {
			if row.BeforeEntryID == nil {
				return nil, nil
			}
			stopAt, err := s.entryDocOrderKey(ctx, *row.BeforeEntryID)
			if err != nil {
				return nil, err
			}
			if !entryDocOrderLess(entry, stopAt) {
				return nil, nil
			}
		}
		depth := row.Depth
		return &depth, nil
	}
	return nil, nil
}

// --- Access control ---

// groupOwnerUserID returns the owner of the conversation's fork tree. It reads
// the membership because older forks store their creator as owner_user_id.
func (s *MongoStore) groupOwnerUserID(ctx context.Context, conv convDoc) (string, error) {
	var owner memberDoc
	err := s.memberships().FindOne(ctx, bson.M{
		"conversation_group_id": conv.ConversationGroupID,
		"access_level":          model.AccessLevelOwner,
	}).Decode(&owner)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return conv.OwnerUserID, nil
	}
	if err != nil {
		return "", fmt.Errorf("failed to load conversation group owner: %w", err)
	}
	return owner.UserID, nil
}

func (s *MongoStore) requireAccess(ctx context.Context, userID string, groupID string, minLevel model.AccessLevel) (model.AccessLevel, error) {
	var doc memberDoc
	err := s.memberships().FindOne(ctx, bson.M{
		"conversation_group_id": groupID,
		"user_id":               userID,
	}).Decode(&doc)
	if err != nil {
		return "", &registrystore.ForbiddenError{}
	}
	if !doc.AccessLevel.IsAtLeast(minLevel) {
		return "", &registrystore.ForbiddenError{}
	}
	return doc.AccessLevel, nil
}

func (s *MongoStore) getGroupAccess(ctx context.Context, userID string, conversationID string, minLevel model.AccessLevel) (string, model.AccessLevel, error) {
	var doc convDoc
	err := s.conversations().FindOne(ctx, bson.M{
		"_id":         string(conversationID),
		"archived_at": bson.M{"$exists": false},
	}).Decode(&doc)
	if err != nil {
		return "", "", &registrystore.NotFoundError{Resource: "conversation", ID: string(conversationID)}
	}
	level, err := s.requireAccess(ctx, userID, doc.ConversationGroupID, minLevel)
	if err != nil {
		return "", "", err
	}
	return doc.ConversationGroupID, level, nil
}

// resolveConversationID finds the primary (non-deleted) conversation ID for a group.
func (s *MongoStore) resolveConversationID(ctx context.Context, groupID string) string {
	var conv convDoc
	err := s.conversations().FindOne(ctx, bson.M{
		"conversation_group_id": groupID,
		"archived_at":           bson.M{"$exists": false},
	}).Decode(&conv)
	if err != nil {
		return ""
	}
	return string(conv.ID)
}

// --- Conversations ---

func (s *MongoStore) CreateConversation(ctx context.Context, userID string, clientID string, title string, metadata map[string]any, agentID *string, forkedAtConversationID *string, forkedAtEntryID *uuid.UUID) (*registrystore.ConversationDetail, error) {
	result, err := s.createConversation(ctx, userID, clientID, agentID, string(uuid.NewString()), title, metadata, forkedAtConversationID, forkedAtEntryID, nil, nil)
	if err != nil {
		return nil, err
	}
	return result.Conversation, nil
}

func (s *MongoStore) CreateConversationWithID(ctx context.Context, userID string, clientID string, convID string, title string, metadata map[string]any, agentID *string, forkedAtConversationID *string, forkedAtEntryID *uuid.UUID) (*registrystore.CreateConversationResult, error) {
	return s.createConversation(ctx, userID, clientID, agentID, convID, title, metadata, forkedAtConversationID, forkedAtEntryID, nil, nil)
}

func (s *MongoStore) createConversation(ctx context.Context, userID string, clientID string, agentID *string, convID string, title string, metadata map[string]any, forkedAtConversationID *string, forkedAtEntryID *uuid.UUID, startedByConversationID *string, startedByEntryID *uuid.UUID) (*registrystore.CreateConversationResult, error) {
	groupID := uuid.New()
	now := time.Now().UTC().Truncate(time.Millisecond)

	if metadata == nil {
		metadata = map[string]any{}
	}

	if forkedAtConversationID != nil && startedByConversationID != nil {
		return nil, &registrystore.ValidationError{Field: "lineage", Message: "fork and started-by lineage cannot both be set"}
	}

	var actualGroupID string
	ownerUserID := userID
	callerAccessLevel := model.AccessLevelOwner
	var membershipsToCopy []memberDoc
	var sourceConv *convDoc
	var anchorOwnerDepth *int
	var lineageGroupID string
	logicalStartedByConversationID := startedByConversationID
	logicalStartedByEntryID := startedByEntryID
	if forkedAtConversationID != nil {
		var parent convDoc
		err := s.conversations().FindOne(ctx, bson.M{
			"_id":         string(*forkedAtConversationID),
			"archived_at": bson.M{"$exists": false},
		}).Decode(&parent)
		if err != nil {
			return nil, &registrystore.NotFoundError{Resource: "conversation", ID: string(*forkedAtConversationID)}
		}
		sourceConv = &parent
		// A fork adds a conversation to the shared fork tree, so it needs writer access.
		accessLevel, accessErr := s.requireAccess(ctx, userID, parent.ConversationGroupID, model.AccessLevelWriter)
		if accessErr != nil {
			return nil, accessErr
		}
		callerAccessLevel = accessLevel
		groupOwner, ownerErr := s.groupOwnerUserID(ctx, parent)
		if ownerErr != nil {
			return nil, ownerErr
		}
		ownerUserID = groupOwner
		if forkedAtEntryID != nil {
			var entry entryDoc
			err := s.entries().FindOne(ctx, bson.M{
				"_id":                   uuidToStr(*forkedAtEntryID),
				"conversation_group_id": parent.ConversationGroupID,
			}).Decode(&entry)
			if err != nil {
				return nil, &registrystore.NotFoundError{Resource: "entry", ID: forkedAtEntryID.String()}
			}
			entryChannel := model.Channel(entry.Channel)
			if entryChannel != model.ChannelHistory && entryChannel != model.ChannelJournal {
				return nil, &registrystore.ValidationError{Field: "forkedAtEntryId", Message: "can only fork at history or journal entries"}
			}
			if entryChannel == model.ChannelJournal {
				if clientID == "" || entry.ClientID == nil || *entry.ClientID != clientID {
					return nil, &registrystore.ForbiddenError{}
				}
			}
			ownerDepth, err := s.visibleAncestryDepthForEntry(ctx, parent, entry)
			if err != nil {
				return nil, err
			}
			if ownerDepth == nil {
				return nil, &registrystore.ValidationError{Field: "forkedAtEntryId", Message: "forkedAtEntryId must be visible in the parent conversation ancestry"}
			}
			anchorOwnerDepth = ownerDepth
		}
		if err := s.hydrateConversationLineage(ctx, &parent); err != nil {
			return nil, err
		}
		logicalStartedByConversationID = ptrStrToConversationID(parent.StartedByConversationID)
		logicalStartedByEntryID = ptrStrToUUID(parent.StartedByEntryID)
		actualGroupID = parent.ConversationGroupID
		lineageGroupID = parent.ConversationGroupID
	} else if startedByConversationID != nil {
		var parentConv convDoc
		err := s.conversations().FindOne(ctx, bson.M{
			"_id":         string(*startedByConversationID),
			"archived_at": bson.M{"$exists": false},
		}).Decode(&parentConv)
		if err != nil {
			return nil, &registrystore.NotFoundError{Resource: "conversation", ID: string(*startedByConversationID)}
		}
		callerAccessLevel, err = s.requireAccess(ctx, userID, parentConv.ConversationGroupID, model.AccessLevelWriter)
		if err != nil {
			return nil, err
		}
		if startedByEntryID != nil {
			visible, err := s.entryVisibleInConversationAncestry(ctx, parentConv, *startedByEntryID)
			if err != nil {
				return nil, err
			}
			if !visible {
				return nil, &registrystore.ValidationError{Field: "startedByEntryId", Message: "startedByEntryId must be visible in the parent conversation ancestry"}
			}
		}
		actualGroupID = uuid.NewString()
		lineageGroupID = parentConv.ConversationGroupID
		ownerUserID = parentConv.OwnerUserID
		cursor, err := s.memberships().Find(ctx, bson.M{"conversation_group_id": parentConv.ConversationGroupID})
		if err != nil {
			return nil, fmt.Errorf("failed to load parent memberships: %w", err)
		}
		if err := cursor.All(ctx, &membershipsToCopy); err != nil {
			return nil, fmt.Errorf("failed to decode parent memberships: %w", err)
		}
	} else {
		actualGroupID = uuidToStr(groupID)
	}

	validateExisting := func(existing convDoc) (*registrystore.CreateConversationResult, error) {
		if existing.ArchivedAt != nil {
			return nil, &registrystore.NotFoundError{Resource: "conversation", ID: convID}
		}
		// A fork's owner is its tree's owner, so writers retry by tree, not by owner.
		sameForkTree := forkedAtConversationID != nil && existing.ConversationGroupID == actualGroupID
		if startedByConversationID == nil && !sameForkTree && existing.OwnerUserID != userID {
			return nil, &registrystore.NotFoundError{Resource: "conversation", ID: convID}
		}

		decryptedTitle, err := s.decryptConversationTitle(existing.ID, existing.Title)
		if err != nil {
			return nil, fmt.Errorf("failed to decrypt conversation title: %w", err)
		}
		persistedStartedByConversationID := existing.StartedByConversationID
		persistedStartedByEntryID := existing.StartedByEntryID
		if err := s.hydrateConversationFork(ctx, &existing); err != nil {
			return nil, err
		}

		existingModel := existing.toModel()
		existingModel.StartedByConversationID = ptrStrToConversationID(persistedStartedByConversationID)
		existingModel.StartedByEntryID = ptrStrToUUID(persistedStartedByEntryID)
		if sameForkTree {
			// BACKWARD COMPATIBILITY: remove in a future breaking release.
			// Older forks store their creator as the owner; the tree already matches.
			existingModel.OwnerUserID = ownerUserID
		}
		if !registrystore.ConversationsMatch(&existingModel, ownerUserID, clientID, title, decryptedTitle, metadata, agentID,
			forkedAtConversationID, forkedAtEntryID, startedByConversationID, startedByEntryID) {
			return nil, registrystore.NewConversationIDConflictError(convID)
		}

		summary, err := s.conversationSummaryFromDoc(ctx, existing, callerAccessLevel)
		if err != nil {
			return nil, err
		}
		return &registrystore.CreateConversationResult{
			Conversation: &registrystore.ConversationDetail{ConversationSummary: summary},
			ExactRetry:   true,
		}, nil
	}

	var existing convDoc
	findErr := s.conversations().FindOne(ctx, bson.M{"_id": string(convID)}).Decode(&existing)
	if findErr == nil {
		return validateExisting(existing)
	}
	if !errors.Is(findErr, mongo.ErrNoDocuments) {
		return nil, fmt.Errorf("failed to check existing conversation: %w", findErr)
	}
	if s.afterConversationMissing != nil {
		if err := s.afterConversationMissing(); err != nil {
			return nil, err
		}
	}

	encTitle, err := s.encryptConversationTitle(string(convID), title)
	if err != nil {
		return nil, fmt.Errorf("failed to encrypt title: %w", err)
	}

	if lineageGroupID != "" {
		// Write the parent group so this transaction conflicts with a concurrent
		// deletion of the parent tree. Without the write, snapshot isolation lets
		// eviction miss the new fork or child and orphan it.
		if _, err := s.groups().UpdateByID(ctx, lineageGroupID, bson.M{"$inc": bson.M{"lineage_revision": 1}}); err != nil {
			return nil, fmt.Errorf("failed to lock parent conversation group: %w", err)
		}
	}

	if forkedAtConversationID == nil {
		_, err = s.groups().InsertOne(ctx, groupDoc{
			ID:        actualGroupID,
			CreatedAt: now,
		})
		if err != nil {
			return nil, fmt.Errorf("failed to create conversation group: %w", err)
		}
	}

	doc := convDoc{
		ID:                      string(convID),
		Title:                   encTitle,
		OwnerUserID:             ownerUserID,
		ClientID:                clientID,
		AgentID:                 agentID,
		Metadata:                metadata,
		ConversationGroupID:     actualGroupID,
		StartedByConversationID: ptrConversationIDToStr(startedByConversationID),
		StartedByEntryID:        ptrUUIDToStr(startedByEntryID),
		CreatedAt:               now,
		UpdatedAt:               now,
	}

	ancestryDoc, err := s.createConversationAncestryDoc(ctx, string(convID), actualGroupID, sourceConv, forkedAtEntryID, anchorOwnerDepth)
	if err != nil {
		return nil, err
	}
	if _, err := s.conversationAncestry().InsertOne(ctx, ancestryDoc); err != nil {
		return nil, fmt.Errorf("failed to create conversation ancestry: %w", err)
	}

	if s.beforeConversationInsert != nil {
		if err := s.beforeConversationInsert(); err != nil {
			return nil, err
		}
	}

	if _, err := s.conversations().InsertOne(ctx, doc); err != nil {
		return nil, fmt.Errorf("failed to create conversation: %w", err)
	}

	if s.beforeMembershipInsert != nil {
		if err := s.beforeMembershipInsert(); err != nil {
			return nil, err
		}
	}

	if forkedAtConversationID == nil {
		if len(membershipsToCopy) == 0 {
			membershipsToCopy = []memberDoc{{
				ConversationGroupID: actualGroupID,
				UserID:              ownerUserID,
				AccessLevel:         model.AccessLevelOwner,
				CreatedAt:           now,
			}}
		} else {
			for i := range membershipsToCopy {
				membershipsToCopy[i].ConversationGroupID = actualGroupID
				membershipsToCopy[i].CreatedAt = now
			}
		}
		docs := make([]any, 0, len(membershipsToCopy))
		for _, m := range membershipsToCopy {
			docs = append(docs, m)
		}
		if len(docs) > 0 {
			if _, err := s.memberships().InsertMany(ctx, docs); err != nil {
				return nil, fmt.Errorf("failed to create membership: %w", err)
			}
		}
	}
	if forkedAtConversationID == nil {
		rows := make([]model.ConversationMembership, 0, len(membershipsToCopy))
		for _, m := range membershipsToCopy {
			rows = append(rows, model.ConversationMembership{ConversationGroupID: strToUUID(m.ConversationGroupID), UserID: m.UserID, AccessLevel: m.AccessLevel, CreatedAt: m.CreatedAt})
		}
		if err := eventstream.AppendCreatedMemberships(ctx, s, rows); err != nil {
			return nil, err
		}
	}

	return &registrystore.CreateConversationResult{
		Conversation: &registrystore.ConversationDetail{
			ConversationSummary: registrystore.ConversationSummary{
				ID:                      convID,
				Title:                   title,
				OwnerUserID:             ownerUserID,
				ClientID:                clientID,
				AgentID:                 agentID,
				Metadata:                metadata,
				ConversationGroupID:     strToUUID(actualGroupID),
				ForkedAtConversationID:  forkedAtConversationID,
				ForkedAtEntryID:         forkedAtEntryID,
				StartedByConversationID: logicalStartedByConversationID,
				StartedByEntryID:        logicalStartedByEntryID,
				CreatedAt:               now,
				UpdatedAt:               now,
				AccessLevel:             callerAccessLevel,
			},
		},
		ExactRetry: false,
	}, nil
}

type convPipelineDoc struct {
	ID                      string            `bson:"_id"`
	Title                   []byte            `bson:"title"`
	OwnerUserID             string            `bson:"owner_user_id"`
	ClientID                string            `bson:"client_id"`
	AgentID                 *string           `bson:"agent_id,omitempty"`
	Metadata                map[string]any    `bson:"metadata"`
	ConversationGroupID     string            `bson:"conversation_group_id"`
	StartedByConversationID *string           `bson:"started_by_conversation_id,omitempty"`
	StartedByEntryID        *string           `bson:"started_by_entry_id,omitempty"`
	CreatedAt               time.Time         `bson:"created_at"`
	UpdatedAt               time.Time         `bson:"updated_at"`
	ArchivedAt              *time.Time        `bson:"archived_at,omitempty"`
	AccessLevel             model.AccessLevel `bson:"access_level,omitempty"`
}

func (p convPipelineDoc) toConvDoc() convDoc {
	return convDoc{
		ID:                      p.ID,
		Title:                   p.Title,
		OwnerUserID:             p.OwnerUserID,
		ClientID:                p.ClientID,
		AgentID:                 p.AgentID,
		Metadata:                p.Metadata,
		ConversationGroupID:     p.ConversationGroupID,
		StartedByConversationID: p.StartedByConversationID,
		StartedByEntryID:        p.StartedByEntryID,
		CreatedAt:               p.CreatedAt,
		UpdatedAt:               p.UpdatedAt,
		ArchivedAt:              p.ArchivedAt,
	}
}

func buildMongoMetadataFilterMatch(metadataFilters []registrystore.ConversationMetadataPredicate) bson.M {
	if len(metadataFilters) == 0 {
		return nil
	}
	andClauses := make(bson.A, 0, len(metadataFilters))
	for _, p := range metadataFilters {
		path := "metadata." + p.Key
		if p.Operator == registrystore.ConversationMetadataEqual {
			andClauses = append(andClauses, bson.M{
				path: p.Value,
				"$expr": bson.M{
					"$eq": bson.A{
						bson.M{"$type": "$" + path},
						"string",
					},
				},
			})
		} else if p.Operator == registrystore.ConversationMetadataNotEqual {
			andClauses = append(andClauses, bson.M{
				path: bson.M{"$ne": p.Value},
				"$expr": bson.M{
					"$eq": bson.A{
						bson.M{"$type": "$" + path},
						"string",
					},
				},
			})
		}
	}
	return bson.M{"$and": andClauses}
}

func buildConversationAggregateOptions(metadataFilters []registrystore.ConversationMetadataPredicate) *options.AggregateOptionsBuilder {
	opts := options.Aggregate().SetAllowDiskUse(true)
	if len(metadataFilters) > 0 {
		opts.SetCollation(&options.Collation{Locale: "simple"})
	}
	return opts
}

func appendLogicalConversationLineage(pipeline mongo.Pipeline, ancestry model.ConversationAncestryFilter) mongo.Pipeline {
	pipeline = append(pipeline, bson.D{{Key: "$lookup", Value: bson.M{
		"from": "conversations",
		"let":  bson.M{"group_id": "$conversation_group_id"},
		"pipeline": mongo.Pipeline{
			bson.D{{Key: "$match", Value: bson.M{
				"$expr":                      bson.M{"$eq": bson.A{"$conversation_group_id", "$$group_id"}},
				"started_by_conversation_id": bson.M{"$exists": true},
			}}},
			bson.D{{Key: "$project", Value: bson.M{
				"_id":                        0,
				"started_by_conversation_id": 1,
				"started_by_entry_id":        1,
			}}},
			bson.D{{Key: "$limit", Value: 1}},
		},
		"as": "logical_lineage",
	}}})
	switch ancestry {
	case model.ConversationAncestryChildren:
		pipeline = append(pipeline, bson.D{{Key: "$match", Value: bson.M{"logical_lineage.0": bson.M{"$exists": true}}}})
	case model.ConversationAncestryAll:
	default:
		pipeline = append(pipeline, bson.D{{Key: "$match", Value: bson.M{"logical_lineage.0": bson.M{"$exists": false}}}})
	}
	pipeline = append(pipeline,
		bson.D{{Key: "$unwind", Value: bson.M{"path": "$logical_lineage", "preserveNullAndEmptyArrays": true}}},
		bson.D{{Key: "$set", Value: bson.M{
			"started_by_conversation_id": "$logical_lineage.started_by_conversation_id",
			"started_by_entry_id":        "$logical_lineage.started_by_entry_id",
		}}},
		bson.D{{Key: "$project", Value: bson.M{"logical_lineage": 0}}},
	)
	return pipeline
}

func mongoConversationSort(sort registrystore.ConversationSort) (field string, direction int, comparison string) {
	sort = registrystore.NormalizeConversationSort(sort)
	field = "created_at"
	if sort.Field == registrystore.ConversationSortUpdatedAt {
		field = "updated_at"
	}
	direction = -1
	comparison = "$lt"
	if sort.Direction == registrystore.SortDirectionAscending {
		direction = 1
		comparison = "$gt"
	}
	return
}

func buildPublicConversationListPipeline(userID string, anchorValue *time.Time, anchorID *string, limit int, mode model.ConversationListMode, ancestry model.ConversationAncestryFilter, archived registrystore.ArchiveFilter, metadataFilters []registrystore.ConversationMetadataPredicate, sortOptions ...registrystore.ConversationSort) mongo.Pipeline {
	sort := registrystore.DefaultConversationSort()
	if len(sortOptions) > 0 {
		sort = registrystore.NormalizeConversationSort(sortOptions[0])
	}
	// Build the conversation-side filter before joining from the authenticated
	// user's memberships. This keeps the authorization work proportional to the
	// groups the caller can access instead of all conversations in the service.
	baseMatch := bson.M{}
	switch archived {
	case registrystore.ArchiveFilterInclude:
		// No archive filter.
	case registrystore.ArchiveFilterOnly:
		baseMatch["archived_at"] = bson.M{"$exists": true}
	default:
		baseMatch["archived_at"] = bson.M{"$exists": false}
	}
	metaMatch := buildMongoMetadataFilterMatch(metadataFilters)
	if metaMatch != nil {
		if andList, ok := metaMatch["$and"].(bson.A); ok && len(andList) > 0 {
			baseMatch["$and"] = andList
		}
	}

	pipeline := mongo.Pipeline{
		bson.D{{Key: "$match", Value: bson.M{"user_id": userID}}},
	}

	// 1. Join the conversations in each authorized group and apply conversation
	// filters inside that bounded lookup.
	pipeline = append(pipeline, bson.D{{Key: "$lookup", Value: bson.M{
		"from":         "conversations",
		"localField":   "conversation_group_id",
		"foreignField": "conversation_group_id",
		"pipeline": mongo.Pipeline{
			bson.D{{Key: "$match", Value: baseMatch}},
		},
		"as": "conversation",
	}}})
	pipeline = append(pipeline, bson.D{{Key: "$unwind", Value: "$conversation"}})
	pipeline = append(pipeline, bson.D{{Key: "$replaceRoot", Value: bson.M{
		"newRoot": bson.M{"$mergeObjects": bson.A{
			"$conversation",
			bson.M{"access_level": "$access_level"},
		}},
	}}})
	pipeline = appendLogicalConversationLineage(pipeline, ancestry)

	// 2. For mode=roots, lookup conversation_ancestry and retain documents without parent
	if mode == model.ListModeRoots {
		pipeline = append(pipeline, bson.D{{Key: "$lookup", Value: bson.M{
			"from":         "conversation_ancestry",
			"localField":   "_id",
			"foreignField": "_id",
			"as":           "ancestry_info",
		}}})
		pipeline = append(pipeline, bson.D{{Key: "$unwind", Value: "$ancestry_info"}})
		pipeline = append(pipeline, bson.D{{Key: "$match", Value: bson.M{
			"ancestry_info.parent_conversation_id": bson.M{"$exists": false},
		}}})
		pipeline = append(pipeline, bson.D{{Key: "$project", Value: bson.M{"ancestry_info": 0}}})
	}

	// 3. For mode=latest-fork, sort by (updated_at DESC, created_at DESC, _id DESC), group by conversation_group_id
	if mode == model.ListModeLatestFork {
		pipeline = append(pipeline, bson.D{{Key: "$sort", Value: bson.D{
			{Key: "updated_at", Value: -1},
			{Key: "created_at", Value: -1},
			{Key: "_id", Value: -1},
		}}})
		pipeline = append(pipeline, bson.D{{Key: "$group", Value: bson.M{
			"_id": "$conversation_group_id",
			"doc": bson.M{"$first": "$$ROOT"},
		}}})
		pipeline = append(pipeline, bson.D{{Key: "$replaceRoot", Value: bson.M{"newRoot": "$doc"}}})
	}

	sortField, sortDirection, comparison := mongoConversationSort(sort)

	// 4. Cursor filter
	if anchorValue != nil && anchorID != nil {
		pipeline = append(pipeline, bson.D{{Key: "$match", Value: bson.M{
			"$or": bson.A{
				bson.M{sortField: bson.M{comparison: *anchorValue}},
				bson.M{
					sortField: *anchorValue,
					"_id":     bson.M{comparison: *anchorID},
				},
			},
		}}})
	}

	// 5. Final sort
	pipeline = append(pipeline, bson.D{{Key: "$sort", Value: bson.D{
		{Key: sortField, Value: sortDirection},
		{Key: "_id", Value: sortDirection},
	}}})

	// 6. Limit + 1
	pipeline = append(pipeline, bson.D{{Key: "$limit", Value: int64(limit + 1)}})
	return pipeline
}

func buildAdminConversationListPipeline(query registrystore.AdminConversationQuery, anchorValue *time.Time, anchorID *string) mongo.Pipeline {
	pipeline := mongo.Pipeline{}

	// 1. Initial base match
	baseMatch := bson.M{}
	switch query.Archived {
	case registrystore.ArchiveFilterInclude:
		// No archive filter.
	case registrystore.ArchiveFilterOnly:
		baseMatch["archived_at"] = bson.M{"$exists": true}
	default:
		baseMatch["archived_at"] = bson.M{"$exists": false}
	}
	if query.UserID != nil {
		baseMatch["owner_user_id"] = *query.UserID
	}
	if query.ArchivedAfter != nil {
		if existing, ok := baseMatch["archived_at"]; ok {
			if m, ok := existing.(bson.M); ok {
				m["$gte"] = *query.ArchivedAfter
			}
		} else {
			baseMatch["archived_at"] = bson.M{"$gte": *query.ArchivedAfter}
		}
	}
	if query.ArchivedBefore != nil {
		if existing, ok := baseMatch["archived_at"]; ok {
			if m, ok := existing.(bson.M); ok {
				m["$lt"] = *query.ArchivedBefore
			}
		} else {
			baseMatch["archived_at"] = bson.M{"$lt": *query.ArchivedBefore}
		}
	}

	metaMatch := buildMongoMetadataFilterMatch(query.MetadataFilters)
	if metaMatch != nil {
		if andList, ok := metaMatch["$and"].(bson.A); ok && len(andList) > 0 {
			baseMatch["$and"] = andList
		}
	}

	if len(baseMatch) > 0 {
		pipeline = append(pipeline, bson.D{{Key: "$match", Value: baseMatch}})
	}
	pipeline = appendLogicalConversationLineage(pipeline, query.Ancestry)

	// 2. For mode=roots, lookup conversation_ancestry and retain documents without parent
	if query.Mode == model.ListModeRoots {
		pipeline = append(pipeline, bson.D{{Key: "$lookup", Value: bson.M{
			"from":         "conversation_ancestry",
			"localField":   "_id",
			"foreignField": "_id",
			"as":           "ancestry_info",
		}}})
		pipeline = append(pipeline, bson.D{{Key: "$unwind", Value: "$ancestry_info"}})
		pipeline = append(pipeline, bson.D{{Key: "$match", Value: bson.M{
			"ancestry_info.parent_conversation_id": bson.M{"$exists": false},
		}}})
		pipeline = append(pipeline, bson.D{{Key: "$project", Value: bson.M{"ancestry_info": 0}}})
	}

	// 3. For mode=latest-fork, sort by (updated_at DESC, created_at DESC, _id DESC), group by conversation_group_id
	if query.Mode == model.ListModeLatestFork {
		pipeline = append(pipeline, bson.D{{Key: "$sort", Value: bson.D{
			{Key: "updated_at", Value: -1},
			{Key: "created_at", Value: -1},
			{Key: "_id", Value: -1},
		}}})
		pipeline = append(pipeline, bson.D{{Key: "$group", Value: bson.M{
			"_id": "$conversation_group_id",
			"doc": bson.M{"$first": "$$ROOT"},
		}}})
		pipeline = append(pipeline, bson.D{{Key: "$replaceRoot", Value: bson.M{"newRoot": "$doc"}}})
	}

	sortField, sortDirection, comparison := mongoConversationSort(query.Sort)

	// 4. Cursor filter
	if anchorValue != nil && anchorID != nil {
		pipeline = append(pipeline, bson.D{{Key: "$match", Value: bson.M{
			"$or": bson.A{
				bson.M{sortField: bson.M{comparison: *anchorValue}},
				bson.M{
					sortField: *anchorValue,
					"_id":     bson.M{comparison: *anchorID},
				},
			},
		}}})
	}

	// 5. Final sort
	pipeline = append(pipeline, bson.D{{Key: "$sort", Value: bson.D{
		{Key: sortField, Value: sortDirection},
		{Key: "_id", Value: sortDirection},
	}}})

	// 6. Limit + 1
	pipeline = append(pipeline, bson.D{{Key: "$limit", Value: int64(query.Limit + 1)}})
	return pipeline
}

func (s *MongoStore) ListConversations(ctx context.Context, userID string, query *string, afterCursor *string, limit int, mode model.ConversationListMode, ancestry model.ConversationAncestryFilter, archived registrystore.ArchiveFilter, metadataFilters []registrystore.ConversationMetadataPredicate, sortOptions ...registrystore.ConversationSort) ([]registrystore.ConversationSummary, *string, error) {
	if err := registrystore.ValidateConversationMetadataPredicates(metadataFilters); err != nil {
		return nil, nil, &registrystore.BadRequestError{Message: err.Error()}
	}

	sort := registrystore.DefaultConversationSort()
	if len(sortOptions) > 0 {
		sort = registrystore.NormalizeConversationSort(sortOptions[0])
	}
	var anchorValue *time.Time
	var anchorID *string
	if afterCursor != nil {
		parsed, legacy, err := registrystore.ParseConversationCursor(*afterCursor, sort)
		if err != nil {
			return nil, nil, &registrystore.BadRequestError{Message: err.Error()}
		}
		if legacy {
			var member memberDoc
			var cursorDoc convDoc
			if err := s.conversations().FindOne(ctx, bson.M{"_id": *afterCursor}).Decode(&cursorDoc); err != nil {
				if errors.Is(err, mongo.ErrNoDocuments) {
					return nil, nil, &registrystore.BadRequestError{Message: fmt.Sprintf("invalid afterCursor %q", *afterCursor)}
				}
				return nil, nil, fmt.Errorf("failed to lookup cursor conversation: %w", err)
			}
			if err := s.memberships().FindOne(ctx, bson.M{"conversation_group_id": cursorDoc.ConversationGroupID, "user_id": userID}).Decode(&member); err != nil {
				if errors.Is(err, mongo.ErrNoDocuments) {
					return nil, nil, &registrystore.BadRequestError{Message: fmt.Sprintf("invalid afterCursor %q", *afterCursor)}
				}
				return nil, nil, fmt.Errorf("failed to lookup cursor membership: %w", err)
			}
			anchorValue = &cursorDoc.CreatedAt
			anchorID = &cursorDoc.ID
		} else {
			anchorValue = &parsed.Value
			anchorID = &parsed.ID
		}
	}

	// Known gap: Mongo does not yet apply the query title filter; the Postgres
	// and SQLite stores do.
	pipeline := buildPublicConversationListPipeline(userID, anchorValue, anchorID, limit, mode, ancestry, archived, metadataFilters, sort)
	opts := buildConversationAggregateOptions(metadataFilters)

	cur, err := s.memberships().Aggregate(ctx, pipeline, opts)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to aggregate conversations: %w", err)
	}
	defer cur.Close(ctx)

	var docs []convPipelineDoc
	if err := cur.All(ctx, &docs); err != nil {
		return nil, nil, fmt.Errorf("failed to decode conversation pipeline docs: %w", err)
	}

	hasMore := len(docs) > limit
	if hasMore {
		docs = docs[:limit]
	}

	summaries := make([]registrystore.ConversationSummary, len(docs))
	for i, d := range docs {
		summary, err := s.conversationSummaryFromDoc(ctx, d.toConvDoc(), d.AccessLevel)
		if err != nil {
			return nil, nil, err
		}
		summaries[i] = summary
	}

	var nextCursor *string
	if hasMore && len(summaries) > 0 {
		c, err := registrystore.EncodeConversationCursor(summaries[len(summaries)-1], sort)
		if err != nil {
			return nil, nil, err
		}
		nextCursor = &c
	}
	return summaries, nextCursor, nil
}

func (s *MongoStore) ListChildConversations(ctx context.Context, userID string, conversationID string, afterCursor *string, limit int) ([]registrystore.ConversationSummary, *string, error) {
	var parent convDoc
	if err := s.conversations().FindOne(ctx, bson.M{"_id": string(conversationID)}).Decode(&parent); err != nil {
		return nil, nil, &registrystore.NotFoundError{Resource: "conversation", ID: string(conversationID)}
	}
	if _, err := s.requireAccess(ctx, userID, parent.ConversationGroupID, model.AccessLevelReader); err != nil {
		return nil, nil, err
	}

	cursor, err := s.memberships().Find(ctx, bson.M{"user_id": userID})
	if err != nil {
		return nil, nil, fmt.Errorf("failed to find memberships: %w", err)
	}
	var mems []memberDoc
	if err := cursor.All(ctx, &mems); err != nil {
		return nil, nil, fmt.Errorf("failed to decode memberships: %w", err)
	}
	accessMap := map[string]model.AccessLevel{}
	groupIDs := make([]string, 0, len(mems))
	for _, m := range mems {
		groupIDs = append(groupIDs, m.ConversationGroupID)
		accessMap[m.ConversationGroupID] = m.AccessLevel
	}
	filter := bson.M{
		"conversation_group_id":      bson.M{"$in": groupIDs},
		"started_by_conversation_id": string(conversationID),
	}
	if afterCursor != nil {
		var cursorDoc convDoc
		if err := s.conversations().FindOne(ctx, bson.M{"_id": *afterCursor}).Decode(&cursorDoc); err == nil {
			filter["$or"] = bson.A{
				bson.M{"created_at": bson.M{"$gt": cursorDoc.CreatedAt}},
				bson.M{"created_at": cursorDoc.CreatedAt, "_id": bson.M{"$gt": cursorDoc.ID}},
			}
		}
	}
	opts := options.Find().SetSort(bson.D{{Key: "created_at", Value: 1}, {Key: "_id", Value: 1}}).SetLimit(int64(limit + 1))
	cur, err := s.conversations().Find(ctx, filter, opts)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to list child conversations: %w", err)
	}
	var docs []convDoc
	if err := cur.All(ctx, &docs); err != nil {
		return nil, nil, fmt.Errorf("failed to decode child conversations: %w", err)
	}
	hasMore := len(docs) > limit
	if hasMore {
		docs = docs[:limit]
	}
	summaries := make([]registrystore.ConversationSummary, len(docs))
	for i, d := range docs {
		summary, err := s.conversationSummaryFromDoc(ctx, d, accessMap[d.ConversationGroupID])
		if err != nil {
			return nil, nil, err
		}
		summaries[i] = summary
	}
	var nextCursor *string
	if hasMore && len(summaries) > 0 {
		c := string(summaries[len(summaries)-1].ID)
		nextCursor = &c
	}
	return summaries, nextCursor, nil
}

func (s *MongoStore) GetConversation(ctx context.Context, userID string, conversationID string) (*registrystore.ConversationDetail, error) {
	var doc convDoc
	err := s.conversations().FindOne(ctx, bson.M{"_id": string(conversationID)}).Decode(&doc)
	if err != nil {
		return nil, &registrystore.NotFoundError{Resource: "conversation", ID: string(conversationID)}
	}
	access, err := s.requireAccess(ctx, userID, doc.ConversationGroupID, model.AccessLevelReader)
	if err != nil {
		return nil, err
	}

	summary, err := s.conversationSummaryFromDoc(ctx, doc, access)
	if err != nil {
		return nil, err
	}
	return &registrystore.ConversationDetail{ConversationSummary: summary}, nil
}

func (s *MongoStore) UpdateConversation(ctx context.Context, userID string, conversationID string, title *string, metadata registrystore.MetadataPatch) (*registrystore.ConversationDetail, error) {
	// Initial read and access check
	var doc convDoc
	err := s.conversations().FindOne(ctx, bson.M{
		"_id": string(conversationID),
	}).Decode(&doc)
	if err != nil {
		return nil, &registrystore.NotFoundError{Resource: "conversation", ID: string(conversationID)}
	}
	if _, err := s.requireAccess(ctx, userID, doc.ConversationGroupID, model.AccessLevelWriter); err != nil {
		return nil, err
	}
	if title == nil && len(metadata) == 0 {
		return s.GetConversation(ctx, userID, conversationID)
	}
	if len(metadata) > 0 && s.metadataPatchBeforeUpdate != nil {
		s.metadataPatchBeforeUpdate()
	}

	pipeline, err := s.conversationPatchPipeline(conversationID, title, metadata)
	if err != nil {
		return nil, err
	}
	_, err = s.conversations().UpdateByID(ctx, conversationID, pipeline)
	if err != nil {
		return nil, fmt.Errorf("failed to update conversation: %w", err)
	}
	return s.GetConversation(ctx, userID, conversationID)
}

func (s *MongoStore) conversationPatchPipeline(conversationID string, title *string, metadata registrystore.MetadataPatch) (mongo.Pipeline, error) {
	// Build atomic aggregation pipeline update with constant-depth metadata expression.
	now := time.Now().UTC()

	// BACKWARD COMPATIBILITY: remove in a future breaking release.
	// Missing revisions on existing schema-v2 documents initialize to zero.
	// Build the $set stage.
	setStage := bson.M{
		"updated_at":     now,
		"patch_revision": bson.M{"$add": bson.A{bson.M{"$ifNull": bson.A{"$patch_revision", 0}}, 1}},
	}

	if title != nil {
		encTitle, err := s.encryptConversationTitle(string(conversationID), *title)
		if err != nil {
			return nil, fmt.Errorf("failed to encrypt title: %w", err)
		}
		setStage["title"] = encTitle
	}

	// Build constant-depth metadata expression if metadata patch is provided
	if metadata != nil {
		// Sort keys for deterministic processing
		keys := make([]string, 0, len(metadata))
		for k := range metadata {
			keys = append(keys, k)
		}
		sort.Strings(keys)

		// Separate set and delete keys; build literal set document with deterministic ordering
		deleteKeys := bson.A{}
		setDoc := bson.D{}
		for _, k := range keys {
			v := metadata[k]
			if v == nil {
				deleteKeys = append(deleteKeys, k)
			} else {
				setDoc = append(setDoc, bson.E{Key: k, Value: v})
			}
		}

		// Base: $ifNull with empty object fallback
		base := bson.M{
			"$ifNull": bson.A{"$metadata", bson.M{}},
		}

		// Merge base with literal set document
		merged := bson.M{
			"$mergeObjects": bson.A{base, bson.M{"$literal": setDoc}},
		}

		// If there are delete keys, remove them in constant depth
		if len(deleteKeys) > 0 {
			// Convert merged object to array of {k, v} pairs
			asArray := bson.M{
				"$objectToArray": merged,
			}
			// Filter out keys in deleteKeys list
			filtered := bson.M{
				"$filter": bson.M{
					"input": asArray,
					"cond": bson.M{
						"$not": bson.A{bson.M{"$in": bson.A{"$$this.k", bson.M{"$literal": deleteKeys}}}},
					},
				},
			}
			// Convert back to object
			setStage["metadata"] = bson.M{
				"$arrayToObject": filtered,
			}
		} else {
			setStage["metadata"] = merged
		}
	}

	pipeline := mongo.Pipeline{
		{{Key: "$set", Value: setStage}},
	}

	return pipeline, nil
}

func (s *MongoStore) ArchiveConversation(ctx context.Context, userID string, conversationID string) error {
	var doc convDoc
	err := s.conversations().FindOne(ctx, bson.M{
		"_id":         string(conversationID),
		"archived_at": bson.M{"$exists": false},
	}).Decode(&doc)
	if err != nil {
		return &registrystore.NotFoundError{Resource: "conversation", ID: string(conversationID)}
	}
	if _, err := s.requireAccess(ctx, userID, doc.ConversationGroupID, model.AccessLevelOwner); err != nil {
		return err
	}

	now := time.Now()
	s.groups().UpdateByID(ctx, doc.ConversationGroupID, bson.M{"$set": bson.M{"archived_at": now}, "$inc": bson.M{"patch_revision": 1}})
	s.conversations().UpdateMany(ctx,
		bson.M{"conversation_group_id": doc.ConversationGroupID, "archived_at": bson.M{"$exists": false}},
		bson.M{"$set": bson.M{"archived_at": now}, "$inc": bson.M{"patch_revision": 1}},
	)

	return nil
}

func (s *MongoStore) ArchiveConversationIfNeeded(ctx context.Context, userID string, conversationID string) (registrystore.ArchiveConversationResult, error) {
	var doc convDoc
	if err := s.conversations().FindOne(ctx, bson.M{"_id": string(conversationID)}).Decode(&doc); err != nil {
		return registrystore.ArchiveConversationResult{}, &registrystore.NotFoundError{Resource: "conversation", ID: string(conversationID)}
	}
	if _, err := s.requireAccess(ctx, userID, doc.ConversationGroupID, model.AccessLevelOwner); err != nil {
		return registrystore.ArchiveConversationResult{}, err
	}
	now := time.Now()
	result, err := s.groups().UpdateOne(ctx, bson.M{"_id": doc.ConversationGroupID, "archived_at": bson.M{"$exists": false}}, bson.M{"$set": bson.M{"archived_at": now}, "$inc": bson.M{"patch_revision": 1}})
	if err != nil {
		return registrystore.ArchiveConversationResult{}, err
	}
	var group groupDoc
	if err := s.groups().FindOne(ctx, bson.M{"_id": doc.ConversationGroupID}).Decode(&group); err != nil {
		return registrystore.ArchiveConversationResult{}, fmt.Errorf("failed to load archived conversation group: %w", err)
	}
	// The group timestamp is authoritative. Always converge conversation documents,
	// including when a prior caller changed the group but failed before UpdateMany.
	if group.ArchivedAt != nil {
		if _, err := s.conversations().UpdateMany(ctx, bson.M{"conversation_group_id": doc.ConversationGroupID}, bson.M{"$set": bson.M{"archived_at": *group.ArchivedAt}, "$inc": bson.M{"patch_revision": 1}}); err != nil {
			return registrystore.ArchiveConversationResult{}, err
		}
	}
	return registrystore.ArchiveConversationResult{ConversationGroupID: strToUUID(doc.ConversationGroupID), Changed: result.ModifiedCount > 0}, nil
}

func (s *MongoStore) UnarchiveConversation(ctx context.Context, userID string, conversationID string) error {
	var doc convDoc
	err := s.conversations().FindOne(ctx, bson.M{
		"_id":         string(conversationID),
		"archived_at": bson.M{"$exists": true},
	}).Decode(&doc)
	if err != nil {
		return &registrystore.NotFoundError{Resource: "conversation", ID: string(conversationID)}
	}
	if _, err := s.requireAccess(ctx, userID, doc.ConversationGroupID, model.AccessLevelOwner); err != nil {
		return err
	}

	s.groups().UpdateByID(ctx, doc.ConversationGroupID, bson.M{"$unset": bson.M{"archived_at": ""}, "$inc": bson.M{"patch_revision": 1}})
	s.conversations().UpdateMany(ctx,
		bson.M{"conversation_group_id": doc.ConversationGroupID, "archived_at": bson.M{"$exists": true}},
		bson.M{"$unset": bson.M{"archived_at": ""}, "$inc": bson.M{"patch_revision": 1}},
	)

	return nil
}

func (s *MongoStore) UnarchiveConversationIfNeeded(ctx context.Context, userID string, conversationID string) (registrystore.UnarchiveConversationResult, error) {
	var doc convDoc
	if err := s.conversations().FindOne(ctx, bson.M{"_id": string(conversationID)}).Decode(&doc); err != nil {
		return registrystore.UnarchiveConversationResult{}, &registrystore.NotFoundError{Resource: "conversation", ID: string(conversationID)}
	}
	if _, err := s.requireAccess(ctx, userID, doc.ConversationGroupID, model.AccessLevelOwner); err != nil {
		return registrystore.UnarchiveConversationResult{}, err
	}
	result, err := s.groups().UpdateOne(ctx, bson.M{"_id": doc.ConversationGroupID, "archived_at": bson.M{"$exists": true}}, bson.M{"$unset": bson.M{"archived_at": ""}, "$inc": bson.M{"patch_revision": 1}})
	if err != nil {
		return registrystore.UnarchiveConversationResult{}, err
	}
	if _, err := s.conversations().UpdateMany(ctx, bson.M{"conversation_group_id": doc.ConversationGroupID, "archived_at": bson.M{"$exists": true}}, bson.M{"$unset": bson.M{"archived_at": ""}, "$inc": bson.M{"patch_revision": 1}}); err != nil {
		return registrystore.UnarchiveConversationResult{}, err
	}
	return registrystore.UnarchiveConversationResult{ConversationGroupID: strToUUID(doc.ConversationGroupID), Changed: result.ModifiedCount > 0}, nil
}

// --- Memberships ---

func (s *MongoStore) ListMemberships(ctx context.Context, userID string, conversationID string, afterCursor *string, limit int) ([]model.ConversationMembership, *string, error) {
	groupID, _, err := s.getGroupAccess(ctx, userID, conversationID, model.AccessLevelReader)
	if err != nil {
		return nil, nil, err
	}

	filter := bson.M{"conversation_group_id": groupID}
	if afterCursor != nil {
		var cursorDoc memberDoc
		err := s.memberships().FindOne(ctx, bson.M{
			"conversation_group_id": groupID,
			"user_id":               *afterCursor,
		}).Decode(&cursorDoc)
		if err == nil {
			filter["created_at"] = bson.M{"$gt": cursorDoc.CreatedAt}
		}
	}

	opts := options.Find().SetSort(bson.D{{Key: "created_at", Value: 1}}).SetLimit(int64(limit + 1))
	cur, err := s.memberships().Find(ctx, filter, opts)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to list memberships: %w", err)
	}
	var docs []memberDoc
	if err := cur.All(ctx, &docs); err != nil {
		return nil, nil, fmt.Errorf("failed to decode memberships: %w", err)
	}

	hasMore := len(docs) > limit
	if hasMore {
		docs = docs[:limit]
	}

	result := make([]model.ConversationMembership, len(docs))
	for i, d := range docs {
		result[i] = model.ConversationMembership{
			ConversationGroupID: strToUUID(d.ConversationGroupID),
			UserID:              d.UserID,
			AccessLevel:         d.AccessLevel,
			CreatedAt:           d.CreatedAt,
		}
	}

	var nextCursor *string
	if hasMore && len(result) > 0 {
		c := result[len(result)-1].UserID
		nextCursor = &c
	}
	return result, nextCursor, nil
}

func (s *MongoStore) ShareConversation(ctx context.Context, userID string, conversationID string, targetUserID string, accessLevel model.AccessLevel) (*model.ConversationMembership, error) {
	groupID, caller, err := s.getGroupAccess(ctx, userID, conversationID, model.AccessLevelManager)
	if err != nil {
		return nil, err
	}
	if err := registrystore.CheckMembershipGrant(userID, targetUserID, caller, accessLevel); err != nil {
		return nil, err
	}

	doc := memberDoc{
		ConversationGroupID: groupID,
		UserID:              targetUserID,
		AccessLevel:         accessLevel,
		CreatedAt:           time.Now(),
	}
	_, err = s.memberships().InsertOne(ctx, doc)
	if err != nil {
		if mongo.IsDuplicateKeyError(err) {
			return nil, &registrystore.ConflictError{Message: "user already has access to this conversation"}
		}
		return nil, fmt.Errorf("failed to share conversation: %w", err)
	}
	return &model.ConversationMembership{
		ConversationGroupID: strToUUID(groupID),
		UserID:              targetUserID,
		AccessLevel:         accessLevel,
		CreatedAt:           doc.CreatedAt,
	}, nil
}

func (s *MongoStore) UpdateMembership(ctx context.Context, userID string, conversationID string, memberUserID string, accessLevel model.AccessLevel) (*model.ConversationMembership, error) {
	groupID, caller, err := s.getGroupAccess(ctx, userID, conversationID, model.AccessLevelManager)
	if err != nil {
		return nil, err
	}
	if err := registrystore.CheckMembershipGrant(userID, memberUserID, caller, accessLevel); err != nil {
		return nil, err
	}

	doc, err := s.membershipForChange(ctx, groupID, memberUserID, caller)
	if err != nil {
		return nil, err
	}
	result, err := s.memberships().UpdateOne(ctx,
		bson.M{"conversation_group_id": groupID, "user_id": memberUserID, "access_level": doc.AccessLevel},
		bson.M{"$set": bson.M{"access_level": accessLevel}},
	)
	if err != nil {
		return nil, fmt.Errorf("failed to update membership: %w", err)
	}
	if result.MatchedCount == 0 {
		return nil, &registrystore.ForbiddenError{}
	}
	return &model.ConversationMembership{
		ConversationGroupID: strToUUID(doc.ConversationGroupID),
		UserID:              doc.UserID,
		AccessLevel:         accessLevel,
		CreatedAt:           doc.CreatedAt,
	}, nil
}

func (s *MongoStore) DeleteMembership(ctx context.Context, userID string, conversationID string, memberUserID string) error {
	groupID, caller, err := s.getGroupAccess(ctx, userID, conversationID, model.AccessLevelManager)
	if err != nil {
		return err
	}
	if userID == memberUserID {
		return &registrystore.ForbiddenError{}
	}

	doc, err := s.membershipForChange(ctx, groupID, memberUserID, caller)
	if err != nil {
		return err
	}

	result, err := s.memberships().DeleteOne(ctx, bson.M{"conversation_group_id": groupID, "user_id": memberUserID, "access_level": doc.AccessLevel})
	if err != nil {
		return err
	}
	if result.DeletedCount == 0 {
		return &registrystore.ForbiddenError{}
	}
	_, err = s.transfers().DeleteMany(ctx, bson.M{"conversation_group_id": groupID, "to_user_id": memberUserID})
	return err
}

func (s *MongoStore) membershipForChange(ctx context.Context, groupID, memberUserID string, caller model.AccessLevel) (*memberDoc, error) {
	var doc memberDoc
	err := s.memberships().FindOne(ctx, bson.M{
		"conversation_group_id": groupID,
		"user_id":               memberUserID,
	}).Decode(&doc)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return nil, &registrystore.NotFoundError{Resource: "membership", ID: memberUserID}
	}
	if err != nil {
		return nil, err
	}
	if err := registrystore.CheckMembershipLevel(caller, doc.AccessLevel); err != nil {
		return nil, err
	}
	return &doc, nil
}

func (s *MongoStore) GetGroupMemberUserIDs(ctx context.Context, conversationGroupID uuid.UUID) ([]string, error) {
	filter := bson.M{"conversation_group_id": conversationGroupID.String()}
	opts := options.Find().SetProjection(bson.M{"user_id": 1, "_id": 0})
	cursor, err := s.memberships().Find(ctx, filter, opts)
	if err != nil {
		return nil, fmt.Errorf("failed to query group member user IDs: %w", err)
	}
	defer cursor.Close(ctx)

	var docs []memberDoc
	if err := cursor.All(ctx, &docs); err != nil {
		return nil, fmt.Errorf("failed to decode group member user IDs: %w", err)
	}

	userIDs := make([]string, len(docs))
	for i, d := range docs {
		userIDs[i] = d.UserID
	}
	return userIDs, nil
}

// --- Forks ---

func (s *MongoStore) ListForks(ctx context.Context, userID string, conversationID string, clientID *string) (*registrystore.ConversationForkNavigation, error) {
	return s.listForks(ctx, userID, conversationID, registrystore.ForkNavigationVisibility{ClientID: clientID})
}

func (s *MongoStore) listForks(ctx context.Context, userID string, conversationID string, visibility registrystore.ForkNavigationVisibility) (*registrystore.ConversationForkNavigation, error) {
	var doc convDoc
	err := s.conversations().FindOne(ctx, bson.M{
		"_id": string(conversationID),
	}).Decode(&doc)
	if err != nil {
		return nil, &registrystore.NotFoundError{Resource: "conversation", ID: string(conversationID)}
	}
	if _, err := s.requireAccess(ctx, userID, doc.ConversationGroupID, model.AccessLevelReader); err != nil {
		return nil, err
	}
	cur, err := s.conversations().Find(ctx, bson.M{"conversation_group_id": doc.ConversationGroupID}, options.Find().SetSort(bson.D{{Key: "created_at", Value: 1}, {Key: "_id", Value: 1}}))
	if err != nil {
		return nil, err
	}
	var conversations []convDoc
	if err := cur.All(ctx, &conversations); err != nil {
		return nil, err
	}
	ancestryCur, err := s.conversationAncestry().Find(ctx, bson.M{"conversation_group_id": doc.ConversationGroupID})
	if err != nil {
		return nil, err
	}
	var ancestryDocs []conversationAncestryDoc
	if err := ancestryCur.All(ctx, &ancestryDocs); err != nil {
		return nil, err
	}
	directByChild := map[string]conversationAncestryDoc{}
	var requested conversationAncestryDoc
	for _, row := range ancestryDocs {
		directByChild[row.ID] = row
		if row.ID == conversationID {
			requested = row
		}
	}
	ancestry := make([]model.ConversationAncestry, 0, len(requested.Ancestors))
	entryIDStrings := []string{}
	for _, row := range requested.Ancestors {
		item := model.ConversationAncestry{ConversationGroupID: strToUUID(doc.ConversationGroupID), DescendantConversationID: conversationID, AncestorConversationID: row.ConversationID, Depth: row.Depth}
		if row.BeforeEntryID != nil {
			id := strToUUID(*row.BeforeEntryID)
			item.BeforeEntryID = &id
			entryIDStrings = append(entryIDStrings, *row.BeforeEntryID)
		}
		ancestry = append(ancestry, item)
	}
	for _, row := range ancestryDocs {
		if row.ForkedAtEntryID != nil {
			entryIDStrings = append(entryIDStrings, *row.ForkedAtEntryID)
		}
	}
	entryMap := map[uuid.UUID]model.Entry{}
	if len(entryIDStrings) > 0 {
		entryCur, err := s.entries().Find(ctx, bson.M{"conversation_group_id": doc.ConversationGroupID, "_id": bson.M{"$in": entryIDStrings}})
		if err != nil {
			return nil, err
		}
		var entryDocs []entryDoc
		if err := entryCur.All(ctx, &entryDocs); err != nil {
			return nil, err
		}
		for _, entry := range entryDocs {
			value, err := s.entryDocToModelWithContent(entry)
			if err != nil {
				return nil, err
			}
			entryMap[value.ID] = value
		}
	}
	firstEntryMatch := bson.M{"conversation_group_id": doc.ConversationGroupID, "channel": string(model.ChannelHistory)}
	if visibility.IncludeAllJournals {
		firstEntryMatch["channel"] = bson.M{"$in": bson.A{string(model.ChannelHistory), string(model.ChannelJournal)}}
	} else if visibility.ClientID != nil {
		delete(firstEntryMatch, "channel")
		firstEntryMatch["$or"] = bson.A{
			bson.M{"channel": string(model.ChannelHistory)},
			bson.M{"channel": string(model.ChannelJournal), "client_id": *visibility.ClientID},
		}
	}
	pipeline := mongo.Pipeline{
		{{Key: "$match", Value: firstEntryMatch}},
		{{Key: "$sort", Value: bson.D{{Key: "conversation_id", Value: 1}, {Key: "created_at", Value: 1}, {Key: "seq", Value: 1}, {Key: "_id", Value: 1}}}},
		{{Key: "$group", Value: bson.M{"_id": "$conversation_id", "entry": bson.M{"$first": "$$ROOT"}}}},
	}
	firstCur, err := s.entries().Aggregate(ctx, pipeline)
	if err != nil {
		return nil, err
	}
	var firstRows []struct {
		Entry entryDoc `bson:"entry"`
	}
	if err := firstCur.All(ctx, &firstRows); err != nil {
		return nil, err
	}
	firstByConversation := map[string]model.Entry{}
	for _, row := range firstRows {
		entry, err := s.entryDocToModelWithContent(row.Entry)
		if err != nil {
			return nil, err
		}
		entryMap[entry.ID] = entry
		firstByConversation[entry.ConversationID] = entry
	}
	records := make([]registrystore.ForkNavigationConversation, 0, len(conversations))
	for _, conversation := range conversations {
		title, err := s.decryptConversationTitle(conversation.ID, conversation.Title)
		if err != nil {
			return nil, fmt.Errorf("decrypt conversation title: %w", err)
		}
		record := registrystore.ForkNavigationConversation{ID: conversation.ID, Title: title, CreatedAt: conversation.CreatedAt}
		if direct := directByChild[conversation.ID]; direct.ParentConversationID != nil {
			record.ForkedAtConversationID = direct.ParentConversationID
			if direct.ForkedAtEntryID != nil {
				id := strToUUID(*direct.ForkedAtEntryID)
				record.ForkedAtEntryID = &id
			}
		}
		if entry, ok := firstByConversation[conversation.ID]; ok {
			id, at := entry.ID, entry.CreatedAt
			record.FirstEntryID, record.FirstEntryCreatedAt, record.FirstEntryPreview = &id, &at, registrystore.ForkEntryPreview(entry.Content)
		}
		records = append(records, record)
	}
	return registrystore.BuildForkNavigation(records, ancestry, entryMap, visibility)
}

// --- Ownership Transfers ---

func (s *MongoStore) ListPendingTransfers(ctx context.Context, userID string, role string, afterCursor *string, limit int) ([]registrystore.OwnershipTransferDto, *string, error) {
	filter := bson.M{}
	switch role {
	case "sender":
		filter["from_user_id"] = userID
	case "recipient":
		filter["to_user_id"] = userID
	default:
		filter["$or"] = bson.A{
			bson.M{"from_user_id": userID},
			bson.M{"to_user_id": userID},
		}
	}

	if afterCursor != nil {
		var cursorDoc transferDoc
		err := s.transfers().FindOne(ctx, bson.M{"_id": *afterCursor}).Decode(&cursorDoc)
		if err == nil {
			filter["created_at"] = bson.M{"$gt": cursorDoc.CreatedAt}
		}
	}

	opts := options.Find().SetSort(bson.D{{Key: "created_at", Value: 1}}).SetLimit(int64(limit + 1))
	cur, err := s.transfers().Find(ctx, filter, opts)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to list transfers: %w", err)
	}
	var docs []transferDoc
	if err := cur.All(ctx, &docs); err != nil {
		return nil, nil, fmt.Errorf("failed to decode transfers: %w", err)
	}

	hasMore := len(docs) > limit
	if hasMore {
		docs = docs[:limit]
	}

	dtos := make([]registrystore.OwnershipTransferDto, len(docs))
	for i, d := range docs {
		dtos[i] = registrystore.OwnershipTransferDto{
			ID:                  strToUUID(d.ID),
			ConversationGroupID: strToUUID(d.ConversationGroupID),
			ConversationID:      s.resolveConversationID(ctx, d.ConversationGroupID),
			FromUserID:          d.FromUserID,
			ToUserID:            d.ToUserID,
			CreatedAt:           d.CreatedAt,
		}
	}

	var nextCursor *string
	if hasMore && len(dtos) > 0 {
		c := dtos[len(dtos)-1].ID.String()
		nextCursor = &c
	}
	return dtos, nextCursor, nil
}

func (s *MongoStore) GetTransfer(ctx context.Context, userID string, transferID uuid.UUID) (*registrystore.OwnershipTransferDto, error) {
	var doc transferDoc
	err := s.transfers().FindOne(ctx, bson.M{"_id": uuidToStr(transferID)}).Decode(&doc)
	if err != nil {
		return nil, &registrystore.NotFoundError{Resource: "transfer", ID: transferID.String()}
	}
	if doc.FromUserID != userID && doc.ToUserID != userID {
		return nil, &registrystore.NotFoundError{Resource: "transfer", ID: transferID.String()}
	}
	return &registrystore.OwnershipTransferDto{
		ID:                  strToUUID(doc.ID),
		ConversationGroupID: strToUUID(doc.ConversationGroupID),
		ConversationID:      s.resolveConversationID(ctx, doc.ConversationGroupID),
		FromUserID:          doc.FromUserID,
		ToUserID:            doc.ToUserID,
		CreatedAt:           doc.CreatedAt,
	}, nil
}

func (s *MongoStore) CreateOwnershipTransfer(ctx context.Context, userID string, conversationID string, toUserID string) (*registrystore.OwnershipTransferDto, error) {
	var conv convDoc
	err := s.conversations().FindOne(ctx, bson.M{
		"_id":         string(conversationID),
		"archived_at": bson.M{"$exists": false},
	}).Decode(&conv)
	if err != nil {
		return nil, &registrystore.NotFoundError{Resource: "conversation", ID: string(conversationID)}
	}
	if _, err := s.requireAccess(ctx, userID, conv.ConversationGroupID, model.AccessLevelOwner); err != nil {
		return nil, err
	}
	if userID == toUserID {
		return nil, &registrystore.ValidationError{Field: "newOwnerUserId", Message: "cannot transfer to yourself"}
	}
	// Parity with Java behavior: recipient must already be a conversation member.
	memberCount, err := s.memberships().CountDocuments(ctx, bson.M{
		"conversation_group_id": conv.ConversationGroupID,
		"user_id":               toUserID,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to validate transfer recipient membership: %w", err)
	}
	if memberCount == 0 {
		return nil, &registrystore.ValidationError{Field: "newOwnerUserId", Message: "recipient must already be a member"}
	}

	// Java parity: query-before-insert duplicate check.
	var existingTransfer transferDoc
	if err := s.transfers().FindOne(ctx, bson.M{"conversation_group_id": conv.ConversationGroupID}).Decode(&existingTransfer); err == nil {
		return nil, &registrystore.ConflictError{
			Message: "a transfer is already pending for this conversation",
			Code:    "TRANSFER_ALREADY_PENDING",
			Details: map[string]interface{}{"existingTransferId": existingTransfer.ID},
		}
	}

	doc := transferDoc{
		ID:                  uuidToStr(uuid.New()),
		ConversationGroupID: conv.ConversationGroupID,
		FromUserID:          userID,
		ToUserID:            toUserID,
		CreatedAt:           time.Now(),
	}
	_, err = s.transfers().InsertOne(ctx, doc)
	if err != nil {
		if mongo.IsDuplicateKeyError(err) {
			return nil, &registrystore.ConflictError{Message: "a transfer is already pending for this conversation"}
		}
		return nil, fmt.Errorf("failed to create transfer: %w", err)
	}
	return &registrystore.OwnershipTransferDto{
		ID:                  strToUUID(doc.ID),
		ConversationGroupID: strToUUID(doc.ConversationGroupID),
		ConversationID:      s.resolveConversationID(ctx, doc.ConversationGroupID),
		FromUserID:          doc.FromUserID,
		ToUserID:            doc.ToUserID,
		CreatedAt:           doc.CreatedAt,
	}, nil
}

func (s *MongoStore) AcceptTransfer(ctx context.Context, userID string, transferID uuid.UUID) error {
	var doc transferDoc
	err := s.transfers().FindOne(ctx, bson.M{"_id": uuidToStr(transferID)}).Decode(&doc)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return &registrystore.NotFoundError{Resource: "transfer", ID: transferID.String()}
	}
	if err != nil {
		return err
	}
	if doc.ToUserID != userID {
		return &registrystore.ForbiddenError{}
	}
	if _, err = s.memberships().UpdateOne(ctx, bson.M{"conversation_group_id": doc.ConversationGroupID, "user_id": doc.FromUserID}, bson.M{"$set": bson.M{"access_level": model.AccessLevelManager}}); err != nil {
		return err
	}
	_, err = s.memberships().UpdateOne(ctx, bson.M{"conversation_group_id": doc.ConversationGroupID, "user_id": doc.ToUserID}, bson.M{"$set": bson.M{"access_level": model.AccessLevelOwner}, "$setOnInsert": bson.M{"created_at": time.Now().UTC()}}, options.UpdateOne().SetUpsert(true))
	if err != nil {
		return err
	}
	if _, err = s.conversations().UpdateMany(ctx, bson.M{"conversation_group_id": doc.ConversationGroupID, "archived_at": bson.M{"$exists": false}}, bson.M{"$set": bson.M{"owner_user_id": doc.ToUserID}}); err != nil {
		return err
	}
	if _, err = s.transfers().DeleteOne(ctx, bson.M{"_id": uuidToStr(transferID)}); err != nil {
		return err
	}
	cursor, err := s.conversations().Find(ctx, bson.M{"conversation_group_id": doc.ConversationGroupID, "archived_at": bson.M{"$exists": false}}, options.Find().SetProjection(bson.M{"_id": 1}).SetSort(bson.D{{Key: "_id", Value: 1}}))
	if err != nil {
		return err
	}
	defer cursor.Close(ctx)
	var conversations []struct {
		ID string `bson:"_id"`
	}
	if err := cursor.All(ctx, &conversations); err != nil {
		return err
	}
	ids := make([]string, 0, len(conversations))
	for _, conversation := range conversations {
		ids = append(ids, conversation.ID)
	}
	_, _, err = eventstream.AppendOutboxEvents(ctx, s, eventstream.OwnershipTransferEvents(strToUUID(doc.ConversationGroupID), doc.FromUserID, doc.ToUserID, ids)...)
	return err
}

func (s *MongoStore) DeleteTransfer(ctx context.Context, userID string, transferID uuid.UUID) error {
	var doc transferDoc
	err := s.transfers().FindOne(ctx, bson.M{"_id": uuidToStr(transferID)}).Decode(&doc)
	if err != nil {
		return &registrystore.NotFoundError{Resource: "transfer", ID: transferID.String()}
	}
	if doc.FromUserID != userID && doc.ToUserID != userID {
		return &registrystore.ForbiddenError{}
	}
	s.transfers().DeleteOne(ctx, bson.M{"_id": uuidToStr(transferID)})
	return nil
}

// --- Entries ---

func (s *MongoStore) GetEntries(ctx context.Context, userID string, conversationID string, query registrystore.EntryListQuery) (*registrystore.PagedEntries, error) {
	var conv convDoc
	err := s.conversations().FindOne(ctx, bson.M{"_id": string(conversationID)}).Decode(&conv)
	if err != nil {
		return nil, &registrystore.NotFoundError{Resource: "conversation", ID: string(conversationID)}
	}
	if _, err := s.requireAccess(ctx, userID, conv.ConversationGroupID, model.AccessLevelReader); err != nil {
		return nil, err
	}

	limit := query.Limit
	if limit <= 0 {
		limit = 50
	}

	afterEntryID := query.AfterCursor
	beforeEntryID := query.BeforeCursor
	tail := query.Tail
	upToEntryID := query.UpToEntryID
	clientID := query.ClientID
	agentID := query.AgentID
	allForks := query.AllForks
	fromSeq := query.FromSeq
	channel := query.Channel
	epochFilter := query.EpochFilter

	// channel==nil means "all channels" (agent without filter).
	var effectiveChannel model.Channel
	if channel != nil {
		effectiveChannel = *channel
	}
	if (effectiveChannel == model.ChannelContext || effectiveChannel == model.ChannelJournal) && clientID == nil {
		return nil, &registrystore.ForbiddenError{}
	}
	if (effectiveChannel == model.ChannelContext || effectiveChannel == model.ChannelJournal) && conv.ClientID != "" && clientID != nil && conv.ClientID != *clientID {
		return nil, &registrystore.ForbiddenError{}
	}

	if allForks && effectiveChannel == model.ChannelHistory {
		docs, afterCursor, beforeCursor, err := s.boundedGroupHistoryDocs(ctx, conv.ConversationGroupID, fromSeq, upToEntryID, afterEntryID, beforeEntryID, tail, limit, query.CreatedAtFilter)
		if err != nil {
			return nil, err
		}
		entries, err := s.entryDocsToModelsWithContent(docs)
		if err != nil {
			return nil, err
		}
		return &registrystore.PagedEntries{Data: entries, AfterCursor: afterCursor, BeforeCursor: beforeCursor}, nil
	}

	if allForks && effectiveChannel == model.ChannelContext {
		docs, afterCursor, beforeCursor, err := s.boundedGroupContextDocs(ctx, conv.ConversationGroupID, clientID, epochFilter, fromSeq, upToEntryID, afterEntryID, beforeEntryID, tail, limit, query.CreatedAtFilter)
		if err != nil {
			return nil, err
		}
		entries, err := s.entryDocsToModelsWithContent(docs)
		if err != nil {
			return nil, err
		}
		return &registrystore.PagedEntries{Data: entries, AfterCursor: afterCursor, BeforeCursor: beforeCursor}, nil
	}

	if allForks && effectiveChannel == model.ChannelJournal {
		docs, afterCursor, beforeCursor, err := s.boundedGroupChannelDocs(ctx, conv.ConversationGroupID, model.ChannelJournal, clientID, fromSeq, upToEntryID, afterEntryID, beforeEntryID, tail, limit, query.CreatedAtFilter)
		if err != nil {
			return nil, err
		}
		entries, err := s.entryDocsToModelsWithContent(docs)
		if err != nil {
			return nil, err
		}
		return &registrystore.PagedEntries{Data: entries, AfterCursor: afterCursor, BeforeCursor: beforeCursor}, nil
	}

	if allForks && effectiveChannel == "" {
		docs, afterCursor, beforeCursor, err := s.boundedGroupAllChannelDocs(ctx, conv.ConversationGroupID, clientID, true, epochFilter, fromSeq, upToEntryID, afterEntryID, beforeEntryID, tail, limit, query.CreatedAtFilter)
		if err != nil {
			return nil, err
		}
		entries, err := s.entryDocsToModelsWithContent(docs)
		if err != nil {
			return nil, err
		}
		return &registrystore.PagedEntries{Data: entries, AfterCursor: afterCursor, BeforeCursor: beforeCursor}, nil
	}

	if allForks {
		docs, err := s.loadEntriesForGroup(ctx, conv.ConversationGroupID)
		if err != nil {
			return nil, err
		}
		filtered := filterEntriesForAllForksDocs(docs, effectiveChannel, clientID, agentID, epochFilter)
		filtered, err = trimEntryDocsToVisiblePrefix(filtered, docs, upToEntryID)
		if err != nil {
			return nil, err
		}
		if fromSeq != nil {
			filtered = filterEntryDocsByFromSeq(filtered, *fromSeq)
		}
		if query.CreatedAtFilter != nil {
			filtered = filterEntryDocsByCreatedAt(filtered, query.CreatedAtFilter)
		}
		page, afterCursor, beforeCursor, pErr := paginateEntryDocsBi(filtered, afterEntryID, beforeEntryID, tail, limit)
		if pErr != nil {
			return nil, &registrystore.BadRequestError{Message: pErr.Error()}
		}
		entries, err := s.entryDocsToModelsWithContent(page)
		if err != nil {
			return nil, err
		}
		return &registrystore.PagedEntries{Data: entries, AfterCursor: afterCursor, BeforeCursor: beforeCursor}, nil
	}

	ancestry, err := s.buildAncestryStack(ctx, conv)
	if err != nil {
		return nil, err
	}

	if effectiveChannel == model.ChannelHistory && !allForks {
		docs, afterCursor, beforeCursor, err := s.boundedVisibleHistoryDocs(ctx, conv, ancestry, fromSeq, upToEntryID, afterEntryID, beforeEntryID, tail, limit, query.CreatedAtFilter)
		if err != nil {
			return nil, err
		}
		entries, err := s.entryDocsToModelsWithContent(docs)
		if err != nil {
			return nil, err
		}
		return &registrystore.PagedEntries{Data: entries, AfterCursor: afterCursor, BeforeCursor: beforeCursor}, nil
	}

	if effectiveChannel == model.ChannelContext && !allForks {
		docs, afterCursor, beforeCursor, err := s.boundedVisibleContextDocs(ctx, conv, ancestry, clientID, epochFilter, fromSeq, upToEntryID, afterEntryID, beforeEntryID, tail, limit, query.CreatedAtFilter)
		if err != nil {
			return nil, err
		}
		entries, err := s.entryDocsToModelsWithContent(docs)
		if err != nil {
			return nil, err
		}
		return &registrystore.PagedEntries{Data: entries, AfterCursor: afterCursor, BeforeCursor: beforeCursor}, nil
	}

	if effectiveChannel == model.ChannelJournal && !allForks {
		docs, afterCursor, beforeCursor, err := s.boundedVisibleChannelDocs(ctx, conv, ancestry, model.ChannelJournal, clientID, fromSeq, upToEntryID, afterEntryID, beforeEntryID, tail, limit, query.CreatedAtFilter)
		if err != nil {
			return nil, err
		}
		entries, err := s.entryDocsToModelsWithContent(docs)
		if err != nil {
			return nil, err
		}
		return &registrystore.PagedEntries{Data: entries, AfterCursor: afterCursor, BeforeCursor: beforeCursor}, nil
	}

	if effectiveChannel == "" && !allForks {
		docs, afterCursor, beforeCursor, err := s.boundedVisibleAllChannelDocs(ctx, conv, ancestry, clientID, true, epochFilter, fromSeq, upToEntryID, afterEntryID, beforeEntryID, tail, limit, query.CreatedAtFilter)
		if err != nil {
			return nil, err
		}
		entries, err := s.entryDocsToModelsWithContent(docs)
		if err != nil {
			return nil, err
		}
		return &registrystore.PagedEntries{Data: entries, AfterCursor: afterCursor, BeforeCursor: beforeCursor}, nil
	}

	visible, err := s.loadVisibleEntriesForConversation(ctx, conv)
	if err != nil {
		return nil, err
	}
	var filtered []entryDoc
	if effectiveChannel == model.ChannelContext {
		filtered = filterVisibleMemoryEntriesWithEpochDocs(visible, *clientID, valueOrEmpty(agentID), epochFilter)
	} else if effectiveChannel == "" {
		// All channels (agent without filter): include scoped channels
		// only when they belong to the calling client.
		filtered = filterEntryDocsForAllChannels(visible, clientID)
	} else {
		filtered = visible
		if effectiveChannel != "" {
			tmp := make([]entryDoc, 0, len(filtered))
			for _, entry := range filtered {
				if !strings.EqualFold(entry.Channel, string(effectiveChannel)) {
					continue
				}
				// Journal entries are client-scoped: only return entries written by this client.
				if effectiveChannel == model.ChannelJournal && clientID != nil {
					if entry.ClientID == nil || *entry.ClientID != *clientID {
						continue
					}
				}
				tmp = append(tmp, entry)
			}
			filtered = tmp
		}
	}
	filtered, err = trimEntryDocsToVisiblePrefix(filtered, visible, upToEntryID)
	if err != nil {
		return nil, err
	}
	if fromSeq != nil {
		filtered = filterEntryDocsByFromSeq(filtered, *fromSeq)
	}
	page, afterCursor, beforeCursor, pErr := paginateEntryDocsBi(filtered, afterEntryID, beforeEntryID, tail, limit)
	if pErr != nil {
		return nil, &registrystore.BadRequestError{Message: pErr.Error()}
	}
	entries, err := s.entryDocsToModelsWithContent(page)
	if err != nil {
		return nil, err
	}
	return &registrystore.PagedEntries{Data: entries, AfterCursor: afterCursor, BeforeCursor: beforeCursor}, nil
}

func (s *MongoStore) GetEntriesBySequence(ctx context.Context, userID string, conversationID string, sequences []uint32) ([]model.Entry, error) {
	if len(sequences) == 0 {
		return []model.Entry{}, nil
	}
	var conv convDoc
	if err := s.conversations().FindOne(ctx, bson.M{"_id": conversationID}).Decode(&conv); err != nil {
		return nil, &registrystore.NotFoundError{Resource: "conversation", ID: conversationID}
	}
	if _, err := s.requireAccess(ctx, userID, conv.ConversationGroupID, model.AccessLevelWriter); err != nil {
		return nil, err
	}

	cursor, err := s.entries().Find(ctx, bson.M{
		"conversation_group_id": conv.ConversationGroupID,
		"conversation_id":       conversationID,
		"seq":                   bson.M{"$in": sequences},
	})
	if err != nil {
		return nil, err
	}
	defer cursor.Close(ctx)
	var docs []entryDoc
	if err := cursor.All(ctx, &docs); err != nil {
		return nil, err
	}
	return s.entryDocsToModelsWithContent(docs)
}

func (s *MongoStore) GetEntryGroupID(ctx context.Context, entryID uuid.UUID) (uuid.UUID, error) {
	var entry entryDoc
	err := s.entries().FindOne(ctx, bson.M{"_id": uuidToStr(entryID)}).Decode(&entry)
	if err != nil {
		return uuid.Nil, &registrystore.NotFoundError{Resource: "entry", ID: entryID.String()}
	}
	return strToUUID(entry.ConversationGroupID), nil
}

func (s *MongoStore) AdminGetEntryByID(ctx context.Context, entryID uuid.UUID) (*model.Entry, error) {
	var doc entryDoc
	err := s.entries().FindOne(ctx, bson.M{"_id": uuidToStr(entryID)}).Decode(&doc)
	if err != nil {
		if errors.Is(err, mongo.ErrNoDocuments) {
			return nil, &registrystore.NotFoundError{Resource: "entry", ID: entryID.String()}
		}
		return nil, err
	}

	entry, err := s.entryDocToModelWithContent(doc)
	if err != nil {
		return nil, err
	}

	return &entry, nil
}

func (s *MongoStore) AppendEntries(ctx context.Context, userID string, conversationID string, entries []registrystore.CreateEntryRequest, clientID *string, agentID *string, epoch *int64) ([]model.Entry, error) {
	return s.appendEntries(ctx, userID, conversationID, entries, clientID, agentID, epoch, false)
}

func (s *MongoStore) AppendEntriesBeforeUnarchive(ctx context.Context, userID string, conversationID string, entries []registrystore.CreateEntryRequest, clientID *string, agentID *string, epoch *int64) ([]model.Entry, error) {
	return s.appendEntries(ctx, userID, conversationID, entries, clientID, agentID, epoch, true)
}

func (s *MongoStore) appendEntries(ctx context.Context, userID string, conversationID string, entries []registrystore.CreateEntryRequest, clientID *string, agentID *string, epoch *int64, allowArchived bool) ([]model.Entry, error) {
	if len(entries) == 0 {
		return []model.Entry{}, nil
	}
	if err := registrystore.ValidateAppendSequences(entries); err != nil {
		return nil, err
	}
	if err := registrystore.ValidateEntryEpochChannels(entries, epoch); err != nil {
		return nil, &registrystore.ValidationError{Field: "epoch", Message: err.Error()}
	}
	var conv convDoc
	err := s.conversations().FindOne(ctx, bson.M{
		"_id": string(conversationID),
	}).Decode(&conv)
	if err != nil {
		// Auto-create conversation if it doesn't exist (Java/Postgres parity).
		// Check first entry for fork metadata.
		var forkedAtConvID *string
		var forkedAtEntryID *uuid.UUID
		if len(entries) > 0 {
			forkedAtConvID = entries[0].ForkedAtConversationID
			forkedAtEntryID = entries[0].ForkedAtEntryID
		}
		var startedByConversationID *string
		var startedByEntryID *uuid.UUID
		if len(entries) > 0 {
			startedByConversationID = entries[0].StartedByConversationID
			startedByEntryID = entries[0].StartedByEntryID
		}
		resolvedClientID := ""
		if clientID != nil {
			resolvedClientID = *clientID
		}
		detail, createErr := s.createConversation(ctx, userID, resolvedClientID, agentID, conversationID, "", nil, forkedAtConvID, forkedAtEntryID, startedByConversationID, startedByEntryID)
		if createErr != nil {
			// createConversation handles the raw PK violation internally and returns
			// ConversationIDConflictError when fields differ. In the auto-create path
			// that means the conversation already exists — load it and continue.
			var convIDConflict *registrystore.ConversationIDConflictError
			if !errors.As(createErr, &convIDConflict) {
				return nil, createErr
			}
			// Load the existing conversation by ID and continue with the append.
			var existingDoc convDoc
			if findErr := s.conversations().FindOne(ctx,
				bson.M{"_id": string(conversationID)},
			).Decode(&existingDoc); findErr != nil {
				return nil, createErr
			}
			conv = existingDoc
		} else {
			conv = convDoc{
				ID:                  string(detail.Conversation.ID),
				ConversationGroupID: uuidToStr(detail.Conversation.ConversationGroupID),
				OwnerUserID:         detail.Conversation.OwnerUserID,
			}
		}
	}
	// Block appending to archived conversations. Use explicit unarchive via conversationPatch.archived=false first.
	if conv.ArchivedAt != nil && !allowArchived {
		return nil, &registrystore.NotFoundError{Resource: "conversation", ID: conversationID}
	}
	if _, err := s.requireAccess(ctx, userID, conv.ConversationGroupID, model.AccessLevelWriter); err != nil {
		return nil, err
	}
	if clientID != nil {
		for _, req := range entries {
			ch := model.Channel(strings.ToLower(req.Channel))
			if (ch == model.ChannelContext || ch == model.ChannelJournal) && conv.ClientID != "" && conv.ClientID != *clientID {
				return nil, &registrystore.ForbiddenError{}
			}
		}
	}

	batch, err := s.reserveAppendBatch(ctx, conv, registrystore.SequencedAppendRequest{Entries: entries, UserID: userID, ClientID: clientID, AgentID: agentID, Epoch: epoch})
	if err != nil {
		return nil, err
	}
	now := batch.Start
	anchor := batch.Request.Anchor()
	var batchData []byte
	if len(entries) > 1 && anchor >= 0 {
		data, err := registrystore.EncodeAppendBatch(ctx, s, batch)
		if err != nil {
			return nil, err
		}
		batchData, err = s.encryptEntryContent(batch.IDs[anchor].String(), data)
		if err != nil {
			return nil, err
		}
	}
	result := make([]model.Entry, len(entries))
	positions := make([]int, 0, len(entries))
	// Persist the anchor before any unsequenced prefix so a crash always leaves
	// the complete definition from which recovery can resume.
	if len(batchData) > 0 {
		positions = append(positions, anchor)
	}
	for i := range entries {
		if len(batchData) == 0 || i != anchor {
			positions = append(positions, i)
		}
	}
	for _, i := range positions {
		entry := batch.Entry(i, conversationID, strToUUID(conv.ConversationGroupID))
		doc, err := s.appendBatchDoc(entry, entries[i].Role)
		if err != nil {
			return nil, err
		}
		if i == anchor {
			doc.AppendBatch = batchData
		}
		if _, err := s.entries().InsertOne(ctx, doc); err != nil {
			if mongo.IsDuplicateKeyError(err) {
				// A duplicate aborts a MongoDB transaction. Return the domain conflict
				// immediately so recovery runs in a fresh scope instead of querying it.
				if session := mongo.SessionFromContext(ctx); session != nil && session.TransactionRunning() {
					return nil, registrystore.NewDuplicateSequenceConflict()
				}
				var occupied entryDoc
				lookupErr := s.entries().FindOne(ctx, bson.M{"_id": doc.ID}).Decode(&occupied)
				if errors.Is(lookupErr, mongo.ErrNoDocuments) {
					// An unrelated sequence conflict rejects the new batch. Remove only
					// positions inserted by this attempt, retaining recoverable interrupted writes.
					if cleanupErr := s.removePartiallyAppendedEntries(ctx, result); cleanupErr != nil {
						return nil, cleanupErr
					}
				} else if lookupErr != nil {
					return nil, lookupErr
				}
				// Recovery can fill this same reserved ID while the original writer runs.

				return nil, registrystore.NewDuplicateSequenceConflict()
			}
			return nil, fmt.Errorf("failed to append entry: %w", err)
		}
		result[i] = entry
	}

	// Derive conversation title from first history entry if title is empty.
	if len(conv.Title) == 0 {
		for _, e := range result {
			if e.Channel == model.ChannelHistory {
				title := deriveTitleFromContent(string(e.Content))
				if title != "" {
					encTitle, err := s.encryptConversationTitle(string(conversationID), title)
					if err != nil {
						return nil, fmt.Errorf("failed to encrypt title: %w", err)
					}
					if _, err := s.conversations().UpdateByID(ctx, string(conversationID), bson.M{"$set": bson.M{"title": encTitle, "updated_at": now}, "$inc": bson.M{"patch_revision": 1}}); err != nil {
						return nil, fmt.Errorf("failed to update derived title: %w", err)
					}
				}
				break
			}
		}
	}

	s.conversations().UpdateByID(ctx, string(conversationID), bson.M{"$set": bson.M{"updated_at": now}})

	if len(batchData) > 0 {
		completed, err := s.finishAppendBatch(ctx, result[anchor], batch)
		if err != nil {
			return nil, err
		}
		if !completed {
			return nil, registrystore.NewDuplicateSequenceConflict()
		}
	}

	// Warm the cache only after the write attempt commits. MongoDB can replay a
	// transaction callback, and cache state from an aborted attempt would make
	// the retry observe entries that do not exist in its transaction snapshot.
	if clientID != nil {
		for _, e := range result {
			if e.Channel == model.ChannelContext {
				if ancestry, err := s.buildAncestryStack(ctx, conv); err == nil {
					cacheClientID := *clientID
					cacheAgentID := valueOrEmpty(agentID)
					txscope.AfterCommit(ctx, func(commitCtx context.Context) {
						s.warmEntriesCache(commitCtx, conv, ancestry, cacheClientID, cacheAgentID)
					})
				}
				break
			}
		}
	}

	return result, nil
}

func deriveTitleFromContent(content string) string {
	var arr []map[string]any
	if err := json.Unmarshal([]byte(content), &arr); err == nil && len(arr) > 0 {
		if text, ok := arr[0]["text"].(string); ok && text != "" {
			if len(text) > 40 {
				return text[:40]
			}
			return text
		}
	}
	return ""
}

func (s *MongoStore) SyncAgentEntry(ctx context.Context, userID string, conversationID string, entry registrystore.CreateEntryRequest, clientID string, agentID *string) (*registrystore.SyncResult, error) {
	incomingContent := parseContentArray(entry.Content)

	autoCreated := false
	var conv convDoc
	err := s.conversations().FindOne(ctx, bson.M{
		"_id": string(conversationID),
	}).Decode(&conv)
	if err != nil {
		// Auto-create conversation if it does not exist and content is non-empty.
		if len(incomingContent) == 0 {
			return &registrystore.SyncResult{NoOp: true}, nil
		}
		conv, err = s.autoCreateConversation(ctx, userID, clientID, conversationID, agentID)
		if err != nil {
			return nil, err
		}
		autoCreated = true
	}
	// Block syncing to archived conversations. Use explicit unarchive via conversationPatch.archived=false first.
	if !autoCreated && conv.ArchivedAt != nil {
		return nil, &registrystore.NotFoundError{Resource: "conversation", ID: conversationID}
	}
	if _, err := s.requireAccess(ctx, userID, conv.ConversationGroupID, model.AccessLevelWriter); err != nil {
		return nil, err
	}
	if conv.ClientID != "" && conv.ClientID != clientID {
		return nil, &registrystore.ForbiddenError{}
	}
	if autoCreated && s.entriesCache != nil {
		cacheKey := scopedAgentCacheKey(clientID, valueOrEmpty(agentID))
		txscope.AfterCommit(ctx, func(commitCtx context.Context) {
			if err := s.entriesCache.Remove(commitCtx, conversationID, cacheKey); err != nil {
				log.Warn("Failed to invalidate auto-created conversation cache", "conversationId", conversationID, "err", err)
			}
		})
	}

	ancestry, err := s.buildAncestryStack(ctx, conv)
	if err != nil {
		return nil, err
	}

	latestEntries, err := s.fetchLatestMemoryEntries(ctx, conv, ancestry, clientID, valueOrEmpty(agentID))
	if err != nil {
		return nil, fmt.Errorf("failed to load entries for sync: %w", err)
	}

	existingContent, err := flattenMemoryContentEntries(s, latestEntries)
	if err != nil {
		return nil, err
	}

	// Compute the current latest epoch value.
	var latestEpoch *int64
	for _, e := range latestEntries {
		if e.Epoch == nil {
			continue
		}
		if latestEpoch == nil || *e.Epoch > *latestEpoch {
			v := *e.Epoch
			latestEpoch = &v
		}
	}

	// Empty incoming content on empty existing = no-op.
	if len(incomingContent) == 0 && len(existingContent) == 0 {
		return &registrystore.SyncResult{NoOp: true, Epoch: latestEpoch}, nil
	}

	// No-op when incoming matches existing exactly.
	if reflect.DeepEqual(existingContent, incomingContent) {
		return &registrystore.SyncResult{NoOp: true, Epoch: latestEpoch}, nil
	}

	var appendContent json.RawMessage
	var epochToUse int64
	epochIncremented := false
	if latestEpoch != nil {
		epochToUse = *latestEpoch
	} else {
		epochToUse = 1
		// Only mark epoch as incremented when the conversation was auto-created.
		epochIncremented = autoCreated
	}

	if len(incomingContent) == 0 {
		// Empty sync clears memory: create new epoch with empty content.
		if latestEpoch != nil {
			epochToUse = *latestEpoch + 1
		}
		epochIncremented = true
		appendContent = json.RawMessage("[]")
	} else if isPrefixContent(existingContent, incomingContent) {
		delta := incomingContent[len(existingContent):]
		if len(delta) == 0 {
			return &registrystore.SyncResult{NoOp: true, Epoch: latestEpoch}, nil
		}
		appendContent = marshalContentArray(delta)
	} else {
		// Divergence from latest epoch: start a new epoch with the full incoming content.
		if latestEpoch != nil {
			epochToUse = *latestEpoch + 1
			epochIncremented = true
		}
		appendContent = marshalContentArray(incomingContent)
	}

	reservation, err := s.reserveAppendBatch(ctx, conv, registrystore.SequencedAppendRequest{Entries: []registrystore.CreateEntryRequest{entry}})
	if err != nil {
		return nil, err
	}
	now := reservation.Start
	entryID := uuidToStr(uuid.New())
	encContent, err := s.encryptEntryContent(entryID, appendContent)
	if err != nil {
		return nil, fmt.Errorf("failed to encrypt entry content: %w", err)
	}
	doc := entryDoc{
		ID:                  entryID,
		ConversationID:      string(conversationID),
		ConversationGroupID: conv.ConversationGroupID,
		UserID:              &userID,
		ClientID:            &clientID,
		AgentID:             agentID,
		Channel:             string(model.ChannelContext),
		Epoch:               &epochToUse,
		Seq:                 entry.Seq,
		ContentType:         entry.ContentType,
		Content:             encContent,
		IndexedContent:      entry.IndexedContent,
		CreatedAt:           now,
	}
	if _, err := s.entries().InsertOne(ctx, doc); err != nil {
		if mongo.IsDuplicateKeyError(err) {
			return nil, registrystore.NewDuplicateSequenceConflict()
		}
		return nil, fmt.Errorf("failed to sync entry: %w", err)
	}
	cacheAgentID := valueOrEmpty(agentID)
	txscope.AfterCommit(ctx, func(commitCtx context.Context) {
		s.warmEntriesCache(commitCtx, conv, ancestry, clientID, cacheAgentID)
	})
	e := s.entryDocToModel(doc)
	e.Content = appendContent
	return &registrystore.SyncResult{Entry: &e, Epoch: &epochToUse, NoOp: false, EpochIncremented: epochIncremented}, nil
}

// autoCreateConversation creates a conversation with a given ID for sync auto-creation.
// Like normal root creation it must also write the ancestry self document, or
// ancestry-backed context and entry-listing reads fail after the first sync.
func (s *MongoStore) autoCreateConversation(ctx context.Context, userID string, clientID string, conversationID string, agentID *string) (convDoc, error) {
	now := time.Now()
	groupID := uuid.New().String()

	group := groupDoc{
		ID:        groupID,
		CreatedAt: now,
	}
	if _, err := s.groups().InsertOne(ctx, group); err != nil {
		return convDoc{}, fmt.Errorf("failed to create conversation group: %w", err)
	}

	conv := convDoc{
		ID:                  string(conversationID),
		ConversationGroupID: groupID,
		OwnerUserID:         userID,
		ClientID:            clientID,
		AgentID:             agentID,
		CreatedAt:           now,
		UpdatedAt:           now,
	}
	ancestryDoc, err := s.createConversationAncestryDoc(ctx, conv.ID, groupID, nil, nil, nil)
	if err != nil {
		return convDoc{}, err
	}
	if _, err := s.conversationAncestry().InsertOne(ctx, ancestryDoc); err != nil {
		return convDoc{}, fmt.Errorf("failed to create conversation ancestry: %w", err)
	}
	if s.beforeConversationInsert != nil {
		if err := s.beforeConversationInsert(); err != nil {
			return convDoc{}, err
		}
	}
	if _, err := s.conversations().InsertOne(ctx, conv); err != nil {
		return convDoc{}, fmt.Errorf("failed to create conversation: %w", err)
	}
	if s.beforeMembershipInsert != nil {
		if err := s.beforeMembershipInsert(); err != nil {
			return convDoc{}, err
		}
	}

	member := memberDoc{
		ConversationGroupID: groupID,
		UserID:              userID,
		AccessLevel:         model.AccessLevelOwner,
		CreatedAt:           now,
	}
	if _, err := s.memberships().InsertOne(ctx, member); err != nil {
		return convDoc{}, fmt.Errorf("failed to create membership: %w", err)
	}

	if err := eventstream.AppendCreatedMemberships(ctx, s, []model.ConversationMembership{{ConversationGroupID: strToUUID(member.ConversationGroupID), UserID: member.UserID, AccessLevel: member.AccessLevel, CreatedAt: member.CreatedAt}}); err != nil {
		return convDoc{}, err
	}

	return conv, nil
}

// --- Indexing ---

func (s *MongoStore) IndexEntries(ctx context.Context, entries []registrystore.IndexEntryRequest) (*registrystore.IndexConversationsResponse, error) {
	count := 0
	for _, req := range entries {
		// Validate that the entry exists and belongs to the specified conversation's group.
		var conv convDoc
		err := s.conversations().FindOne(ctx, bson.M{"_id": string(req.ConversationID)}).Decode(&conv)
		if err != nil {
			return nil, &registrystore.NotFoundError{Resource: "entry", ID: req.EntryID.String()}
		}
		result, err := s.entries().UpdateOne(ctx, bson.M{
			"_id":                   uuidToStr(req.EntryID),
			"conversation_group_id": conv.ConversationGroupID,
		}, bson.M{
			"$set": bson.M{"indexed_content": req.IndexedContent},
		})
		if err != nil {
			log.Error("Failed to index entry", "err", err, "entryId", req.EntryID)
			continue
		}
		if result.ModifiedCount == 0 && result.MatchedCount == 0 {
			return nil, &registrystore.NotFoundError{Resource: "entry", ID: req.EntryID.String()}
		}
		count++
	}
	return &registrystore.IndexConversationsResponse{Indexed: count}, nil
}

func (s *MongoStore) ListUnindexedEntries(ctx context.Context, limit int, afterCursor *string) ([]model.Entry, *string, error) {
	filter := bson.M{
		"channel":         string(model.ChannelHistory),
		"indexed_content": bson.M{"$exists": false},
	}
	if afterCursor != nil {
		var cursorEntry entryDoc
		err := s.entries().FindOne(ctx, bson.M{"_id": *afterCursor}).Decode(&cursorEntry)
		if err == nil {
			filter["created_at"] = bson.M{"$gt": cursorEntry.CreatedAt}
		}
	}

	opts := options.Find().SetSort(bson.D{{Key: "created_at", Value: 1}}).SetLimit(int64(limit + 1))
	cur, err := s.entries().Find(ctx, filter, opts)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to list unindexed entries: %w", err)
	}
	var docs []entryDoc
	if err := cur.All(ctx, &docs); err != nil {
		return nil, nil, fmt.Errorf("failed to decode entries: %w", err)
	}

	hasMore := len(docs) > limit
	if hasMore {
		docs = docs[:limit]
	}

	entries, err := s.entryDocsToModelsWithContent(docs)
	if err != nil {
		return nil, nil, err
	}

	var nextCursor *string
	if hasMore && len(entries) > 0 {
		c := entries[len(entries)-1].ID.String()
		nextCursor = &c
	}
	return entries, nextCursor, nil
}

func (s *MongoStore) FindEntriesPendingVectorIndexing(ctx context.Context, limit int) ([]model.Entry, error) {
	filter := bson.M{
		"indexed_content": bson.M{"$exists": true, "$ne": nil},
		"indexed_at":      bson.M{"$exists": false},
	}
	opts := options.Find().SetSort(bson.D{{Key: "created_at", Value: 1}}).SetLimit(int64(limit))
	cur, err := s.entries().Find(ctx, filter, opts)
	if err != nil {
		return nil, fmt.Errorf("failed to find entries pending vector indexing: %w", err)
	}
	var docs []entryDoc
	if err := cur.All(ctx, &docs); err != nil {
		return nil, fmt.Errorf("failed to decode entries: %w", err)
	}

	entries, err := s.entryDocsToModelsWithContent(docs)
	if err != nil {
		return nil, err
	}
	return entries, nil
}

func (s *MongoStore) SetIndexedAt(ctx context.Context, entryID uuid.UUID, conversationGroupID uuid.UUID, indexedAt time.Time) error {
	_, err := s.entries().UpdateOne(ctx,
		bson.M{"_id": uuidToStr(entryID), "conversation_group_id": uuidToStr(conversationGroupID)},
		bson.M{"$set": bson.M{"indexed_at": indexedAt}},
	)
	return err
}

// --- Search ---

func (s *MongoStore) ListConversationGroupIDs(ctx context.Context, userID string) ([]uuid.UUID, error) {
	cur, err := s.memberships().Find(ctx, bson.M{"user_id": userID})
	if err != nil {
		return nil, fmt.Errorf("list group IDs: %w", err)
	}
	var mems []memberDoc
	if err := cur.All(ctx, &mems); err != nil {
		return nil, fmt.Errorf("decode memberships: %w", err)
	}
	seen := make(map[string]bool, len(mems))
	var ids []uuid.UUID
	for _, m := range mems {
		if !seen[m.ConversationGroupID] {
			seen[m.ConversationGroupID] = true
			ids = append(ids, strToUUID(m.ConversationGroupID))
		}
	}
	return ids, nil
}

func (s *MongoStore) FetchSearchResultDetails(ctx context.Context, userID string, entryIDs []uuid.UUID, includeEntry bool) ([]registrystore.SearchResult, error) {
	if len(entryIDs) == 0 {
		return nil, nil
	}
	strIDs := make([]string, len(entryIDs))
	for i, id := range entryIDs {
		strIDs[i] = id.String()
	}
	// Get user's accessible group IDs for access control.
	cur, err := s.memberships().Find(ctx, bson.M{"user_id": userID})
	if err != nil {
		return nil, fmt.Errorf("list memberships: %w", err)
	}
	var mems []memberDoc
	if err := cur.All(ctx, &mems); err != nil {
		return nil, fmt.Errorf("decode memberships: %w", err)
	}
	groupSet := make(map[string]bool, len(mems))
	for _, m := range mems {
		groupSet[m.ConversationGroupID] = true
	}
	entryCur, err := s.entries().Find(ctx, bson.M{"_id": bson.M{"$in": strIDs}})
	if err != nil {
		return nil, fmt.Errorf("fetch entries: %w", err)
	}
	var docs []entryDoc
	if err := entryCur.All(ctx, &docs); err != nil {
		return nil, fmt.Errorf("decode entries: %w", err)
	}
	results := make([]registrystore.SearchResult, 0, len(docs))
	for _, d := range docs {
		if !groupSet[d.ConversationGroupID] {
			continue
		}
		r := registrystore.SearchResult{
			EntryID:        strToUUID(d.ID),
			ConversationID: string(d.ConversationID),
		}
		r.ConversationTitle = s.lookupConversationTitle(ctx, d.ConversationID)
		if d.IndexedContent != nil && *d.IndexedContent != "" {
			h := extractHighlight(*d.IndexedContent)
			r.Highlights = &h
		}
		if includeEntry {
			e, err := s.entryDocToModelWithContent(d)
			if err != nil {
				return nil, err
			}
			r.Entry = &e
		}
		results = append(results, r)
	}
	return results, nil
}

func paginateMongoSearchResultsByEntryCursor(results []registrystore.SearchResult, afterCursor *string, limit int) ([]registrystore.SearchResult, *string, error) {
	if limit <= 0 {
		limit = 20
	}
	start := 0
	if afterCursor != nil {
		cursorID, err := uuid.Parse(strings.TrimSpace(*afterCursor))
		if err != nil {
			return nil, nil, fmt.Errorf("invalid afterCursor: %w", err)
		}
		start = len(results)
		for i := range results {
			if results[i].EntryID == cursorID {
				start = i + 1
				break
			}
		}
	}
	if start >= len(results) {
		return []registrystore.SearchResult{}, nil, nil
	}
	end := start + limit
	if end > len(results) {
		end = len(results)
	}
	page := results[start:end]
	var next *string
	if end < len(results) && len(page) > 0 {
		v := page[len(page)-1].EntryID.String()
		next = &v
	}
	return page, next, nil
}

func (s *MongoStore) SearchEntries(ctx context.Context, userID string, query string, afterCursor *string, limit int, includeEntry bool, groupByConversation bool) (*registrystore.SearchResults, error) {
	cur, err := s.memberships().Find(ctx, bson.M{"user_id": userID})
	if err != nil {
		return nil, fmt.Errorf("failed to find memberships: %w", err)
	}
	var mems []memberDoc
	if err := cur.All(ctx, &mems); err != nil {
		return nil, fmt.Errorf("failed to decode memberships: %w", err)
	}

	groupIDs := make([]string, len(mems))
	for i, m := range mems {
		groupIDs[i] = m.ConversationGroupID
	}
	if len(groupIDs) == 0 {
		return &registrystore.SearchResults{Data: []registrystore.SearchResult{}}, nil
	}

	filter := bson.M{
		"$text":                 bson.M{"$search": query},
		"conversation_group_id": bson.M{"$in": groupIDs},
	}
	// Project and sort by text relevance score with deterministic tie-break.
	opts := options.Find().
		SetProjection(bson.M{"score": bson.M{"$meta": "textScore"}}).
		SetSort(bson.D{
			{Key: "score", Value: bson.M{"$meta": "textScore"}},
			{Key: "_id", Value: 1},
		})
	searchCur, err := s.entries().Find(ctx, filter, opts)
	if err != nil {
		return nil, fmt.Errorf("search failed: %w", err)
	}
	var docs []entrySearchDoc
	if err := searchCur.All(ctx, &docs); err != nil {
		return nil, fmt.Errorf("failed to decode search results: %w", err)
	}

	results := make([]registrystore.SearchResult, 0, len(docs))
	seenConversation := map[string]struct{}{}
	for _, d := range docs {
		conversationID := string(d.ConversationID)
		if groupByConversation {
			if _, exists := seenConversation[conversationID]; exists {
				continue
			}
			seenConversation[conversationID] = struct{}{}
		}
		item := registrystore.SearchResult{
			EntryID:        strToUUID(d.ID),
			ConversationID: conversationID,
			Score:          d.TextScore,
			Kind:           "mongo",
		}
		item.ConversationTitle = s.lookupConversationTitle(ctx, d.ConversationID)
		if d.IndexedContent != nil && *d.IndexedContent != "" {
			h := extractHighlight(*d.IndexedContent)
			item.Highlights = &h
		}
		if includeEntry {
			e, err := s.entryDocToModelWithContent(d.asEntryDoc())
			if err != nil {
				return nil, err
			}
			item.Entry = &e
		}
		results = append(results, item)
	}

	page, cursor, err := paginateMongoSearchResultsByEntryCursor(results, afterCursor, limit)
	if err != nil {
		return nil, err
	}
	return &registrystore.SearchResults{Data: page, AfterCursor: cursor}, nil
}

// --- Admin ---

func (s *MongoStore) AdminListConversations(ctx context.Context, query registrystore.AdminConversationQuery) ([]registrystore.ConversationSummary, *string, error) {
	if err := registrystore.ValidateConversationMetadataPredicates(query.MetadataFilters); err != nil {
		return nil, nil, &registrystore.BadRequestError{Message: err.Error()}
	}

	query.Sort = registrystore.NormalizeConversationSort(query.Sort)
	var anchorValue *time.Time
	var anchorID *string
	if query.AfterCursor != nil {
		parsed, legacy, err := registrystore.ParseConversationCursor(*query.AfterCursor, query.Sort)
		if err != nil {
			return nil, nil, &registrystore.BadRequestError{Message: err.Error()}
		}
		if legacy {
			var cursorDoc convDoc
			if err := s.conversations().FindOne(ctx, bson.M{"_id": *query.AfterCursor}).Decode(&cursorDoc); err != nil {
				if errors.Is(err, mongo.ErrNoDocuments) {
					return nil, nil, &registrystore.BadRequestError{Message: fmt.Sprintf("invalid afterCursor %q", *query.AfterCursor)}
				}
				return nil, nil, fmt.Errorf("failed to lookup cursor conversation: %w", err)
			}
			anchorValue = &cursorDoc.CreatedAt
			anchorID = &cursorDoc.ID
		} else {
			anchorValue = &parsed.Value
			anchorID = &parsed.ID
		}
	}

	pipeline := buildAdminConversationListPipeline(query, anchorValue, anchorID)
	opts := buildConversationAggregateOptions(query.MetadataFilters)

	cur, err := s.conversations().Aggregate(ctx, pipeline, opts)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to aggregate admin conversations: %w", err)
	}
	defer cur.Close(ctx)

	var docs []convDoc
	if err := cur.All(ctx, &docs); err != nil {
		return nil, nil, fmt.Errorf("failed to decode admin conversations: %w", err)
	}

	hasMore := len(docs) > query.Limit
	if hasMore {
		docs = docs[:query.Limit]
	}

	summaries := make([]registrystore.ConversationSummary, len(docs))
	for i, d := range docs {
		summary, err := s.conversationSummaryFromDoc(ctx, d, model.AccessLevelOwner)
		if err != nil {
			return nil, nil, err
		}
		summaries[i] = summary
	}

	var nextCursor *string
	if hasMore && len(summaries) > 0 {
		c, err := registrystore.EncodeConversationCursor(summaries[len(summaries)-1], query.Sort)
		if err != nil {
			return nil, nil, err
		}
		nextCursor = &c
	}
	return summaries, nextCursor, nil
}

func (s *MongoStore) AdminListChildConversations(ctx context.Context, conversationID string, afterCursor *string, limit int) ([]registrystore.ConversationSummary, *string, error) {
	filter := bson.M{
		"started_by_conversation_id": string(conversationID),
	}
	if afterCursor != nil {
		var cursorDoc convDoc
		if err := s.conversations().FindOne(ctx, bson.M{"_id": *afterCursor}).Decode(&cursorDoc); err == nil {
			filter["$or"] = bson.A{
				bson.M{"created_at": bson.M{"$gt": cursorDoc.CreatedAt}},
				bson.M{"created_at": cursorDoc.CreatedAt, "_id": bson.M{"$gt": cursorDoc.ID}},
			}
		}
	}
	opts := options.Find().SetSort(bson.D{{Key: "created_at", Value: 1}, {Key: "_id", Value: 1}}).SetLimit(int64(limit + 1))
	cur, err := s.conversations().Find(ctx, filter, opts)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to admin list child conversations: %w", err)
	}
	var docs []convDoc
	if err := cur.All(ctx, &docs); err != nil {
		return nil, nil, fmt.Errorf("failed to decode child conversations: %w", err)
	}
	hasMore := len(docs) > limit
	if hasMore {
		docs = docs[:limit]
	}
	summaries := make([]registrystore.ConversationSummary, len(docs))
	for i, d := range docs {
		summary, err := s.conversationSummaryFromDoc(ctx, d, model.AccessLevelOwner)
		if err != nil {
			return nil, nil, err
		}
		summaries[i] = summary
	}
	var nextCursor *string
	if hasMore && len(summaries) > 0 {
		c := string(summaries[len(summaries)-1].ID)
		nextCursor = &c
	}
	return summaries, nextCursor, nil
}

func (s *MongoStore) AdminGetConversation(ctx context.Context, conversationID string) (*registrystore.ConversationDetail, error) {
	var doc convDoc
	err := s.conversations().FindOne(ctx, bson.M{"_id": string(conversationID)}).Decode(&doc)
	if err != nil {
		return nil, &registrystore.NotFoundError{Resource: "conversation", ID: string(conversationID)}
	}
	summary, err := s.conversationSummaryFromDoc(ctx, doc, model.AccessLevelOwner)
	if err != nil {
		return nil, err
	}
	return &registrystore.ConversationDetail{ConversationSummary: summary}, nil
}

func (s *MongoStore) AdminSetConversationArchived(ctx context.Context, conversationID string, archived bool) error {
	var doc convDoc
	err := s.conversations().FindOne(ctx, bson.M{"_id": string(conversationID)}).Decode(&doc)
	if err != nil {
		return &registrystore.NotFoundError{Resource: "conversation", ID: string(conversationID)}
	}
	if archived {
		now := time.Now()
		s.groups().UpdateByID(ctx, doc.ConversationGroupID, bson.M{"$set": bson.M{"archived_at": now}, "$inc": bson.M{"patch_revision": 1}})
		s.conversations().UpdateMany(ctx,
			bson.M{"conversation_group_id": doc.ConversationGroupID, "archived_at": bson.M{"$exists": false}},
			bson.M{"$set": bson.M{"archived_at": now}, "$inc": bson.M{"patch_revision": 1}},
		)
		return nil
	}
	if doc.ArchivedAt == nil {
		return &registrystore.ConflictError{Message: "conversation is not archived"}
	}
	s.groups().UpdateByID(ctx, doc.ConversationGroupID, bson.M{"$unset": bson.M{"archived_at": ""}, "$inc": bson.M{"patch_revision": 1}})
	s.conversations().UpdateMany(ctx,
		bson.M{"conversation_group_id": doc.ConversationGroupID},
		bson.M{"$unset": bson.M{"archived_at": ""}, "$inc": bson.M{"patch_revision": 1}},
	)
	return nil
}

func (s *MongoStore) AdminGetEntries(ctx context.Context, conversationID string, query registrystore.AdminMessageQuery) (*registrystore.PagedEntries, error) {
	var conv convDoc
	err := s.conversations().FindOne(ctx, bson.M{"_id": string(conversationID)}).Decode(&conv)
	if err != nil {
		return nil, &registrystore.NotFoundError{Resource: "conversation", ID: string(conversationID)}
	}

	limit := query.Limit
	if limit <= 0 {
		limit = 50
	}

	if query.AllForks && query.Channel != nil && *query.Channel == model.ChannelHistory {
		docs, afterCursor, beforeCursor, err := s.boundedGroupHistoryDocs(ctx, conv.ConversationGroupID, query.FromSeq, query.UpToEntryID, query.AfterCursor, query.BeforeCursor, query.Tail, limit, query.CreatedAtFilter)
		if err != nil {
			return nil, err
		}
		entries, err := s.entryDocsToModelsWithContent(docs)
		if err != nil {
			return nil, err
		}
		return &registrystore.PagedEntries{Data: entries, AfterCursor: afterCursor, BeforeCursor: beforeCursor}, nil
	}

	if query.AllForks && query.Channel != nil && *query.Channel == model.ChannelContext {
		epochFilter := query.EpochFilter
		if epochFilter == nil {
			epochFilter = &registrystore.MemoryEpochFilter{Mode: registrystore.MemoryEpochModeAll}
		}
		docs, afterCursor, beforeCursor, err := s.boundedGroupContextDocs(ctx, conv.ConversationGroupID, nil, epochFilter, query.FromSeq, query.UpToEntryID, query.AfterCursor, query.BeforeCursor, query.Tail, limit, query.CreatedAtFilter)
		if err != nil {
			return nil, err
		}
		entries, err := s.entryDocsToModelsWithContent(docs)
		if err != nil {
			return nil, err
		}
		return &registrystore.PagedEntries{Data: entries, AfterCursor: afterCursor, BeforeCursor: beforeCursor}, nil
	}

	if query.AllForks && query.Channel != nil && *query.Channel == model.ChannelJournal {
		docs, afterCursor, beforeCursor, err := s.boundedGroupChannelDocs(ctx, conv.ConversationGroupID, model.ChannelJournal, nil, query.FromSeq, query.UpToEntryID, query.AfterCursor, query.BeforeCursor, query.Tail, limit, query.CreatedAtFilter)
		if err != nil {
			return nil, err
		}
		entries, err := s.entryDocsToModelsWithContent(docs)
		if err != nil {
			return nil, err
		}
		return &registrystore.PagedEntries{Data: entries, AfterCursor: afterCursor, BeforeCursor: beforeCursor}, nil
	}

	if query.AllForks && query.Channel == nil {
		docs, afterCursor, beforeCursor, err := s.boundedGroupAllChannelDocs(ctx, conv.ConversationGroupID, nil, false, query.EpochFilter, query.FromSeq, query.UpToEntryID, query.AfterCursor, query.BeforeCursor, query.Tail, limit, query.CreatedAtFilter)
		if err != nil {
			return nil, err
		}
		entries, err := s.entryDocsToModelsWithContent(docs)
		if err != nil {
			return nil, err
		}
		return &registrystore.PagedEntries{Data: entries, AfterCursor: afterCursor, BeforeCursor: beforeCursor}, nil
	}

	if !query.AllForks && query.Channel != nil && *query.Channel == model.ChannelHistory {
		ancestry, err := s.buildAncestryStack(ctx, conv)
		if err != nil {
			return nil, err
		}
		docs, afterCursor, beforeCursor, err := s.boundedVisibleHistoryDocs(ctx, conv, ancestry, query.FromSeq, query.UpToEntryID, query.AfterCursor, query.BeforeCursor, query.Tail, limit, query.CreatedAtFilter)
		if err != nil {
			return nil, err
		}
		entries, err := s.entryDocsToModelsWithContent(docs)
		if err != nil {
			return nil, err
		}
		return &registrystore.PagedEntries{Data: entries, AfterCursor: afterCursor, BeforeCursor: beforeCursor}, nil
	}

	if !query.AllForks && query.Channel != nil && *query.Channel == model.ChannelContext {
		ancestry, err := s.buildAncestryStack(ctx, conv)
		if err != nil {
			return nil, err
		}
		epochFilter := query.EpochFilter
		if epochFilter == nil {
			epochFilter = &registrystore.MemoryEpochFilter{Mode: registrystore.MemoryEpochModeAll}
		}
		docs, afterCursor, beforeCursor, err := s.boundedVisibleContextDocs(ctx, conv, ancestry, nil, epochFilter, query.FromSeq, query.UpToEntryID, query.AfterCursor, query.BeforeCursor, query.Tail, limit, query.CreatedAtFilter)
		if err != nil {
			return nil, err
		}
		entries, err := s.entryDocsToModelsWithContent(docs)
		if err != nil {
			return nil, err
		}
		return &registrystore.PagedEntries{Data: entries, AfterCursor: afterCursor, BeforeCursor: beforeCursor}, nil
	}

	if !query.AllForks && query.Channel != nil && *query.Channel == model.ChannelJournal {
		ancestry, err := s.buildAncestryStack(ctx, conv)
		if err != nil {
			return nil, err
		}
		docs, afterCursor, beforeCursor, err := s.boundedVisibleChannelDocs(ctx, conv, ancestry, model.ChannelJournal, nil, query.FromSeq, query.UpToEntryID, query.AfterCursor, query.BeforeCursor, query.Tail, limit, query.CreatedAtFilter)
		if err != nil {
			return nil, err
		}
		entries, err := s.entryDocsToModelsWithContent(docs)
		if err != nil {
			return nil, err
		}
		return &registrystore.PagedEntries{Data: entries, AfterCursor: afterCursor, BeforeCursor: beforeCursor}, nil
	}

	if !query.AllForks && query.Channel == nil {
		ancestry, err := s.buildAncestryStack(ctx, conv)
		if err != nil {
			return nil, err
		}
		docs, afterCursor, beforeCursor, err := s.boundedVisibleAllChannelDocs(ctx, conv, ancestry, nil, false, query.EpochFilter, query.FromSeq, query.UpToEntryID, query.AfterCursor, query.BeforeCursor, query.Tail, limit, query.CreatedAtFilter)
		if err != nil {
			return nil, err
		}
		entries, err := s.entryDocsToModelsWithContent(docs)
		if err != nil {
			return nil, err
		}
		return &registrystore.PagedEntries{Data: entries, AfterCursor: afterCursor, BeforeCursor: beforeCursor}, nil
	}

	var filtered []entryDoc
	var visible []entryDoc
	if query.AllForks {
		docs, err := s.loadEntriesForGroup(ctx, conv.ConversationGroupID)
		if err != nil {
			return nil, err
		}
		filtered = docs
		visible = docs
	} else {
		visible, err = s.loadVisibleEntriesForConversation(ctx, conv)
		if err != nil {
			return nil, err
		}
		filtered = visible
	}
	if query.Channel != nil {
		ch := strings.ToLower(string(*query.Channel))
		tmp := make([]entryDoc, 0, len(filtered))
		for _, entry := range filtered {
			if strings.ToLower(entry.Channel) == ch {
				tmp = append(tmp, entry)
			}
		}
		filtered = tmp
	}
	if query.EpochFilter != nil {
		filtered = filterEntryDocsByEpoch(filtered, query.EpochFilter)
	}
	filtered, err = trimEntryDocsToVisiblePrefix(filtered, visible, query.UpToEntryID)
	if err != nil {
		return nil, err
	}
	if query.FromSeq != nil {
		filtered = filterEntryDocsByFromSeq(filtered, *query.FromSeq)
	}
	if query.CreatedAtFilter != nil {
		filtered = filterEntryDocsByCreatedAt(filtered, query.CreatedAtFilter)
	}

	page, afterCursor, beforeCursor, pErr := paginateEntryDocsBi(filtered, query.AfterCursor, query.BeforeCursor, query.Tail, limit)
	if pErr != nil {
		return nil, &registrystore.BadRequestError{Message: pErr.Error()}
	}
	entries, err := s.entryDocsToModelsWithContent(page)
	if err != nil {
		return nil, err
	}
	return &registrystore.PagedEntries{Data: entries, AfterCursor: afterCursor, BeforeCursor: beforeCursor}, nil
}

func (s *MongoStore) AdminListMemberships(ctx context.Context, conversationID string, afterCursor *string, limit int) ([]model.ConversationMembership, *string, error) {
	var conv convDoc
	err := s.conversations().FindOne(ctx, bson.M{"_id": string(conversationID)}).Decode(&conv)
	if err != nil {
		return nil, nil, &registrystore.NotFoundError{Resource: "conversation", ID: string(conversationID)}
	}

	filter := bson.M{"conversation_group_id": conv.ConversationGroupID}
	if afterCursor != nil {
		var cursorDoc memberDoc
		err := s.memberships().FindOne(ctx, bson.M{
			"conversation_group_id": conv.ConversationGroupID,
			"user_id":               *afterCursor,
		}).Decode(&cursorDoc)
		if err == nil {
			filter["created_at"] = bson.M{"$gt": cursorDoc.CreatedAt}
		}
	}

	opts := options.Find().SetSort(bson.D{{Key: "created_at", Value: 1}}).SetLimit(int64(limit + 1))
	cur, err := s.memberships().Find(ctx, filter, opts)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to admin list memberships: %w", err)
	}
	var docs []memberDoc
	if err := cur.All(ctx, &docs); err != nil {
		return nil, nil, fmt.Errorf("failed to decode memberships: %w", err)
	}

	hasMore := len(docs) > limit
	if hasMore {
		docs = docs[:limit]
	}

	result := make([]model.ConversationMembership, len(docs))
	for i, d := range docs {
		result[i] = model.ConversationMembership{
			ConversationGroupID: strToUUID(d.ConversationGroupID),
			UserID:              d.UserID,
			AccessLevel:         d.AccessLevel,
			CreatedAt:           d.CreatedAt,
		}
	}

	var nextCursor *string
	if hasMore && len(result) > 0 {
		c := result[len(result)-1].UserID
		nextCursor = &c
	}
	return result, nextCursor, nil
}

func (s *MongoStore) AdminListForks(ctx context.Context, conversationID string) (*registrystore.ConversationForkNavigation, error) {
	var conv convDoc
	err := s.conversations().FindOne(ctx, bson.M{"_id": string(conversationID)}).Decode(&conv)
	if err != nil {
		return nil, &registrystore.NotFoundError{Resource: "conversation", ID: string(conversationID)}
	}
	return s.listForks(ctx, conv.OwnerUserID, conversationID, registrystore.ForkNavigationVisibility{IncludeAllJournals: true})
}

func (s *MongoStore) AdminSearchEntries(ctx context.Context, query registrystore.AdminSearchQuery) (*registrystore.SearchResults, error) {
	filter := bson.M{
		"$text": bson.M{"$search": query.Query},
	}
	needsConversationLookup := query.UserID != nil || !query.IncludeArchived
	if needsConversationLookup {
		convFilter := bson.M{}
		if query.UserID != nil {
			convFilter["owner_user_id"] = *query.UserID
		}
		if !query.IncludeArchived {
			convFilter["archived_at"] = bson.M{"$exists": false}
		}

		cur, err := s.conversations().Find(ctx, convFilter)
		if err != nil {
			return nil, fmt.Errorf("admin search failed: %w", err)
		}
		var convDocs []convDoc
		if err := cur.All(ctx, &convDocs); err != nil {
			return nil, fmt.Errorf("failed to decode conversations: %w", err)
		}
		convIDs := make([]string, len(convDocs))
		for i, c := range convDocs {
			convIDs[i] = c.ID
		}
		if len(convIDs) == 0 {
			return &registrystore.SearchResults{Data: []registrystore.SearchResult{}}, nil
		}
		filter["conversation_id"] = bson.M{"$in": convIDs}
	}

	opts := options.Find().
		SetProjection(bson.M{"score": bson.M{"$meta": "textScore"}}).
		SetSort(bson.D{
			{Key: "score", Value: bson.M{"$meta": "textScore"}},
			{Key: "_id", Value: 1},
		})
	cur, err := s.entries().Find(ctx, filter, opts)
	if err != nil {
		return nil, fmt.Errorf("admin search failed: %w", err)
	}
	var docs []entrySearchDoc
	if err := cur.All(ctx, &docs); err != nil {
		return nil, fmt.Errorf("failed to decode search results: %w", err)
	}

	results := make([]registrystore.SearchResult, len(docs))
	for i, d := range docs {
		results[i] = registrystore.SearchResult{
			EntryID:        strToUUID(d.ID),
			ConversationID: string(d.ConversationID),
			Score:          d.TextScore,
			Kind:           "mongo",
		}
		results[i].ConversationTitle = s.lookupConversationTitle(ctx, d.ConversationID)
		if d.IndexedContent != nil && *d.IndexedContent != "" {
			h := extractHighlight(*d.IndexedContent)
			results[i].Highlights = &h
		}
		if query.IncludeEntry {
			e, err := s.entryDocToModelWithContent(d.asEntryDoc())
			if err != nil {
				return nil, err
			}
			results[i].Entry = &e
		}
	}
	page, cursor, err := paginateMongoSearchResultsByEntryCursor(results, query.AfterCursor, query.Limit)
	if err != nil {
		return nil, err
	}
	return &registrystore.SearchResults{Data: page, AfterCursor: cursor}, nil
}

func (s *MongoStore) AdminListAttachments(ctx context.Context, query registrystore.AdminAttachmentQuery) ([]registrystore.AdminAttachment, *string, error) {
	limit := query.Limit
	if limit <= 0 {
		limit = 50
	}

	filter := bson.M{}
	if query.UserID != nil {
		filter["user_id"] = *query.UserID
	}
	if query.EntryID != nil {
		entryID := uuidToStr(*query.EntryID)
		filter["entry_id"] = entryID
	}

	switch strings.ToLower(strings.TrimSpace(query.Status)) {
	case "", "all":
	case "linked":
		filter["entry_id"] = bson.M{"$exists": true, "$ne": nil}
	case "unlinked":
		filter["entry_id"] = bson.M{"$exists": false}
	case "expired":
		filter["expires_at"] = bson.M{"$exists": true, "$lt": time.Now()}
	default:
		return nil, nil, &registrystore.ValidationError{Field: "status", Message: "invalid status"}
	}

	if query.AfterCursor != nil {
		var cursor attachmentDoc
		if err := s.attachments().FindOne(ctx, bson.M{"_id": *query.AfterCursor}).Decode(&cursor); err == nil {
			filter["created_at"] = bson.M{"$gt": cursor.CreatedAt}
		}
	}

	opts := options.Find().SetSort(bson.D{{Key: "created_at", Value: 1}, {Key: "_id", Value: 1}}).SetLimit(int64(limit + 1))
	cur, err := s.attachments().Find(ctx, filter, opts)
	if err != nil {
		return nil, nil, fmt.Errorf("admin list attachments failed: %w", err)
	}
	var docs []attachmentDoc
	if err := cur.All(ctx, &docs); err != nil {
		return nil, nil, fmt.Errorf("failed to decode attachments: %w", err)
	}

	hasMore := len(docs) > limit
	if hasMore {
		docs = docs[:limit]
	}

	results := make([]registrystore.AdminAttachment, len(docs))
	for i, d := range docs {
		refCount := int64(0)
		if d.StorageKey != nil {
			refCount, _ = s.attachments().CountDocuments(ctx, bson.M{
				"storage_key": d.StorageKey,
				"archived_at": bson.M{"$exists": false},
			})
		}
		results[i] = registrystore.AdminAttachment{
			Attachment: s.attachmentDocToModel(d),
			RefCount:   refCount,
		}
	}

	var nextCursor *string
	if hasMore && len(docs) > 0 {
		c := docs[len(docs)-1].ID
		nextCursor = &c
	}
	return results, nextCursor, nil
}

func (s *MongoStore) AdminGetAttachment(ctx context.Context, attachmentID uuid.UUID) (*registrystore.AdminAttachment, error) {
	var doc attachmentDoc
	if err := s.attachments().FindOne(ctx, bson.M{"_id": uuidToStr(attachmentID)}).Decode(&doc); err != nil {
		return nil, &registrystore.NotFoundError{Resource: "attachment", ID: attachmentID.String()}
	}

	refCount := int64(0)
	if doc.StorageKey != nil {
		refCount, _ = s.attachments().CountDocuments(ctx, bson.M{
			"storage_key": doc.StorageKey,
			"archived_at": bson.M{"$exists": false},
		})
	}

	return &registrystore.AdminAttachment{
		Attachment: s.attachmentDocToModel(doc),
		RefCount:   refCount,
	}, nil
}

func (s *MongoStore) AdminDeleteAttachment(ctx context.Context, attachmentID uuid.UUID) error {
	var deleted attachmentDoc
	err := s.attachments().FindOneAndDelete(ctx, bson.M{"_id": uuidToStr(attachmentID)}).Decode(&deleted)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return &registrystore.NotFoundError{Resource: "attachment", ID: attachmentID.String()}
	}
	if err != nil {
		return fmt.Errorf("admin delete attachment failed: %w", err)
	}
	if deleted.StorageKey != nil {
		return s.QueueAttachmentBlobDelete(ctx, *deleted.StorageKey)
	}
	return nil
}

// --- Attachments ---

func (s *MongoStore) CreateAttachment(ctx context.Context, userID string, conversationID string, attachment model.Attachment) (*model.Attachment, error) {
	if conversationID != "" {
		if _, _, err := s.getGroupAccess(ctx, userID, conversationID, model.AccessLevelWriter); err != nil {
			return nil, err
		}
	}

	attachment.ID = uuid.New()
	attachment.UserID = userID
	// The attempt ID is store-controlled; callers cannot supply one. The document
	// below does not set it, so the returned model must not claim one either.
	attachment.AttemptID = nil
	if strings.TrimSpace(attachment.Status) == "" {
		attachment.Status = "ready"
	}
	if attachment.StorageKey != nil {
		if err := s.RegisterAttachmentBlobReference(ctx, *attachment.StorageKey); err != nil {
			return nil, err
		}
	}

	doc := attachmentDoc{
		ID:          uuidToStr(attachment.ID),
		StorageKey:  attachment.StorageKey,
		Filename:    attachment.Filename,
		ContentType: attachment.ContentType,
		Size:        attachment.Size,
		SHA256:      attachment.SHA256,
		UserID:      attachment.UserID,
		Status:      attachment.Status,
		SourceURL:   attachment.SourceURL,
		ExpiresAt:   attachment.ExpiresAt,
		CreatedAt:   time.Now(),
	}
	if attachment.EntryID != nil {
		s := uuidToStr(*attachment.EntryID)
		doc.EntryID = &s
	}

	if _, err := s.attachments().InsertOne(ctx, doc); err != nil {
		return nil, fmt.Errorf("create attachment failed: %w", err)
	}
	attachment.CreatedAt = doc.CreatedAt
	return &attachment, nil
}

func (s *MongoStore) existingAttachmentResult(doc attachmentDoc, userID string) (*registrystore.CreateAttachmentResult, error) {
	if doc.UserID != userID {
		// Another user's row is indistinguishable from a missing one.
		return nil, &registrystore.NotFoundError{Resource: "attachment", ID: doc.ID}
	}
	attachment := s.attachmentDocToModel(doc)
	return &registrystore.CreateAttachmentResult{Attachment: &attachment, Created: false}, nil
}

// CreateAttachmentWithID is lookup-first. InWriteTx is always a session
// transaction whose callback may replay on a TransientTransactionError. Two
// concurrent creators therefore resolve like this: both see no row, the loser's
// InsertOne hits a WriteConflict against the winner, WithTransaction replays the
// callback, and the replay's lookup finds the committed row and reports
// Created=false. Nothing in this method has a side effect outside the database,
// so replaying it is safe. A duplicate-key error is not handled by falling back
// to a read because it would already have aborted the transaction.
func (s *MongoStore) CreateAttachmentWithID(ctx context.Context, userID string, attachmentID uuid.UUID, attachment model.Attachment) (*registrystore.CreateAttachmentResult, error) {
	if err := registrystore.ValidatePendingAttachment(attachmentID, attachment); err != nil {
		return nil, err
	}
	id := uuidToStr(attachmentID)
	var existing attachmentDoc
	err := s.attachments().FindOne(ctx, bson.M{"_id": id}).Decode(&existing)
	if err == nil {
		return s.existingAttachmentResult(existing, userID)
	}
	if !errors.Is(err, mongo.ErrNoDocuments) {
		return nil, fmt.Errorf("lookup attachment failed: %w", err)
	}
	if s.afterAttachmentCreateLookup != nil {
		if err := s.afterAttachmentCreateLookup(); err != nil {
			return nil, err
		}
	}

	attemptID := uuid.New()
	attemptStr := uuidToStr(attemptID)
	attachment.ID = attachmentID
	attachment.UserID = userID
	attachment.AttemptID = &attemptID
	// BSON dates keep milliseconds. Truncate once so the returned value is the
	// stored value.
	if attachment.ExpiresAt != nil {
		expiresAt := attachment.ExpiresAt.UTC().Truncate(time.Millisecond)
		attachment.ExpiresAt = &expiresAt
	}
	doc := attachmentDoc{
		ID:          id,
		Filename:    attachment.Filename,
		ContentType: attachment.ContentType,
		UserID:      userID,
		Status:      attachment.Status,
		SourceURL:   attachment.SourceURL,
		AttemptID:   &attemptStr,
		ExpiresAt:   attachment.ExpiresAt,
		CreatedAt:   time.Now().UTC().Truncate(time.Millisecond),
	}
	if _, err := s.attachments().InsertOne(ctx, doc); err != nil {
		return nil, fmt.Errorf("create attachment failed: %w", err)
	}
	attachment.CreatedAt = doc.CreatedAt
	return &registrystore.CreateAttachmentResult{Attachment: &attachment, Created: true}, nil
}

func mongoPendingAttachmentFilter(userID string, attachmentID uuid.UUID, attemptID uuid.UUID) bson.M {
	return bson.M{
		"_id":         uuidToStr(attachmentID),
		"user_id":     userID,
		"attempt_id":  uuidToStr(attemptID),
		"archived_at": bson.M{"$exists": false},
		"status":      bson.M{"$in": bson.A{registrystore.AttachmentStatusUploading, registrystore.AttachmentStatusDownloading}},
	}
}

func (s *MongoStore) FinalizeAttachment(ctx context.Context, userID string, attachmentID uuid.UUID, attemptID uuid.UUID, finalize registrystore.AttachmentFinalize) (*model.Attachment, error) {
	if err := registrystore.ValidateAttachmentFinalize(finalize); err != nil {
		return nil, err
	}
	set := bson.M{
		"status":      registrystore.AttachmentStatusReady,
		"storage_key": finalize.StorageKey,
		"size":        finalize.Size,
		"sha256":      finalize.SHA256,
	}
	if finalize.ContentType != nil {
		set["content_type"] = *finalize.ContentType
	}
	if finalize.ExpiresAt != nil {
		set["expires_at"] = finalize.ExpiresAt.UTC().Truncate(time.Millisecond)
	}
	// One conditional FindOneAndUpdate: the attempt fence and the pending-status
	// check are evaluated atomically with the write.
	var updated attachmentDoc
	err := s.attachments().FindOneAndUpdate(ctx,
		mongoPendingAttachmentFilter(userID, attachmentID, attemptID),
		bson.M{"$set": set},
		options.FindOneAndUpdate().SetReturnDocument(options.After),
	).Decode(&updated)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return nil, &registrystore.NotFoundError{Resource: "attachment", ID: attachmentID.String()}
	}
	if err != nil {
		return nil, fmt.Errorf("finalize attachment failed: %w", err)
	}
	// Register after the fence matched so a rejected finalize leaves no guard
	// behind. An error here aborts the surrounding transaction.
	if err := s.RegisterAttachmentBlobReference(ctx, finalize.StorageKey); err != nil {
		return nil, err
	}
	attachment := s.attachmentDocToModel(updated)
	return &attachment, nil
}

func (s *MongoStore) MarkAttachmentFailed(ctx context.Context, userID string, attachmentID uuid.UUID, attemptID uuid.UUID) (bool, error) {
	result, err := s.attachments().UpdateOne(ctx,
		mongoPendingAttachmentFilter(userID, attachmentID, attemptID),
		bson.M{"$set": bson.M{"status": registrystore.AttachmentStatusFailed}})
	if err != nil {
		return false, fmt.Errorf("mark attachment failed: %w", err)
	}
	return result.MatchedCount > 0, nil
}

func (s *MongoStore) DeleteExpiredAttachment(ctx context.Context, attachmentID uuid.UUID, attemptID *uuid.UUID) (bool, error) {
	// An equality filter on null matches both a missing field and an explicit
	// null, so a legacy document without attempt_id matches a nil attemptID and
	// never matches a non-nil one.
	var attempt any
	if attemptID != nil {
		attempt = uuidToStr(*attemptID)
	}
	var deleted attachmentDoc
	err := s.attachments().FindOneAndDelete(ctx, bson.M{
		"_id":        uuidToStr(attachmentID),
		"attempt_id": attempt,
		"entry_id":   nil,
		"expires_at": bson.M{"$lt": time.Now()},
	}).Decode(&deleted)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("delete expired attachment failed: %w", err)
	}
	if deleted.StorageKey != nil {
		if err := s.QueueAttachmentBlobDelete(ctx, *deleted.StorageKey); err != nil {
			return false, err
		}
	}
	return true, nil
}

func (s *MongoStore) CloneAttachment(ctx context.Context, userID string, sourceAttachmentID uuid.UUID) (*model.Attachment, error) {
	source, err := s.GetAttachment(ctx, userID, "", sourceAttachmentID)
	if err != nil {
		return nil, err
	}
	if source.StorageKey == nil {
		return nil, &registrystore.ConflictError{Message: "attachment content is not available"}
	}
	if s.afterAttachmentCloneRead != nil {
		if err := s.afterAttachmentCloneRead(); err != nil {
			return nil, err
		}
	}
	storageKey := *source.StorageKey
	if err := s.RegisterAttachmentBlobReference(ctx, storageKey); err != nil {
		return nil, err
	}
	// Mongo transaction snapshots can retain a source read from before cleanup.
	// Revalidate against committed state outside the session after acquiring the
	// guard; subsequent deletes must then contend on that guard.
	validationCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var current attachmentDoc
	if err := s.attachments().FindOne(validationCtx, bson.M{
		"_id":         uuidToStr(sourceAttachmentID),
		"storage_key": storageKey,
		"archived_at": bson.M{"$exists": false},
	}).Decode(&current); err != nil {
		return nil, &registrystore.NotFoundError{Resource: "attachment", ID: sourceAttachmentID.String()}
	}
	return s.CreateAttachment(ctx, userID, "", model.Attachment{
		StorageKey: source.StorageKey, Filename: source.Filename, ContentType: source.ContentType,
		Size: source.Size, SHA256: source.SHA256, Status: "ready", ExpiresAt: source.ExpiresAt,
	})
}

func (s *MongoStore) UpdateAttachment(ctx context.Context, userID string, attachmentID uuid.UUID, update registrystore.AttachmentUpdate) (*model.Attachment, error) {
	id := uuidToStr(attachmentID)
	var current attachmentDoc
	if err := s.attachments().FindOne(ctx, bson.M{"_id": id, "archived_at": bson.M{"$exists": false}}).Decode(&current); err != nil {
		return nil, &registrystore.NotFoundError{Resource: "attachment", ID: attachmentID.String()}
	}
	if current.UserID != userID {
		return nil, &registrystore.ForbiddenError{}
	}
	if update.StorageKey != nil {
		if err := s.RegisterAttachmentBlobReference(ctx, *update.StorageKey); err != nil {
			return nil, err
		}
	}

	set := bson.M{}
	if update.StorageKey != nil {
		set["storage_key"] = *update.StorageKey
	}
	if update.Filename != nil {
		set["filename"] = *update.Filename
	}
	if update.ContentType != nil {
		set["content_type"] = *update.ContentType
	}
	if update.Size != nil {
		set["size"] = *update.Size
	}
	if update.SHA256 != nil {
		set["sha256"] = *update.SHA256
	}
	if update.Status != nil {
		set["status"] = *update.Status
	}
	if update.SourceURL != nil {
		set["source_url"] = *update.SourceURL
	}
	if update.ExpiresAt != nil {
		set["expires_at"] = *update.ExpiresAt
	}
	if update.EntryID != nil {
		set["entry_id"] = uuidToStr(*update.EntryID)
	}

	if len(set) > 0 {
		if _, err := s.attachments().UpdateOne(ctx, bson.M{"_id": id}, bson.M{"$set": set}); err != nil {
			return nil, fmt.Errorf("update attachment failed: %w", err)
		}
	}

	var updated attachmentDoc
	if err := s.attachments().FindOne(ctx, bson.M{"_id": id, "archived_at": bson.M{"$exists": false}}).Decode(&updated); err != nil {
		return nil, &registrystore.NotFoundError{Resource: "attachment", ID: attachmentID.String()}
	}
	attachment := s.attachmentDocToModel(updated)
	return &attachment, nil
}

func (s *MongoStore) LinkAttachmentToEntry(ctx context.Context, userID string, attachmentID uuid.UUID, entryID uuid.UUID) (*model.Attachment, error) {
	id := uuidToStr(attachmentID)
	entry := uuidToStr(entryID)
	// The status check is part of the same UpdateOne filter, so a finalize that
	// commits between a read and this write cannot be missed.
	_, err := s.attachments().UpdateOne(ctx, bson.M{
		"_id": id, "user_id": userID, "archived_at": bson.M{"$exists": false},
		"status": registrystore.AttachmentStatusReady,
		"$or":    bson.A{bson.M{"entry_id": bson.M{"$exists": false}}, bson.M{"entry_id": nil}},
	}, bson.M{"$set": bson.M{"entry_id": entry}})
	if err != nil {
		return nil, fmt.Errorf("link attachment failed: %w", err)
	}
	var current attachmentDoc
	if err := s.attachments().FindOne(ctx, bson.M{"_id": id, "archived_at": bson.M{"$exists": false}}).Decode(&current); err != nil {
		return nil, &registrystore.NotFoundError{Resource: "attachment", ID: attachmentID.String()}
	}
	return registrystore.ResolveAttachmentLink(s.attachmentDocToModel(current), userID, entryID)
}

func (s *MongoStore) GetAttachment(ctx context.Context, userID string, conversationID string, attachmentID uuid.UUID) (*model.Attachment, error) {
	var doc attachmentDoc
	err := s.attachments().FindOne(ctx, bson.M{
		"_id":         uuidToStr(attachmentID),
		"archived_at": bson.M{"$exists": false},
	}).Decode(&doc)
	if err != nil {
		return nil, &registrystore.NotFoundError{Resource: "attachment", ID: attachmentID.String()}
	}

	if doc.EntryID == nil {
		if doc.UserID != userID {
			return nil, &registrystore.ForbiddenError{}
		}
		a := s.attachmentDocToModel(doc)
		return &a, nil
	}

	var entry entryDoc
	if err := s.entries().FindOne(ctx, bson.M{"_id": *doc.EntryID}).Decode(&entry); err != nil {
		// Entry was hard-deleted (conversation deletion). Fall back to ownership check.
		if doc.UserID == userID {
			a := s.attachmentDocToModel(doc)
			return &a, nil
		}
		return nil, &registrystore.NotFoundError{Resource: "attachment", ID: attachmentID.String()}
	}

	if conversationID != "" && entry.ConversationID != string(conversationID) {
		return nil, &registrystore.NotFoundError{Resource: "attachment", ID: attachmentID.String()}
	}

	if _, err := s.requireAccess(ctx, userID, entry.ConversationGroupID, model.AccessLevelReader); err != nil {
		return nil, err
	}

	a := s.attachmentDocToModel(doc)
	return &a, nil
}

func (s *MongoStore) DeleteAttachment(ctx context.Context, userID string, conversationID string, attachmentID uuid.UUID) error {
	attachment, err := s.GetAttachment(ctx, userID, conversationID, attachmentID)
	if err != nil {
		return err
	}
	if attachment.UserID != userID {
		return &registrystore.ForbiddenError{}
	}
	if attachment.EntryID != nil {
		return &registrystore.ConflictError{Message: "linked attachments cannot be deleted"}
	}

	var deleted attachmentDoc
	err = s.attachments().FindOneAndDelete(ctx, bson.M{
		"_id":     uuidToStr(attachmentID),
		"user_id": userID,
		"$or": []bson.M{
			{"entry_id": bson.M{"$exists": false}},
			{"entry_id": nil},
		},
	}).Decode(&deleted)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return &registrystore.NotFoundError{Resource: "attachment", ID: attachmentID.String()}
	}
	if err != nil {
		return fmt.Errorf("delete attachment failed: %w", err)
	}
	if deleted.StorageKey != nil {
		return s.QueueAttachmentBlobDelete(ctx, *deleted.StorageKey)
	}
	return nil
}

// --- Eviction ---

func mongoEvictionCandidates(filter registrystore.ConversationEvictionFilter) bson.M {
	query := bson.M{}
	switch filter.Archived {
	case registrystore.ConversationArchiveOnly:
		query["archived_at"] = bson.M{"$exists": true}
	case registrystore.ConversationArchiveExclude:
		query["archived_at"] = bson.M{"$exists": false}
	}
	if filter.AgeBasis == registrystore.ConversationAgeArchivedAt {
		query["archived_at"] = bson.M{"$exists": true, "$lt": filter.Cutoff}
	} else {
		// The candidate's own creation is part of its tree's activity.
		query["created_at"] = bson.M{"$lt": filter.Cutoff}
	}
	idQuery := bson.M{}
	if len(filter.GroupIDs) > 0 {
		ids := make([]string, len(filter.GroupIDs))
		for i, id := range filter.GroupIDs {
			ids[i] = uuidToStr(id)
		}
		idQuery["$in"] = ids
	}
	if filter.AfterGroupID != nil {
		idQuery["$gt"] = uuidToStr(*filter.AfterGroupID)
	}
	if len(idQuery) > 0 {
		query["_id"] = idQuery
	}
	return query
}

func (s *MongoStore) FindEvictableGroupIDs(ctx context.Context, filter registrystore.ConversationEvictionFilter, limit int) ([]uuid.UUID, error) {
	if filter.AgeBasis != registrystore.ConversationAgeLastActivity {
		return s.findEvictionCandidates(ctx, filter, false, limit)
	}
	var ids []uuid.UUID
	err := s.scanIdleEvictionCandidates(ctx, filter, limit, func(id uuid.UUID) { ids = append(ids, id) })
	return ids, err
}

func (s *MongoStore) CountEvictableGroups(ctx context.Context, filter registrystore.ConversationEvictionFilter) (int64, error) {
	if filter.AgeBasis != registrystore.ConversationAgeLastActivity {
		return s.groups().CountDocuments(ctx, mongoEvictionCandidates(filter))
	}
	var count int64
	err := s.scanIdleEvictionCandidates(ctx, filter, 0, func(uuid.UUID) { count++ })
	return count, err
}

func (s *MongoStore) findEvictionCandidates(ctx context.Context, filter registrystore.ConversationEvictionFilter, ordered bool, limit int) ([]uuid.UUID, error) {
	opts := options.Find().SetProjection(bson.M{"_id": 1})
	if ordered {
		opts.SetSort(bson.D{{Key: "_id", Value: 1}})
	}
	if limit > 0 {
		opts.SetLimit(int64(limit))
	}
	cur, err := s.groups().Find(ctx, mongoEvictionCandidates(filter), opts)
	if err != nil {
		return nil, err
	}
	var docs []groupDoc
	if err := cur.All(ctx, &docs); err != nil {
		return nil, err
	}
	ids := make([]uuid.UUID, len(docs))
	for i, doc := range docs {
		ids[i] = strToUUID(doc.ID)
	}
	return ids, nil
}

// Pages are read eagerly, so no cursor stays open across the tree reads.
func (s *MongoStore) scanIdleEvictionCandidates(ctx context.Context, filter registrystore.ConversationEvictionFilter, limit int, visit func(uuid.UUID)) error {
	return registrystore.ScanIdleEvictionCandidates(filter, limit,
		func(after *uuid.UUID, n int) ([]uuid.UUID, error) {
			page := filter
			page.AfterGroupID = after
			return s.findEvictionCandidates(ctx, page, true, n)
		},
		func(ids []uuid.UUID) ([]uuid.UUID, error) {
			roots := make([]string, len(ids))
			for i, id := range ids {
				roots[i] = uuidToStr(id)
			}
			active, err := s.activeEvictionRoots(ctx, roots, filter.Cutoff)
			if err != nil {
				return nil, err
			}
			idle := make([]uuid.UUID, 0, len(ids))
			for i, id := range ids {
				if !active[roots[i]] {
					idle = append(idle, id)
				}
			}
			return idle, nil
		},
		visit)
}

// activeEvictionRoots returns the roots whose started-child tree has a group,
// conversation, or entry created or updated at or after cutoff. The tree is the
// same one conversation deletion removes.
func (s *MongoStore) activeEvictionRoots(ctx context.Context, roots []string, cutoff time.Time) (map[string]bool, error) {
	owners := make(map[string]map[string]bool, len(roots))
	for _, root := range roots {
		owners[root] = map[string]bool{root: true}
	}
	for frontier := roots; len(frontier) > 0; {
		cur, err := s.conversations().Find(ctx, bson.M{"conversation_group_id": bson.M{"$in": frontier}}, options.Find().SetProjection(bson.M{"_id": 1, "conversation_group_id": 1}))
		if err != nil {
			return nil, err
		}
		var parents []convDoc
		if err := cur.All(ctx, &parents); err != nil {
			return nil, err
		}
		if len(parents) == 0 {
			break
		}
		parentGroups := make(map[string]string, len(parents))
		parentIDs := make([]string, 0, len(parents))
		for _, parent := range parents {
			parentGroups[string(parent.ID)] = parent.ConversationGroupID
			parentIDs = append(parentIDs, string(parent.ID))
		}
		cur, err = s.conversations().Find(ctx, bson.M{"started_by_conversation_id": bson.M{"$in": parentIDs}}, options.Find().SetProjection(bson.M{"conversation_group_id": 1, "started_by_conversation_id": 1}))
		if err != nil {
			return nil, err
		}
		var children []convDoc
		if err := cur.All(ctx, &children); err != nil {
			return nil, err
		}
		// A group gains roots when it is reachable from several candidates;
		// revisit it so its descendants inherit every root.
		grown := map[string]bool{}
		for _, child := range children {
			if child.StartedByConversationID == nil {
				continue
			}
			parentOwners := owners[parentGroups[*child.StartedByConversationID]]
			childOwners := owners[child.ConversationGroupID]
			if childOwners == nil {
				childOwners = map[string]bool{}
				owners[child.ConversationGroupID] = childOwners
			}
			for root := range parentOwners {
				if !childOwners[root] {
					childOwners[root] = true
					grown[child.ConversationGroupID] = true
				}
			}
		}
		frontier = frontier[:0:0]
		for group := range grown {
			frontier = append(frontier, group)
		}
	}

	groups := make([]string, 0, len(owners))
	for group := range owners {
		groups = append(groups, group)
	}
	activeGroups := map[string]bool{}
	collect := func(coll *mongo.Collection, pipeline mongo.Pipeline) error {
		cur, err := coll.Aggregate(ctx, pipeline)
		if err != nil {
			return err
		}
		var rows []struct {
			ID string `bson:"_id"`
		}
		if err := cur.All(ctx, &rows); err != nil {
			return err
		}
		for _, row := range rows {
			activeGroups[row.ID] = true
		}
		return nil
	}
	if err := collect(s.groups(), mongo.Pipeline{
		{{Key: "$match", Value: bson.M{"_id": bson.M{"$in": groups}, "created_at": bson.M{"$gte": cutoff}}}},
		{{Key: "$project", Value: bson.M{"_id": 1}}},
	}); err != nil {
		return nil, err
	}
	if err := collect(s.conversations(), mongo.Pipeline{
		{{Key: "$match", Value: bson.M{"conversation_group_id": bson.M{"$in": groups}, "$or": bson.A{
			bson.M{"created_at": bson.M{"$gte": cutoff}},
			bson.M{"updated_at": bson.M{"$gte": cutoff}},
		}}}},
		{{Key: "$group", Value: bson.M{"_id": "$conversation_group_id"}}},
	}); err != nil {
		return nil, err
	}
	if err := collect(s.entries(), mongo.Pipeline{
		{{Key: "$match", Value: bson.M{"conversation_group_id": bson.M{"$in": groups}, "created_at": bson.M{"$gte": cutoff}}}},
		{{Key: "$group", Value: bson.M{"_id": "$conversation_group_id"}}},
	}); err != nil {
		return nil, err
	}

	active := map[string]bool{}
	for group := range activeGroups {
		for root := range owners[group] {
			active[root] = true
		}
	}
	return active, nil
}

func (s *MongoStore) LoadDeletedConversationGroups(ctx context.Context, groupIDs []uuid.UUID) ([]registrystore.DeletedConversationGroup, error) {
	if len(groupIDs) == 0 {
		return nil, nil
	}

	groupIDs, err := registrystore.ExpandConversationGroupDeletion(groupIDs, func(frontier []uuid.UUID) ([]uuid.UUID, error) {
		ids := make([]string, len(frontier))
		for i, id := range frontier {
			ids[i] = uuidToStr(id)
		}
		cur, err := s.conversations().Find(ctx, bson.M{"conversation_group_id": bson.M{"$in": ids}}, options.Find().SetProjection(bson.M{"_id": 1}))
		if err != nil {
			return nil, err
		}
		var parents []convDoc
		if err := cur.All(ctx, &parents); err != nil {
			return nil, err
		}
		parentIDs := make([]string, 0, len(parents))
		for _, parent := range parents {
			parentIDs = append(parentIDs, string(parent.ID))
		}
		cur, err = s.conversations().Find(ctx, bson.M{"started_by_conversation_id": bson.M{"$in": parentIDs}}, options.Find().SetProjection(bson.M{"conversation_group_id": 1}))
		if err != nil {
			return nil, err
		}
		var children []convDoc
		if err := cur.All(ctx, &children); err != nil {
			return nil, err
		}
		result := make([]uuid.UUID, 0, len(children))
		for _, child := range children {
			result = append(result, strToUUID(child.ConversationGroupID))
		}
		return result, nil
	})
	if err != nil {
		return nil, err
	}

	strIDs := make([]string, len(groupIDs))
	for i, id := range groupIDs {
		strIDs[i] = uuidToStr(id)
	}

	convCur, err := s.conversations().Find(ctx, bson.M{
		"conversation_group_id": bson.M{"$in": strIDs},
	}, options.Find().SetSort(bson.D{{Key: "created_at", Value: 1}, {Key: "_id", Value: 1}}))
	if err != nil {
		return nil, err
	}
	var conversations []convDoc
	if err := convCur.All(ctx, &conversations); err != nil {
		return nil, err
	}

	memberCur, err := s.memberships().Find(ctx, bson.M{
		"conversation_group_id": bson.M{"$in": strIDs},
	}, options.Find().SetSort(bson.D{{Key: "created_at", Value: 1}, {Key: "user_id", Value: 1}}))
	if err != nil {
		return nil, err
	}
	var memberships []memberDoc
	if err := memberCur.All(ctx, &memberships); err != nil {
		return nil, err
	}

	groupMap := make(map[string]*registrystore.DeletedConversationGroup, len(strIDs))
	for _, groupID := range strIDs {
		groupMap[groupID] = &registrystore.DeletedConversationGroup{ConversationGroupID: strToUUID(groupID)}
	}
	for _, conversation := range conversations {
		groupMap[conversation.ConversationGroupID].ConversationIDs = append(groupMap[conversation.ConversationGroupID].ConversationIDs, string(conversation.ID))
	}
	for _, membership := range memberships {
		groupMap[membership.ConversationGroupID].MemberUserIDs = append(groupMap[membership.ConversationGroupID].MemberUserIDs, membership.UserID)
	}

	result := make([]registrystore.DeletedConversationGroup, 0, len(groupIDs))
	for _, groupID := range strIDs {
		if group, ok := groupMap[groupID]; ok {
			result = append(result, *group)
		}
	}
	return result, nil
}

func (s *MongoStore) HardDeleteConversationGroups(ctx context.Context, groupIDs []uuid.UUID) error {
	strIDs := make([]string, len(groupIDs))
	for i, id := range groupIDs {
		strIDs[i] = uuidToStr(id)
	}

	filter := bson.M{"conversation_group_id": bson.M{"$in": strIDs}}

	// Delete ancestry claims before conversations so an interrupted cleanup cannot
	// leave an evicted conversation ID permanently reserved.
	if _, err := s.entries().DeleteMany(ctx, filter); err != nil {
		return fmt.Errorf("delete conversation entries: %w", err)
	}
	if _, err := s.conversationAncestry().DeleteMany(ctx, filter); err != nil {
		return fmt.Errorf("delete conversation ancestry: %w", err)
	}
	if _, err := s.conversations().DeleteMany(ctx, filter); err != nil {
		return fmt.Errorf("delete conversations: %w", err)
	}
	if _, err := s.memberships().DeleteMany(ctx, filter); err != nil {
		return fmt.Errorf("delete conversation memberships: %w", err)
	}
	if _, err := s.transfers().DeleteMany(ctx, filter); err != nil {
		return fmt.Errorf("delete conversation ownership transfers: %w", err)
	}
	if _, err := s.groups().DeleteMany(ctx, bson.M{"_id": bson.M{"$in": strIDs}}); err != nil {
		return fmt.Errorf("delete conversation groups: %w", err)
	}
	return nil
}

func (s *MongoStore) CreateTask(ctx context.Context, taskType string, taskBody map[string]any) error {
	var taskName *string
	if rawName, ok := taskBody["taskName"]; ok {
		if name, ok := rawName.(string); ok {
			trimmed := strings.TrimSpace(name)
			if trimmed != "" {
				taskName = &trimmed
			}
		}
	}

	doc := bson.M{
		"_id":           uuidToStr(uuid.New()),
		"task_type":     taskType,
		"task_body":     taskBody,
		"created_at":    time.Now(),
		"retry_at":      time.Now(),
		"processing_at": nil,
		"retry_count":   0,
	}
	// Unnamed tasks must omit task_name entirely: the sparse unique index still
	// indexes explicit nulls, so a second null-named task would collide.
	if taskName != nil {
		doc["task_name"] = *taskName
		res, err := s.db.Collection("tasks").UpdateOne(
			ctx,
			bson.M{"task_name": *taskName},
			bson.M{"$setOnInsert": doc},
			options.UpdateOne().SetUpsert(true),
		)
		if err != nil {
			return err
		}
		if res.MatchedCount > 0 {
			return nil
		}
		return nil
	}
	_, err := s.db.Collection("tasks").InsertOne(ctx, doc)
	return err
}

func (s *MongoStore) ClaimReadyTasks(ctx context.Context, limit int) ([]model.Task, error) {
	var tasks []model.Task
	now := time.Now()
	staleClaimCutoff := now.Add(-registrystore.TaskClaimLease)

	for i := 0; i < limit; i++ {
		filter := bson.M{"$and": []bson.M{
			{"retry_at": bson.M{"$lte": now}},
			{"$or": []bson.M{
				{"processing_at": bson.M{"$exists": false}},
				{"processing_at": nil},
				{"processing_at": bson.M{"$lt": staleClaimCutoff}},
			}},
			{"$or": []bson.M{
				{"task_type": bson.M{"$ne": registrystore.AttachmentBlobDeleteTaskType}},
				{"task_body." + registrystore.AttachmentBlobDeleteStateField: bson.M{"$in": []any{
					registrystore.AttachmentBlobDeleteStateQueued,
					registrystore.AttachmentBlobDeleteStateClaimed,
					nil,
				}}},
			}},
		}}
		update := bson.M{
			"$set": bson.M{
				"processing_at": now,
				"retry_at":      now.Add(registrystore.TaskClaimLease),
			},
		}
		opts := options.FindOneAndUpdate().
			SetSort(bson.D{{Key: "retry_at", Value: 1}, {Key: "created_at", Value: 1}}).
			SetReturnDocument(options.After)

		var doc bson.M
		err := s.db.Collection("tasks").FindOneAndUpdate(ctx, filter, update, opts).Decode(&doc)
		if err != nil {
			if errors.Is(err, mongo.ErrNoDocuments) {
				break
			}
			return nil, fmt.Errorf("claim ready tasks: %w", err)
		}

		id, _ := doc["_id"].(string)
		taskType, _ := doc["task_type"].(string)
		if taskType == registrystore.AttachmentBlobDeleteTaskType {
			if _, err := s.db.Collection("tasks").UpdateByID(ctx, id, bson.M{
				"$set": bson.M{"task_body." + registrystore.AttachmentBlobDeleteStateField: registrystore.AttachmentBlobDeleteStateClaimed},
			}); err != nil {
				return nil, err
			}
		}
		task := model.Task{
			ID:       strToUUID(id),
			TaskType: taskType,
		}
		switch tb := doc["task_body"].(type) {
		case bson.M:
			task.TaskBody = map[string]any(tb)
		case bson.D:
			task.TaskBody = make(map[string]any, len(tb))
			for _, field := range tb {
				task.TaskBody[field.Key] = field.Value
			}
		case map[string]any:
			task.TaskBody = tb
		default:
			task.TaskBody = map[string]any{}
		}
		if taskType == registrystore.AttachmentBlobDeleteTaskType {
			task.TaskBody[registrystore.AttachmentBlobDeleteStateField] = registrystore.AttachmentBlobDeleteStateClaimed
		}
		switch rc := doc["retry_count"].(type) {
		case int32:
			task.RetryCount = int(rc)
		case int64:
			task.RetryCount = int(rc)
		case int:
			task.RetryCount = rc
		}
		tasks = append(tasks, task)
	}
	return tasks, nil
}

func (s *MongoStore) DeleteTask(ctx context.Context, taskID uuid.UUID) error {
	_, err := s.db.Collection("tasks").DeleteOne(ctx, bson.M{"_id": uuidToStr(taskID)})
	return err
}

func (s *MongoStore) entryVisibleInConversationAncestry(ctx context.Context, conv convDoc, entryID uuid.UUID) (bool, error) {
	var entry entryDoc
	err := s.entries().FindOne(ctx, bson.M{
		"_id":                   uuidToStr(entryID),
		"conversation_group_id": conv.ConversationGroupID,
	}).Decode(&entry)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	depth, err := s.visibleAncestryDepthForEntry(ctx, conv, entry)
	return depth != nil, err
}

func (s *MongoStore) FailTask(ctx context.Context, taskID uuid.UUID, errMsg string, retryDelay time.Duration) error {
	_, err := s.db.Collection("tasks").UpdateByID(ctx, uuidToStr(taskID), bson.M{
		"$inc": bson.M{"retry_count": 1},
		"$set": bson.M{
			"retry_at":      time.Now().Add(retryDelay),
			"last_error":    errMsg,
			"processing_at": nil,
		},
	})
	return err
}

func mongoAttachmentBlobTaskDoc(storageKey, state string) bson.M {
	taskName := registrystore.AttachmentBlobDeleteTaskName(storageKey)
	return bson.M{
		"_id":       uuidToStr(uuid.New()),
		"task_name": taskName,
		"task_type": registrystore.AttachmentBlobDeleteTaskType,
		"task_body": bson.M{
			"taskName": taskName,
			registrystore.AttachmentBlobDeleteStorageKeyField: storageKey,
			registrystore.AttachmentBlobDeleteStateField:      state,
		},
		"created_at":                 time.Now(),
		"retry_at":                   time.Date(9999, 12, 31, 23, 59, 59, 0, time.UTC),
		"processing_at":              nil,
		"retry_count":                0,
		"attachment_delete_revision": int64(1),
	}
}

func (s *MongoStore) RegisterAttachmentBlobReference(ctx context.Context, storageKey string) error {
	taskName := registrystore.AttachmentBlobDeleteTaskName(storageKey)
	doc := mongoAttachmentBlobTaskDoc(storageKey, registrystore.AttachmentBlobDeleteStateReferenced)
	result, err := s.db.Collection("tasks").UpdateOne(ctx, bson.M{
		"task_name": taskName,
		"$or": []bson.M{
			{"task_body." + registrystore.AttachmentBlobDeleteStateField: registrystore.AttachmentBlobDeleteStateQueued},
			{"task_body." + registrystore.AttachmentBlobDeleteStateField: registrystore.AttachmentBlobDeleteStateReferenced},
			{"task_body." + registrystore.AttachmentBlobDeleteStateField: bson.M{"$exists": false}},
		},
	}, bson.M{
		"$set": bson.M{
			"task_body":     doc["task_body"],
			"retry_at":      doc["retry_at"],
			"last_error":    nil,
			"processing_at": nil,
		},
		"$setOnInsert": bson.M{
			"_id":         doc["_id"],
			"task_name":   taskName,
			"task_type":   registrystore.AttachmentBlobDeleteTaskType,
			"created_at":  doc["created_at"],
			"retry_count": 0,
		},
	}, options.UpdateOne().SetUpsert(true))
	if mongo.IsDuplicateKeyError(err) {
		return registrystore.NewAttachmentBlobDeleteConflict()
	}
	if err != nil {
		return err
	}
	if result.MatchedCount == 0 && result.UpsertedCount == 0 {
		return registrystore.NewAttachmentBlobDeleteConflict()
	}
	return nil
}

func (s *MongoStore) QueueAttachmentBlobDelete(ctx context.Context, storageKey string) error {
	taskName := registrystore.AttachmentBlobDeleteTaskName(storageKey)
	doc := mongoAttachmentBlobTaskDoc(storageKey, registrystore.AttachmentBlobDeleteStateQueued)
	doc["retry_at"] = time.Now()
	// Every delete request must write the guard document, including while it is
	// claimed. That makes a concurrent prepare transaction conflict and retry
	// its reference count instead of retiring cleanup from a stale count.
	existing, err := s.db.Collection("tasks").UpdateOne(ctx, bson.M{"task_name": taskName}, bson.M{
		"$inc": bson.M{"attachment_delete_revision": 1},
	})
	if err != nil {
		return err
	}
	if existing.MatchedCount > 0 {
		_, err = s.db.Collection("tasks").UpdateOne(ctx, bson.M{
			"task_name": taskName,
			"task_body." + registrystore.AttachmentBlobDeleteStateField: registrystore.AttachmentBlobDeleteStateReferenced,
		}, bson.M{"$set": bson.M{
			"task_body":     doc["task_body"],
			"retry_at":      doc["retry_at"],
			"last_error":    nil,
			"processing_at": nil,
		}})
		return err
	}
	_, err = s.db.Collection("tasks").UpdateOne(ctx, bson.M{"task_name": taskName}, bson.M{
		"$setOnInsert": doc,
	}, options.UpdateOne().SetUpsert(true))
	return err
}

func (s *MongoStore) PrepareAttachmentBlobDelete(ctx context.Context, taskID uuid.UUID, storageKey string) (bool, error) {
	var task bson.M
	if err := s.db.Collection("tasks").FindOne(ctx, bson.M{
		"_id":       uuidToStr(taskID),
		"task_type": registrystore.AttachmentBlobDeleteTaskType,
	}).Decode(&task); err != nil {
		if errors.Is(err, mongo.ErrNoDocuments) {
			return false, &registrystore.NotFoundError{Resource: "task", ID: taskID.String()}
		}
		return false, err
	}
	body := map[string]any{}
	switch raw := task["task_body"].(type) {
	case bson.M:
		body = map[string]any(raw)
	case bson.D:
		for _, field := range raw {
			body[field.Key] = field.Value
		}
	case map[string]any:
		body = raw
	}
	if registrystore.AttachmentBlobDeleteTaskState(body) != registrystore.AttachmentBlobDeleteStateClaimed ||
		body[registrystore.AttachmentBlobDeleteStorageKeyField] != storageKey {
		return false, fmt.Errorf("attachment blob delete task is not claimed for its storage key")
	}
	count, err := s.attachments().CountDocuments(ctx, bson.M{
		"storage_key": storageKey,
		"archived_at": bson.M{"$exists": false},
	})
	if err != nil || count == 0 {
		return false, err
	}
	if s.afterAttachmentDeleteCount != nil {
		if err := s.afterAttachmentDeleteCount(); err != nil {
			return false, err
		}
	}
	if _, err := s.db.Collection("tasks").UpdateOne(ctx, bson.M{"_id": uuidToStr(taskID)}, bson.M{"$set": bson.M{
		"task_body." + registrystore.AttachmentBlobDeleteStateField: registrystore.AttachmentBlobDeleteStateReferenced,
		"retry_at":      time.Date(9999, 12, 31, 23, 59, 59, 0, time.UTC),
		"last_error":    nil,
		"processing_at": nil,
	}}); err != nil {
		return false, err
	}
	return true, nil
}

func (s *MongoStore) CompleteAttachmentBlobDelete(ctx context.Context, taskID uuid.UUID) error {
	result, err := s.db.Collection("tasks").DeleteOne(ctx, bson.M{
		"_id":       uuidToStr(taskID),
		"task_type": registrystore.AttachmentBlobDeleteTaskType,
	})
	if err != nil {
		return err
	}
	if result.DeletedCount == 0 {
		return &registrystore.NotFoundError{Resource: "task", ID: taskID.String()}
	}
	return nil
}

func (s *MongoStore) AdminGetAttachmentByStorageKey(ctx context.Context, storageKey string) (*registrystore.AdminAttachment, error) {
	var doc attachmentDoc
	if err := s.attachments().FindOne(ctx, bson.M{
		"storage_key": storageKey,
		"archived_at": bson.M{"$exists": false},
	}).Decode(&doc); err != nil {
		return nil, &registrystore.NotFoundError{Resource: "attachment", ID: storageKey}
	}

	refCount, _ := s.attachments().CountDocuments(ctx, bson.M{
		"storage_key": storageKey,
		"archived_at": bson.M{"$exists": false},
	})

	return &registrystore.AdminAttachment{
		Attachment: s.attachmentDocToModel(doc),
		RefCount:   refCount,
	}, nil
}

type forkAncestorDoc struct {
	ConversationID string
	StopAtEntryID  *string
}

func (s *MongoStore) buildAncestryStack(ctx context.Context, target convDoc) ([]forkAncestorDoc, error) {
	var ancestry conversationAncestryDoc
	if err := s.conversationAncestry().FindOne(ctx, bson.M{"_id": target.ID, "conversation_group_id": target.ConversationGroupID}).Decode(&ancestry); err != nil {
		return nil, fmt.Errorf("failed to load fork ancestry: %w", err)
	}
	rows := append([]ancestryAncestorDoc(nil), ancestry.Ancestors...)
	sort.Slice(rows, func(i, j int) bool {
		return rows[i].Depth > rows[j].Depth
	})

	stack := make([]forkAncestorDoc, 0, len(rows))
	for _, row := range rows {
		stack = append(stack, forkAncestorDoc{
			ConversationID: row.ConversationID,
			StopAtEntryID:  row.BeforeEntryID,
		})
	}
	return stack, nil
}

func normalizeEpochFilter(filter *registrystore.MemoryEpochFilter) registrystore.MemoryEpochFilter {
	if filter == nil || filter.Mode == "" {
		return registrystore.MemoryEpochFilter{Mode: registrystore.MemoryEpochModeLatest}
	}
	return *filter
}

func filterEntriesForAllForksDocs(entries []entryDoc, channel model.Channel, clientID *string, agentID *string, epochFilter *registrystore.MemoryEpochFilter) []entryDoc {
	if channel == "" {
		return filterEntryDocsForAllChannels(entries, clientID)
	}

	filtered := make([]entryDoc, 0, len(entries))
	for _, entry := range entries {
		if !strings.EqualFold(entry.Channel, string(channel)) {
			continue
		}
		if (channel == model.ChannelContext || channel == model.ChannelJournal) && clientID != nil {
			if entry.ClientID == nil || *entry.ClientID != *clientID {
				continue
			}
		}
		filtered = append(filtered, entry)
	}

	if channel != model.ChannelContext {
		return filtered // journal has no epoch semantics; return as-is
	}

	epoch := normalizeEpochFilter(epochFilter)
	switch epoch.Mode {
	case registrystore.MemoryEpochModeAll:
		return filtered
	case registrystore.MemoryEpochModeEpoch:
		if epoch.Epoch == nil {
			return nil
		}
		result := make([]entryDoc, 0, len(filtered))
		for _, entry := range filtered {
			entryEpoch := int64(0)
			if entry.Epoch != nil {
				entryEpoch = *entry.Epoch
			}
			if entryEpoch == *epoch.Epoch {
				result = append(result, entry)
			}
		}
		return result
	default:
		// latest
		var maxEpoch int64
		hasEpoch := false
		for _, entry := range filtered {
			entryEpoch := int64(0)
			if entry.Epoch != nil {
				entryEpoch = *entry.Epoch
			}
			if !hasEpoch || entryEpoch > maxEpoch {
				maxEpoch = entryEpoch
				hasEpoch = true
			}
		}
		if !hasEpoch {
			return nil
		}
		result := make([]entryDoc, 0, len(filtered))
		for _, entry := range filtered {
			entryEpoch := int64(0)
			if entry.Epoch != nil {
				entryEpoch = *entry.Epoch
			}
			if entryEpoch == maxEpoch {
				result = append(result, entry)
			}
		}
		return result
	}
}

func filterVisibleMemoryEntriesWithEpochDocs(entries []entryDoc, clientID, agentID string, epochFilter *registrystore.MemoryEpochFilter) []entryDoc {
	epoch := normalizeEpochFilter(epochFilter)
	result := make([]entryDoc, 0, len(entries))
	maxEpochSeen := int64(0)
	maxEpochInitialized := false

	for _, entry := range entries {
		if !strings.EqualFold(entry.Channel, string(model.ChannelContext)) || entry.ClientID == nil || *entry.ClientID != clientID {
			continue
		}
		entryEpoch := int64(0)
		if entry.Epoch != nil {
			entryEpoch = *entry.Epoch
		}

		switch epoch.Mode {
		case registrystore.MemoryEpochModeAll:
			result = append(result, entry)
		case registrystore.MemoryEpochModeEpoch:
			if epoch.Epoch != nil && entryEpoch == *epoch.Epoch {
				result = append(result, entry)
			}
		default:
			if !maxEpochInitialized || entryEpoch > maxEpochSeen {
				result = result[:0]
				maxEpochSeen = entryEpoch
				maxEpochInitialized = true
			}
			if entryEpoch == maxEpochSeen {
				result = append(result, entry)
			}
		}
	}
	return result
}

func filterEntryDocsForAllChannels(entries []entryDoc, clientID *string) []entryDoc {
	filtered := make([]entryDoc, 0, len(entries))
	for _, entry := range entries {
		entryChannel := model.Channel(strings.ToLower(entry.Channel))
		if entryChannel == model.ChannelContext || entryChannel == model.ChannelJournal {
			if clientID == nil || entry.ClientID == nil || *entry.ClientID != *clientID {
				continue
			}
		}
		filtered = append(filtered, entry)
	}
	return filtered
}

func filterEntryDocsByEpoch(entries []entryDoc, epochFilter *registrystore.MemoryEpochFilter) []entryDoc {
	epoch := normalizeEpochFilter(epochFilter)
	result := make([]entryDoc, 0, len(entries))
	maxEpochSeen := int64(0)
	maxEpochInitialized := false
	for _, entry := range entries {
		entryEpoch := int64(0)
		if entry.Epoch != nil {
			entryEpoch = *entry.Epoch
		}

		switch epoch.Mode {
		case registrystore.MemoryEpochModeAll:
			result = append(result, entry)
		case registrystore.MemoryEpochModeEpoch:
			if epoch.Epoch != nil && entryEpoch == *epoch.Epoch {
				result = append(result, entry)
			}
		default:
			if !maxEpochInitialized || entryEpoch > maxEpochSeen {
				result = result[:0]
				maxEpochSeen = entryEpoch
				maxEpochInitialized = true
			}
			if entryEpoch == maxEpochSeen {
				result = append(result, entry)
			}
		}
	}
	return result
}

func trimEntryDocsToVisiblePrefix(entries []entryDoc, visible []entryDoc, upToEntryID *string) ([]entryDoc, error) {
	if upToEntryID == nil || *upToEntryID == "" {
		return entries, nil
	}
	visibleIDs := make(map[string]struct{})
	found := false
	for _, entry := range visible {
		visibleIDs[entry.ID] = struct{}{}
		if entry.ID == *upToEntryID {
			found = true
			break
		}
	}
	if !found {
		return nil, &registrystore.NotFoundError{Resource: "entry", ID: *upToEntryID}
	}
	filtered := entries[:0]
	for _, entry := range entries {
		if _, ok := visibleIDs[entry.ID]; ok {
			filtered = append(filtered, entry)
		}
	}
	return filtered, nil
}

// loadEntriesForGroup fetches all entries for a conversation group from MongoDB.
func (s *MongoStore) loadEntriesForGroup(ctx context.Context, groupID string) ([]entryDoc, error) {
	cur, err := s.entries().Find(ctx, bson.M{"conversation_group_id": groupID}, options.Find().SetSort(defaultEntryDocSort()))
	if err != nil {
		return nil, fmt.Errorf("failed to list entries: %w", err)
	}
	var docs []entryDoc
	if err := cur.All(ctx, &docs); err != nil {
		return nil, fmt.Errorf("failed to decode entries: %w", err)
	}
	return docs, nil
}

func (s *MongoStore) loadVisibleEntriesForConversation(ctx context.Context, conv convDoc) ([]entryDoc, error) {
	ancestry, err := s.buildAncestryStack(ctx, conv)
	if err != nil {
		return nil, err
	}
	docs := make([]entryDoc, 0)
	for i, seg := range ancestry {
		isTarget := i == len(ancestry)-1
		if !isTarget && seg.StopAtEntryID == nil {
			continue
		}
		filter := bson.M{
			"conversation_group_id": conv.ConversationGroupID,
			"conversation_id":       seg.ConversationID,
		}
		if !isTarget && seg.StopAtEntryID != nil {
			stopDoc, err := s.entryDocOrderKey(ctx, *seg.StopAtEntryID)
			if err != nil {
				return nil, err
			}
			addMongoEntryBeforeBound(filter, mongoEntryBeforeBound(stopDoc))
		}
		cur, err := s.entries().Find(ctx, filter, options.Find().SetSort(defaultEntryDocSort()))
		if err != nil {
			return nil, fmt.Errorf("failed to get visible entries: %w", err)
		}
		var batch []entryDoc
		if err := cur.All(ctx, &batch); err != nil {
			return nil, fmt.Errorf("failed to decode visible entries: %w", err)
		}
		docs = append(docs, batch...)
	}
	sort.Slice(docs, func(i, j int) bool {
		return entryDocOrderLess(docs[i], docs[j])
	})
	return docs, nil
}

func defaultEntryDocSort() bson.D {
	return bson.D{
		{Key: "created_at", Value: 1},
		{Key: "seq", Value: 1},
		{Key: "_id", Value: 1},
	}
}

func cloneBsonM(in bson.M) bson.M {
	out := make(bson.M, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func (s *MongoStore) visibleHistoryFilter(ctx context.Context, conv convDoc, ancestry []forkAncestorDoc) (bson.M, error) {
	segments := make(bson.A, 0, len(ancestry))
	for i, seg := range ancestry {
		isTarget := i == len(ancestry)-1
		if !isTarget && seg.StopAtEntryID == nil {
			continue
		}
		filter := bson.M{
			"conversation_group_id": conv.ConversationGroupID,
			"conversation_id":       seg.ConversationID,
			"channel":               string(model.ChannelHistory),
		}
		if !isTarget && seg.StopAtEntryID != nil {
			stopDoc, err := s.entryDocOrderKey(ctx, *seg.StopAtEntryID)
			if err != nil {
				return nil, err
			}
			addMongoEntryBeforeBound(filter, mongoEntryBeforeBound(stopDoc))
		}
		segments = append(segments, filter)
	}
	switch len(segments) {
	case 0:
		return bson.M{"_id": bson.M{"$exists": false}}, nil
	case 1:
		if only, ok := segments[0].(bson.M); ok {
			return only, nil
		}
	}
	return bson.M{"$or": segments}, nil
}

func (s *MongoStore) visibleEntriesFilter(ctx context.Context, conv convDoc, ancestry []forkAncestorDoc) (bson.M, error) {
	return s.visibleChannelFilter(ctx, conv, ancestry, "", nil)
}

func (s *MongoStore) visibleContextFilter(ctx context.Context, conv convDoc, ancestry []forkAncestorDoc, clientID *string) (bson.M, error) {
	return s.visibleChannelFilter(ctx, conv, ancestry, model.ChannelContext, clientID)
}

func (s *MongoStore) visibleChannelFilter(ctx context.Context, conv convDoc, ancestry []forkAncestorDoc, channel model.Channel, clientID *string) (bson.M, error) {
	segments := make(bson.A, 0, len(ancestry))
	for i, seg := range ancestry {
		isTarget := i == len(ancestry)-1
		if !isTarget && seg.StopAtEntryID == nil {
			continue
		}
		filter := bson.M{
			"conversation_group_id": conv.ConversationGroupID,
			"conversation_id":       seg.ConversationID,
		}
		if channel != "" {
			filter["channel"] = string(channel)
		}
		if clientID != nil {
			filter["client_id"] = *clientID
		}
		if !isTarget && seg.StopAtEntryID != nil {
			stopDoc, err := s.entryDocOrderKey(ctx, *seg.StopAtEntryID)
			if err != nil {
				return nil, err
			}
			addMongoEntryBeforeBound(filter, mongoEntryBeforeBound(stopDoc))
		}
		segments = append(segments, filter)
	}
	switch len(segments) {
	case 0:
		return bson.M{"_id": bson.M{"$exists": false}}, nil
	case 1:
		if only, ok := segments[0].(bson.M); ok {
			return only, nil
		}
	}
	return bson.M{"$or": segments}, nil
}

func (s *MongoStore) listLatestVisibleContextDocs(ctx context.Context, conv convDoc, ancestry []forkAncestorDoc, clientID string) ([]entryDoc, error) {
	base, err := s.visibleContextFilter(ctx, conv, ancestry, &clientID)
	if err != nil {
		return nil, err
	}
	pipeline := mongo.Pipeline{
		bson.D{{Key: "$match", Value: base}},
		bson.D{{Key: "$group", Value: bson.D{
			{Key: "_id", Value: nil},
			{Key: "max_epoch", Value: bson.D{{Key: "$max", Value: bson.D{{Key: "$ifNull", Value: bson.A{"$epoch", int64(0)}}}}}},
		}}},
	}
	cur, err := s.entries().Aggregate(ctx, pipeline)
	if err != nil {
		return nil, fmt.Errorf("failed to get latest context epoch: %w", err)
	}
	defer cur.Close(ctx)
	var rows []struct {
		MaxEpoch *int64 `bson:"max_epoch"`
	}
	if err := cur.All(ctx, &rows); err != nil {
		return nil, fmt.Errorf("failed to decode latest context epoch: %w", err)
	}
	if len(rows) == 0 || rows[0].MaxEpoch == nil {
		return []entryDoc{}, nil
	}

	epochFilter := bson.M{"epoch": *rows[0].MaxEpoch}
	if *rows[0].MaxEpoch == 0 {
		epochFilter = bson.M{"$or": bson.A{bson.M{"epoch": int64(0)}, bson.M{"epoch": nil}}}
	}
	filter := bson.M{"$and": bson.A{base, epochFilter}}
	cur, err = s.entries().Find(ctx, filter, options.Find().SetSort(defaultEntryDocSort()))
	if err != nil {
		return nil, fmt.Errorf("failed to list latest context entries: %w", err)
	}
	defer cur.Close(ctx)
	var docs []entryDoc
	if err := cur.All(ctx, &docs); err != nil {
		return nil, fmt.Errorf("failed to decode latest context entries: %w", err)
	}
	return docs, nil
}

func addMongoAndCondition(filter bson.M, condition bson.M) {
	if existingAnd, ok := filter["$and"].(bson.A); ok {
		filter["$and"] = append(existingAnd, condition)
		return
	}
	if existingOr, ok := filter["$or"]; ok {
		filter["$and"] = bson.A{bson.M{"$or": existingOr}, condition}
		delete(filter, "$or")
		return
	}
	existing := make(bson.M, len(filter))
	for k, v := range filter {
		existing[k] = v
		delete(filter, k)
	}
	filter["$and"] = bson.A{existing, condition}
}

func mongoEpochCondition(epoch int64) bson.M {
	if epoch == 0 {
		return bson.M{"$or": bson.A{bson.M{"epoch": int64(0)}, bson.M{"epoch": nil}}}
	}
	return bson.M{"epoch": epoch}
}

func addMongoEpochFilter(filter bson.M, epoch int64) {
	addMongoAndCondition(filter, mongoEpochCondition(epoch))
}

func (s *MongoStore) applyMongoEpochFilterToBase(ctx context.Context, base bson.M, epochFilter *registrystore.MemoryEpochFilter) (bson.M, error) {
	if epochFilter == nil {
		return base, nil
	}
	epoch := normalizeEpochFilter(epochFilter)
	switch epoch.Mode {
	case registrystore.MemoryEpochModeAll:
		return base, nil
	case registrystore.MemoryEpochModeEpoch:
		if epoch.Epoch == nil {
			addMongoAndCondition(base, bson.M{"channel": bson.M{"$ne": string(model.ChannelContext)}})
		} else {
			addMongoAndCondition(base, mongoAllChannelEpochCondition(*epoch.Epoch))
		}
		return base, nil
	default:
		contextBase := cloneBsonM(base)
		addMongoAndCondition(contextBase, bson.M{"channel": string(model.ChannelContext)})
		pipeline := mongo.Pipeline{
			bson.D{{Key: "$match", Value: contextBase}},
			bson.D{{Key: "$group", Value: bson.D{
				{Key: "_id", Value: nil},
				{Key: "max_epoch", Value: bson.D{{Key: "$max", Value: bson.D{{Key: "$ifNull", Value: bson.A{"$epoch", int64(0)}}}}}},
			}}},
		}
		cur, err := s.entries().Aggregate(ctx, pipeline)
		if err != nil {
			return nil, fmt.Errorf("failed to get latest entry epoch: %w", err)
		}
		defer cur.Close(ctx)
		var rows []struct {
			MaxEpoch *int64 `bson:"max_epoch"`
		}
		if err := cur.All(ctx, &rows); err != nil {
			return nil, fmt.Errorf("failed to decode latest entry epoch: %w", err)
		}
		if len(rows) == 0 || rows[0].MaxEpoch == nil {
			return base, nil
		}
		addMongoAndCondition(base, mongoAllChannelEpochCondition(*rows[0].MaxEpoch))
		return base, nil
	}
}

func mongoAllChannelEpochCondition(epoch int64) bson.M {
	return bson.M{"$or": bson.A{
		bson.M{"channel": bson.M{"$ne": string(model.ChannelContext)}},
		bson.M{"$and": bson.A{
			bson.M{"channel": string(model.ChannelContext)},
			mongoEpochCondition(epoch),
		}},
	}}
}

func addMongoAllChannelScope(filter bson.M, clientID *string, suppressScopedWithoutClient bool) {
	if !suppressScopedWithoutClient {
		return
	}
	scopedChannels := bson.A{string(model.ChannelContext), string(model.ChannelJournal)}
	if clientID == nil {
		addMongoAndCondition(filter, bson.M{"channel": bson.M{"$nin": scopedChannels}})
		return
	}
	addMongoAndCondition(filter, bson.M{"$or": bson.A{
		bson.M{"channel": bson.M{"$nin": scopedChannels}},
		bson.M{"client_id": *clientID},
	}})
}

func addMongoCreatedAtFilter(filter bson.M, f *registrystore.CreatedAtFilter) {
	if f == nil {
		return
	}
	if f.Eq != nil {
		filter["created_at"] = *f.Eq
		return
	}
	rangeCond := bson.M{}
	if f.After != nil {
		rangeCond["$gte"] = *f.After
	}
	if f.Before != nil {
		rangeCond["$lte"] = *f.Before
	}
	if len(rangeCond) > 0 {
		filter["created_at"] = rangeCond
	}
}

func filterEntryDocsByCreatedAt(entries []entryDoc, f *registrystore.CreatedAtFilter) []entryDoc {
	if f == nil {
		return entries
	}
	filtered := make([]entryDoc, 0, len(entries))
	for _, e := range entries {
		if f.Eq != nil {
			if e.CreatedAt.Equal(*f.Eq) {
				filtered = append(filtered, e)
			}
			continue
		}
		if f.After != nil && e.CreatedAt.Before(*f.After) {
			continue
		}
		if f.Before != nil && e.CreatedAt.After(*f.Before) {
			continue
		}
		filtered = append(filtered, e)
	}
	return filtered
}

func addMongoSeqFromBound(filter bson.M, fromSeq uint32) {
	filter["seq"] = bson.M{"$gte": fromSeq}
}

func (s *MongoStore) visibleHistoryDocByID(ctx context.Context, base bson.M, entryID string) (entryDoc, bool, error) {
	filter := cloneBsonM(base)
	filter["_id"] = entryID
	var doc entryDoc
	err := s.entries().FindOne(ctx, filter).Decode(&doc)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return entryDoc{}, false, nil
	}
	if err != nil {
		return entryDoc{}, false, err
	}
	return doc, true, nil
}

func (s *MongoStore) mongoCursorEntryError(ctx context.Context, cursorName, entryID string) error {
	err := s.entries().FindOne(ctx, bson.M{"_id": entryID}, options.FindOne().SetProjection(bson.M{"_id": 1})).Err()
	if errors.Is(err, mongo.ErrNoDocuments) {
		return &registrystore.BadRequestError{Message: cursorName + " entry not found"}
	}
	if err != nil {
		return err
	}
	return &registrystore.BadRequestError{Message: cursorName + " entry not found in visible results"}
}

func mongoEntryAfterBound(bound entryDoc) bson.A {
	conditions := bson.A{
		bson.M{"created_at": bson.M{"$gt": bound.CreatedAt}},
	}
	if bound.Seq == nil {
		return append(conditions,
			bson.M{"created_at": bound.CreatedAt, "seq": nil, "_id": bson.M{"$gt": bound.ID}},
			bson.M{"created_at": bound.CreatedAt, "seq": bson.M{"$ne": nil}},
		)
	}
	return append(conditions,
		bson.M{"created_at": bound.CreatedAt, "seq": bson.M{"$gt": *bound.Seq}},
		bson.M{"created_at": bound.CreatedAt, "seq": *bound.Seq, "_id": bson.M{"$gt": bound.ID}},
	)
}

func mongoSeqBeforeBound(bound entryDoc) bson.A {
	if bound.Seq == nil {
		return bson.A{bson.M{"_id": bson.M{"$exists": false}}}
	}
	return bson.A{
		bson.M{"seq": bson.M{"$lt": *bound.Seq}},
		bson.M{"seq": *bound.Seq, "_id": bson.M{"$lt": bound.ID}},
	}
}

func mongoSeqAfterBound(bound entryDoc) bson.A {
	if bound.Seq == nil {
		return bson.A{bson.M{"_id": bson.M{"$exists": false}}}
	}
	return bson.A{
		bson.M{"seq": bson.M{"$gt": *bound.Seq}},
		bson.M{"seq": *bound.Seq, "_id": bson.M{"$gt": bound.ID}},
	}
}

func addMongoEntryAfterBound(filter bson.M, bound bson.A) {
	if existingAnd, ok := filter["$and"].(bson.A); ok {
		filter["$and"] = append(existingAnd, bson.M{"$or": bound})
		return
	}
	if existing, ok := filter["$or"]; ok {
		filter["$and"] = bson.A{bson.M{"$or": existing}, bson.M{"$or": bound}}
		delete(filter, "$or")
		return
	}
	filter["$or"] = bound
}

func (s *MongoStore) boundedVisibleHistoryDocs(ctx context.Context, conv convDoc, ancestry []forkAncestorDoc, fromSeq *uint32, upToEntryID, afterEntryID, beforeEntryID *string, tail bool, limit int, createdAtFilter *registrystore.CreatedAtFilter) ([]entryDoc, *string, *string, error) {
	if limit <= 0 || limit > config.MaxPageSizeFromContext(ctx) {
		return nil, nil, nil, &registrystore.BadRequestError{Message: fmt.Sprintf("limit must be between 1 and %d", config.MaxPageSizeFromContext(ctx))}
	}
	base, err := s.visibleHistoryFilter(ctx, conv, ancestry)
	if err != nil {
		return nil, nil, nil, err
	}
	if upToEntryID != nil && *upToEntryID != "" {
		visible, err := s.visibleEntriesFilter(ctx, conv, ancestry)
		if err != nil {
			return nil, nil, nil, err
		}
		upTo, ok, err := s.visibleHistoryDocByID(ctx, visible, *upToEntryID)
		if err != nil {
			return nil, nil, nil, err
		}
		if !ok {
			return nil, nil, nil, &registrystore.NotFoundError{Resource: "entry", ID: *upToEntryID}
		}
		addMongoEntryBeforeBound(base, mongoEntryAtOrBeforeBound(upTo))
	}
	if fromSeq != nil {
		addMongoSeqFromBound(base, *fromSeq)
	}
	if createdAtFilter != nil {
		addMongoCreatedAtFilter(base, createdAtFilter)
	}

	if tail || beforeEntryID != nil {
		filter := cloneBsonM(base)
		if beforeEntryID != nil {
			anchor, ok, err := s.visibleHistoryDocByID(ctx, base, *beforeEntryID)
			if err != nil {
				return nil, nil, nil, err
			}
			if !ok {
				return nil, nil, nil, s.mongoCursorEntryError(ctx, "beforeCursor", *beforeEntryID)
			}
			if fromSeq != nil {
				addMongoEntryBeforeBound(filter, mongoSeqBeforeBound(anchor))
			} else {
				addMongoEntryBeforeBound(filter, mongoEntryBeforeBound(anchor))
			}
		}
		sortSpec := bson.D{{Key: "created_at", Value: -1}, {Key: "seq", Value: -1}, {Key: "_id", Value: -1}}
		if fromSeq != nil {
			sortSpec = bson.D{{Key: "seq", Value: -1}, {Key: "_id", Value: -1}}
		}
		cur, err := s.entries().Find(ctx, filter, options.Find().SetSort(sortSpec).SetLimit(int64(limit+1)))
		if err != nil {
			return nil, nil, nil, fmt.Errorf("bounded history scan failed: %w", err)
		}
		var docs []entryDoc
		if err := cur.All(ctx, &docs); err != nil {
			return nil, nil, nil, fmt.Errorf("bounded history decode failed: %w", err)
		}
		for lo, hi := 0, len(docs)-1; lo < hi; lo, hi = lo+1, hi-1 {
			docs[lo], docs[hi] = docs[hi], docs[lo]
		}
		hasMore := len(docs) > limit
		if hasMore {
			docs = docs[1:]
			c := docs[0].ID
			beforeCursor := &c
			var afterCursor *string
			if beforeEntryID != nil && len(docs) > 0 {
				ac := docs[len(docs)-1].ID
				afterCursor = &ac
			}
			return docs, afterCursor, beforeCursor, nil
		}
		var afterCursor *string
		if beforeEntryID != nil && len(docs) > 0 {
			c := docs[len(docs)-1].ID
			afterCursor = &c
		}
		return docs, afterCursor, nil, nil
	}

	filter := cloneBsonM(base)
	if afterEntryID != nil {
		anchor, ok, err := s.visibleHistoryDocByID(ctx, base, *afterEntryID)
		if err != nil {
			return nil, nil, nil, err
		}
		if !ok {
			return nil, nil, nil, s.mongoCursorEntryError(ctx, "afterCursor", *afterEntryID)
		}
		if fromSeq != nil {
			addMongoEntryAfterBound(filter, mongoSeqAfterBound(anchor))
		} else {
			addMongoEntryAfterBound(filter, mongoEntryAfterBound(anchor))
		}
	}
	sortSpec := defaultEntryDocSort()
	if fromSeq != nil {
		sortSpec = bson.D{{Key: "seq", Value: 1}, {Key: "_id", Value: 1}}
	}
	cur, err := s.entries().Find(ctx, filter, options.Find().SetSort(sortSpec).SetLimit(int64(limit+1)))
	if err != nil {
		return nil, nil, nil, fmt.Errorf("bounded history scan failed: %w", err)
	}
	var docs []entryDoc
	if err := cur.All(ctx, &docs); err != nil {
		return nil, nil, nil, fmt.Errorf("bounded history decode failed: %w", err)
	}
	hasMore := len(docs) > limit
	if hasMore {
		docs = docs[:limit]
		afterCursor := docs[len(docs)-1].ID
		var beforeCursor *string
		if afterEntryID != nil && len(docs) > 0 {
			bc := docs[0].ID
			beforeCursor = &bc
		}
		return docs, &afterCursor, beforeCursor, nil
	}
	var beforeCursor *string
	if afterEntryID != nil && len(docs) > 0 {
		c := docs[0].ID
		beforeCursor = &c
	}
	return docs, nil, beforeCursor, nil
}

func (s *MongoStore) boundedVisibleContextDocs(ctx context.Context, conv convDoc, ancestry []forkAncestorDoc, clientID *string, epochFilter *registrystore.MemoryEpochFilter, fromSeq *uint32, upToEntryID, afterEntryID, beforeEntryID *string, tail bool, limit int, createdAtFilter *registrystore.CreatedAtFilter) ([]entryDoc, *string, *string, error) {
	if limit <= 0 || limit > config.MaxPageSizeFromContext(ctx) {
		return nil, nil, nil, &registrystore.BadRequestError{Message: fmt.Sprintf("limit must be between 1 and %d", config.MaxPageSizeFromContext(ctx))}
	}
	base, err := s.visibleContextFilter(ctx, conv, ancestry, clientID)
	if err != nil {
		return nil, nil, nil, err
	}
	if upToEntryID != nil && *upToEntryID != "" {
		visible, err := s.visibleEntriesFilter(ctx, conv, ancestry)
		if err != nil {
			return nil, nil, nil, err
		}
		upTo, ok, err := s.visibleHistoryDocByID(ctx, visible, *upToEntryID)
		if err != nil {
			return nil, nil, nil, err
		}
		if !ok {
			return nil, nil, nil, &registrystore.NotFoundError{Resource: "entry", ID: *upToEntryID}
		}
		addMongoEntryBeforeBound(base, mongoEntryAtOrBeforeBound(upTo))
	}

	epoch := normalizeEpochFilter(epochFilter)
	switch epoch.Mode {
	case registrystore.MemoryEpochModeAll:
	case registrystore.MemoryEpochModeEpoch:
		if epoch.Epoch == nil {
			addMongoAndCondition(base, bson.M{"_id": bson.M{"$exists": false}})
		} else {
			addMongoEpochFilter(base, *epoch.Epoch)
		}
	default:
		pipeline := mongo.Pipeline{
			bson.D{{Key: "$match", Value: base}},
			bson.D{{Key: "$group", Value: bson.D{
				{Key: "_id", Value: nil},
				{Key: "max_epoch", Value: bson.D{{Key: "$max", Value: bson.D{{Key: "$ifNull", Value: bson.A{"$epoch", int64(0)}}}}}},
			}}},
		}
		cur, err := s.entries().Aggregate(ctx, pipeline)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("failed to get latest context epoch: %w", err)
		}
		defer cur.Close(ctx)
		var rows []struct {
			MaxEpoch *int64 `bson:"max_epoch"`
		}
		if err := cur.All(ctx, &rows); err != nil {
			return nil, nil, nil, fmt.Errorf("failed to decode latest context epoch: %w", err)
		}
		if len(rows) == 0 || rows[0].MaxEpoch == nil {
			return []entryDoc{}, nil, nil, nil
		}
		addMongoEpochFilter(base, *rows[0].MaxEpoch)
	}

	if fromSeq != nil {
		addMongoSeqFromBound(base, *fromSeq)
	}
	if createdAtFilter != nil {
		addMongoCreatedAtFilter(base, createdAtFilter)
	}

	if tail || beforeEntryID != nil {
		filter := cloneBsonM(base)
		if beforeEntryID != nil {
			anchor, ok, err := s.visibleHistoryDocByID(ctx, base, *beforeEntryID)
			if err != nil {
				return nil, nil, nil, err
			}
			if !ok {
				return nil, nil, nil, s.mongoCursorEntryError(ctx, "beforeCursor", *beforeEntryID)
			}
			if fromSeq != nil {
				addMongoEntryBeforeBound(filter, mongoSeqBeforeBound(anchor))
			} else {
				addMongoEntryBeforeBound(filter, mongoEntryBeforeBound(anchor))
			}
		}
		sortSpec := bson.D{{Key: "created_at", Value: -1}, {Key: "seq", Value: -1}, {Key: "_id", Value: -1}}
		if fromSeq != nil {
			sortSpec = bson.D{{Key: "seq", Value: -1}, {Key: "_id", Value: -1}}
		}
		cur, err := s.entries().Find(ctx, filter, options.Find().SetSort(sortSpec).SetLimit(int64(limit+1)))
		if err != nil {
			return nil, nil, nil, fmt.Errorf("bounded context scan failed: %w", err)
		}
		var docs []entryDoc
		if err := cur.All(ctx, &docs); err != nil {
			return nil, nil, nil, fmt.Errorf("bounded context decode failed: %w", err)
		}
		for lo, hi := 0, len(docs)-1; lo < hi; lo, hi = lo+1, hi-1 {
			docs[lo], docs[hi] = docs[hi], docs[lo]
		}
		hasMore := len(docs) > limit
		if hasMore {
			docs = docs[1:]
			c := docs[0].ID
			beforeCursor := &c
			var afterCursor *string
			if beforeEntryID != nil && len(docs) > 0 {
				ac := docs[len(docs)-1].ID
				afterCursor = &ac
			}
			return docs, afterCursor, beforeCursor, nil
		}
		var afterCursor *string
		if beforeEntryID != nil && len(docs) > 0 {
			c := docs[len(docs)-1].ID
			afterCursor = &c
		}
		return docs, afterCursor, nil, nil
	}

	filter := cloneBsonM(base)
	if afterEntryID != nil {
		anchor, ok, err := s.visibleHistoryDocByID(ctx, base, *afterEntryID)
		if err != nil {
			return nil, nil, nil, err
		}
		if !ok {
			return nil, nil, nil, s.mongoCursorEntryError(ctx, "afterCursor", *afterEntryID)
		}
		if fromSeq != nil {
			addMongoEntryAfterBound(filter, mongoSeqAfterBound(anchor))
		} else {
			addMongoEntryAfterBound(filter, mongoEntryAfterBound(anchor))
		}
	}
	sortSpec := defaultEntryDocSort()
	if fromSeq != nil {
		sortSpec = bson.D{{Key: "seq", Value: 1}, {Key: "_id", Value: 1}}
	}
	cur, err := s.entries().Find(ctx, filter, options.Find().SetSort(sortSpec).SetLimit(int64(limit+1)))
	if err != nil {
		return nil, nil, nil, fmt.Errorf("bounded context scan failed: %w", err)
	}
	var docs []entryDoc
	if err := cur.All(ctx, &docs); err != nil {
		return nil, nil, nil, fmt.Errorf("bounded context decode failed: %w", err)
	}
	hasMore := len(docs) > limit
	if hasMore {
		docs = docs[:limit]
		afterCursor := docs[len(docs)-1].ID
		var beforeCursor *string
		if afterEntryID != nil && len(docs) > 0 {
			bc := docs[0].ID
			beforeCursor = &bc
		}
		return docs, &afterCursor, beforeCursor, nil
	}
	var beforeCursor *string
	if afterEntryID != nil && len(docs) > 0 {
		c := docs[0].ID
		beforeCursor = &c
	}
	return docs, nil, beforeCursor, nil
}

func (s *MongoStore) boundedVisibleChannelDocs(ctx context.Context, conv convDoc, ancestry []forkAncestorDoc, channel model.Channel, clientID *string, fromSeq *uint32, upToEntryID, afterEntryID, beforeEntryID *string, tail bool, limit int, createdAtFilter *registrystore.CreatedAtFilter) ([]entryDoc, *string, *string, error) {
	if limit <= 0 || limit > config.MaxPageSizeFromContext(ctx) {
		return nil, nil, nil, &registrystore.BadRequestError{Message: fmt.Sprintf("limit must be between 1 and %d", config.MaxPageSizeFromContext(ctx))}
	}
	base, err := s.visibleChannelFilter(ctx, conv, ancestry, channel, clientID)
	if err != nil {
		return nil, nil, nil, err
	}
	if upToEntryID != nil && *upToEntryID != "" {
		visible, err := s.visibleEntriesFilter(ctx, conv, ancestry)
		if err != nil {
			return nil, nil, nil, err
		}
		upTo, ok, err := s.visibleHistoryDocByID(ctx, visible, *upToEntryID)
		if err != nil {
			return nil, nil, nil, err
		}
		if !ok {
			return nil, nil, nil, &registrystore.NotFoundError{Resource: "entry", ID: *upToEntryID}
		}
		addMongoEntryBeforeBound(base, mongoEntryAtOrBeforeBound(upTo))
	}
	if fromSeq != nil {
		addMongoSeqFromBound(base, *fromSeq)
	}
	if createdAtFilter != nil {
		addMongoCreatedAtFilter(base, createdAtFilter)
	}

	if tail || beforeEntryID != nil {
		filter := cloneBsonM(base)
		if beforeEntryID != nil {
			anchor, ok, err := s.visibleHistoryDocByID(ctx, base, *beforeEntryID)
			if err != nil {
				return nil, nil, nil, err
			}
			if !ok {
				return nil, nil, nil, s.mongoCursorEntryError(ctx, "beforeCursor", *beforeEntryID)
			}
			if fromSeq != nil {
				addMongoEntryBeforeBound(filter, mongoSeqBeforeBound(anchor))
			} else {
				addMongoEntryBeforeBound(filter, mongoEntryBeforeBound(anchor))
			}
		}
		sortSpec := bson.D{{Key: "created_at", Value: -1}, {Key: "seq", Value: -1}, {Key: "_id", Value: -1}}
		if fromSeq != nil {
			sortSpec = bson.D{{Key: "seq", Value: -1}, {Key: "_id", Value: -1}}
		}
		cur, err := s.entries().Find(ctx, filter, options.Find().SetSort(sortSpec).SetLimit(int64(limit+1)))
		if err != nil {
			return nil, nil, nil, fmt.Errorf("bounded channel scan failed: %w", err)
		}
		var docs []entryDoc
		if err := cur.All(ctx, &docs); err != nil {
			return nil, nil, nil, fmt.Errorf("bounded channel decode failed: %w", err)
		}
		for lo, hi := 0, len(docs)-1; lo < hi; lo, hi = lo+1, hi-1 {
			docs[lo], docs[hi] = docs[hi], docs[lo]
		}
		hasMore := len(docs) > limit
		if hasMore {
			docs = docs[1:]
			c := docs[0].ID
			beforeCursor := &c
			var afterCursor *string
			if beforeEntryID != nil && len(docs) > 0 {
				ac := docs[len(docs)-1].ID
				afterCursor = &ac
			}
			return docs, afterCursor, beforeCursor, nil
		}
		var afterCursor *string
		if beforeEntryID != nil && len(docs) > 0 {
			c := docs[len(docs)-1].ID
			afterCursor = &c
		}
		return docs, afterCursor, nil, nil
	}

	filter := cloneBsonM(base)
	if afterEntryID != nil {
		anchor, ok, err := s.visibleHistoryDocByID(ctx, base, *afterEntryID)
		if err != nil {
			return nil, nil, nil, err
		}
		if !ok {
			return nil, nil, nil, s.mongoCursorEntryError(ctx, "afterCursor", *afterEntryID)
		}
		if fromSeq != nil {
			addMongoEntryAfterBound(filter, mongoSeqAfterBound(anchor))
		} else {
			addMongoEntryAfterBound(filter, mongoEntryAfterBound(anchor))
		}
	}
	sortSpec := defaultEntryDocSort()
	if fromSeq != nil {
		sortSpec = bson.D{{Key: "seq", Value: 1}, {Key: "_id", Value: 1}}
	}
	cur, err := s.entries().Find(ctx, filter, options.Find().SetSort(sortSpec).SetLimit(int64(limit+1)))
	if err != nil {
		return nil, nil, nil, fmt.Errorf("bounded channel scan failed: %w", err)
	}
	var docs []entryDoc
	if err := cur.All(ctx, &docs); err != nil {
		return nil, nil, nil, fmt.Errorf("bounded channel decode failed: %w", err)
	}
	hasMore := len(docs) > limit
	if hasMore {
		docs = docs[:limit]
		afterCursor := docs[len(docs)-1].ID
		var beforeCursor *string
		if afterEntryID != nil && len(docs) > 0 {
			bc := docs[0].ID
			beforeCursor = &bc
		}
		return docs, &afterCursor, beforeCursor, nil
	}
	var beforeCursor *string
	if afterEntryID != nil && len(docs) > 0 {
		c := docs[0].ID
		beforeCursor = &c
	}
	return docs, nil, beforeCursor, nil
}

func (s *MongoStore) boundedVisibleAllChannelDocs(ctx context.Context, conv convDoc, ancestry []forkAncestorDoc, clientID *string, suppressScopedWithoutClient bool, epochFilter *registrystore.MemoryEpochFilter, fromSeq *uint32, upToEntryID, afterEntryID, beforeEntryID *string, tail bool, limit int, createdAtFilter *registrystore.CreatedAtFilter) ([]entryDoc, *string, *string, error) {
	if limit <= 0 || limit > config.MaxPageSizeFromContext(ctx) {
		return nil, nil, nil, &registrystore.BadRequestError{Message: fmt.Sprintf("limit must be between 1 and %d", config.MaxPageSizeFromContext(ctx))}
	}
	base, err := s.visibleEntriesFilter(ctx, conv, ancestry)
	if err != nil {
		return nil, nil, nil, err
	}
	addMongoAllChannelScope(base, clientID, suppressScopedWithoutClient)
	if upToEntryID != nil && *upToEntryID != "" {
		visible, err := s.visibleEntriesFilter(ctx, conv, ancestry)
		if err != nil {
			return nil, nil, nil, err
		}
		upTo, ok, err := s.visibleHistoryDocByID(ctx, visible, *upToEntryID)
		if err != nil {
			return nil, nil, nil, err
		}
		if !ok {
			return nil, nil, nil, &registrystore.NotFoundError{Resource: "entry", ID: *upToEntryID}
		}
		addMongoEntryBeforeBound(base, mongoEntryAtOrBeforeBound(upTo))
	}
	base, err = s.applyMongoEpochFilterToBase(ctx, base, epochFilter)
	if err != nil {
		return nil, nil, nil, err
	}
	if fromSeq != nil {
		addMongoSeqFromBound(base, *fromSeq)
	}
	if createdAtFilter != nil {
		addMongoCreatedAtFilter(base, createdAtFilter)
	}

	if tail || beforeEntryID != nil {
		filter := cloneBsonM(base)
		if beforeEntryID != nil {
			anchor, ok, err := s.visibleHistoryDocByID(ctx, base, *beforeEntryID)
			if err != nil {
				return nil, nil, nil, err
			}
			if !ok {
				return nil, nil, nil, s.mongoCursorEntryError(ctx, "beforeCursor", *beforeEntryID)
			}
			if fromSeq != nil {
				addMongoEntryBeforeBound(filter, mongoSeqBeforeBound(anchor))
			} else {
				addMongoEntryBeforeBound(filter, mongoEntryBeforeBound(anchor))
			}
		}
		sortSpec := bson.D{{Key: "created_at", Value: -1}, {Key: "seq", Value: -1}, {Key: "_id", Value: -1}}
		if fromSeq != nil {
			sortSpec = bson.D{{Key: "seq", Value: -1}, {Key: "_id", Value: -1}}
		}
		cur, err := s.entries().Find(ctx, filter, options.Find().SetSort(sortSpec).SetLimit(int64(limit+1)))
		if err != nil {
			return nil, nil, nil, fmt.Errorf("bounded all-channel scan failed: %w", err)
		}
		var docs []entryDoc
		if err := cur.All(ctx, &docs); err != nil {
			return nil, nil, nil, fmt.Errorf("bounded all-channel decode failed: %w", err)
		}
		for lo, hi := 0, len(docs)-1; lo < hi; lo, hi = lo+1, hi-1 {
			docs[lo], docs[hi] = docs[hi], docs[lo]
		}
		hasMore := len(docs) > limit
		if hasMore {
			docs = docs[1:]
			c := docs[0].ID
			beforeCursor := &c
			var afterCursor *string
			if beforeEntryID != nil && len(docs) > 0 {
				ac := docs[len(docs)-1].ID
				afterCursor = &ac
			}
			return docs, afterCursor, beforeCursor, nil
		}
		var afterCursor *string
		if beforeEntryID != nil && len(docs) > 0 {
			c := docs[len(docs)-1].ID
			afterCursor = &c
		}
		return docs, afterCursor, nil, nil
	}

	filter := cloneBsonM(base)
	if afterEntryID != nil {
		anchor, ok, err := s.visibleHistoryDocByID(ctx, base, *afterEntryID)
		if err != nil {
			return nil, nil, nil, err
		}
		if !ok {
			return nil, nil, nil, s.mongoCursorEntryError(ctx, "afterCursor", *afterEntryID)
		}
		if fromSeq != nil {
			addMongoEntryAfterBound(filter, mongoSeqAfterBound(anchor))
		} else {
			addMongoEntryAfterBound(filter, mongoEntryAfterBound(anchor))
		}
	}
	sortSpec := defaultEntryDocSort()
	if fromSeq != nil {
		sortSpec = bson.D{{Key: "seq", Value: 1}, {Key: "_id", Value: 1}}
	}
	cur, err := s.entries().Find(ctx, filter, options.Find().SetSort(sortSpec).SetLimit(int64(limit+1)))
	if err != nil {
		return nil, nil, nil, fmt.Errorf("bounded all-channel scan failed: %w", err)
	}
	var docs []entryDoc
	if err := cur.All(ctx, &docs); err != nil {
		return nil, nil, nil, fmt.Errorf("bounded all-channel decode failed: %w", err)
	}
	hasMore := len(docs) > limit
	if hasMore {
		docs = docs[:limit]
		afterCursor := docs[len(docs)-1].ID
		var beforeCursor *string
		if afterEntryID != nil && len(docs) > 0 {
			bc := docs[0].ID
			beforeCursor = &bc
		}
		return docs, &afterCursor, beforeCursor, nil
	}
	var beforeCursor *string
	if afterEntryID != nil && len(docs) > 0 {
		c := docs[0].ID
		beforeCursor = &c
	}
	return docs, nil, beforeCursor, nil
}

func (s *MongoStore) boundedDocsFromBase(ctx context.Context, base bson.M, fromSeq *uint32, afterEntryID, beforeEntryID *string, tail bool, limit int, scanErr string) ([]entryDoc, *string, *string, error) {
	if tail || beforeEntryID != nil {
		filter := cloneBsonM(base)
		if beforeEntryID != nil {
			anchor, ok, err := s.visibleHistoryDocByID(ctx, base, *beforeEntryID)
			if err != nil {
				return nil, nil, nil, err
			}
			if !ok {
				return nil, nil, nil, s.mongoCursorEntryError(ctx, "beforeCursor", *beforeEntryID)
			}
			if fromSeq != nil {
				addMongoEntryBeforeBound(filter, mongoSeqBeforeBound(anchor))
			} else {
				addMongoEntryBeforeBound(filter, mongoEntryBeforeBound(anchor))
			}
		}
		sortSpec := bson.D{{Key: "created_at", Value: -1}, {Key: "seq", Value: -1}, {Key: "_id", Value: -1}}
		if fromSeq != nil {
			sortSpec = bson.D{{Key: "seq", Value: -1}, {Key: "_id", Value: -1}}
		}
		cur, err := s.entries().Find(ctx, filter, options.Find().SetSort(sortSpec).SetLimit(int64(limit+1)))
		if err != nil {
			return nil, nil, nil, fmt.Errorf("%s: %w", scanErr, err)
		}
		var docs []entryDoc
		if err := cur.All(ctx, &docs); err != nil {
			return nil, nil, nil, fmt.Errorf("%s decode failed: %w", scanErr, err)
		}
		for lo, hi := 0, len(docs)-1; lo < hi; lo, hi = lo+1, hi-1 {
			docs[lo], docs[hi] = docs[hi], docs[lo]
		}
		hasMore := len(docs) > limit
		if hasMore {
			docs = docs[1:]
			c := docs[0].ID
			beforeCursor := &c
			var afterCursor *string
			if beforeEntryID != nil && len(docs) > 0 {
				ac := docs[len(docs)-1].ID
				afterCursor = &ac
			}
			return docs, afterCursor, beforeCursor, nil
		}
		var afterCursor *string
		if beforeEntryID != nil && len(docs) > 0 {
			c := docs[len(docs)-1].ID
			afterCursor = &c
		}
		return docs, afterCursor, nil, nil
	}

	filter := cloneBsonM(base)
	if afterEntryID != nil {
		anchor, ok, err := s.visibleHistoryDocByID(ctx, base, *afterEntryID)
		if err != nil {
			return nil, nil, nil, err
		}
		if !ok {
			return nil, nil, nil, s.mongoCursorEntryError(ctx, "afterCursor", *afterEntryID)
		}
		if fromSeq != nil {
			addMongoEntryAfterBound(filter, mongoSeqAfterBound(anchor))
		} else {
			addMongoEntryAfterBound(filter, mongoEntryAfterBound(anchor))
		}
	}
	sortSpec := defaultEntryDocSort()
	if fromSeq != nil {
		sortSpec = bson.D{{Key: "seq", Value: 1}, {Key: "_id", Value: 1}}
	}
	cur, err := s.entries().Find(ctx, filter, options.Find().SetSort(sortSpec).SetLimit(int64(limit+1)))
	if err != nil {
		return nil, nil, nil, fmt.Errorf("%s: %w", scanErr, err)
	}
	var docs []entryDoc
	if err := cur.All(ctx, &docs); err != nil {
		return nil, nil, nil, fmt.Errorf("%s decode failed: %w", scanErr, err)
	}
	hasMore := len(docs) > limit
	if hasMore {
		docs = docs[:limit]
		afterCursor := docs[len(docs)-1].ID
		var beforeCursor *string
		if afterEntryID != nil && len(docs) > 0 {
			bc := docs[0].ID
			beforeCursor = &bc
		}
		return docs, &afterCursor, beforeCursor, nil
	}
	var beforeCursor *string
	if afterEntryID != nil && len(docs) > 0 {
		c := docs[0].ID
		beforeCursor = &c
	}
	return docs, nil, beforeCursor, nil
}

func (s *MongoStore) boundedGroupContextDocs(ctx context.Context, groupID string, clientID *string, epochFilter *registrystore.MemoryEpochFilter, fromSeq *uint32, upToEntryID, afterEntryID, beforeEntryID *string, tail bool, limit int, createdAtFilter *registrystore.CreatedAtFilter) ([]entryDoc, *string, *string, error) {
	if limit <= 0 || limit > config.MaxPageSizeFromContext(ctx) {
		return nil, nil, nil, &registrystore.BadRequestError{Message: fmt.Sprintf("limit must be between 1 and %d", config.MaxPageSizeFromContext(ctx))}
	}
	base := bson.M{
		"conversation_group_id": groupID,
		"channel":               string(model.ChannelContext),
	}
	if clientID != nil {
		base["client_id"] = *clientID
	}
	if upToEntryID != nil && *upToEntryID != "" {
		upTo, ok, err := s.visibleHistoryDocByID(ctx, bson.M{"conversation_group_id": groupID}, *upToEntryID)
		if err != nil {
			return nil, nil, nil, err
		}
		if !ok {
			return nil, nil, nil, &registrystore.NotFoundError{Resource: "entry", ID: *upToEntryID}
		}
		addMongoEntryBeforeBound(base, mongoEntryAtOrBeforeBound(upTo))
	}
	epoch := normalizeEpochFilter(epochFilter)
	switch epoch.Mode {
	case registrystore.MemoryEpochModeAll:
	case registrystore.MemoryEpochModeEpoch:
		if epoch.Epoch == nil {
			addMongoAndCondition(base, bson.M{"_id": bson.M{"$exists": false}})
		} else {
			addMongoEpochFilter(base, *epoch.Epoch)
		}
	default:
		pipeline := mongo.Pipeline{
			bson.D{{Key: "$match", Value: base}},
			bson.D{{Key: "$group", Value: bson.D{
				{Key: "_id", Value: nil},
				{Key: "max_epoch", Value: bson.D{{Key: "$max", Value: bson.D{{Key: "$ifNull", Value: bson.A{"$epoch", int64(0)}}}}}},
			}}},
		}
		cur, err := s.entries().Aggregate(ctx, pipeline)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("failed to get latest context epoch: %w", err)
		}
		defer cur.Close(ctx)
		var rows []struct {
			MaxEpoch *int64 `bson:"max_epoch"`
		}
		if err := cur.All(ctx, &rows); err != nil {
			return nil, nil, nil, fmt.Errorf("failed to decode latest context epoch: %w", err)
		}
		if len(rows) == 0 || rows[0].MaxEpoch == nil {
			return []entryDoc{}, nil, nil, nil
		}
		addMongoEpochFilter(base, *rows[0].MaxEpoch)
	}
	if fromSeq != nil {
		addMongoSeqFromBound(base, *fromSeq)
	}
	if createdAtFilter != nil {
		addMongoCreatedAtFilter(base, createdAtFilter)
	}
	return s.boundedDocsFromBase(ctx, base, fromSeq, afterEntryID, beforeEntryID, tail, limit, "bounded group context scan failed")
}

func (s *MongoStore) boundedGroupChannelDocs(ctx context.Context, groupID string, channel model.Channel, clientID *string, fromSeq *uint32, upToEntryID, afterEntryID, beforeEntryID *string, tail bool, limit int, createdAtFilter *registrystore.CreatedAtFilter) ([]entryDoc, *string, *string, error) {
	if limit <= 0 || limit > config.MaxPageSizeFromContext(ctx) {
		return nil, nil, nil, &registrystore.BadRequestError{Message: fmt.Sprintf("limit must be between 1 and %d", config.MaxPageSizeFromContext(ctx))}
	}
	base := bson.M{
		"conversation_group_id": groupID,
		"channel":               string(channel),
	}
	if clientID != nil {
		base["client_id"] = *clientID
	}
	if upToEntryID != nil && *upToEntryID != "" {
		upTo, ok, err := s.visibleHistoryDocByID(ctx, bson.M{"conversation_group_id": groupID}, *upToEntryID)
		if err != nil {
			return nil, nil, nil, err
		}
		if !ok {
			return nil, nil, nil, &registrystore.NotFoundError{Resource: "entry", ID: *upToEntryID}
		}
		addMongoEntryBeforeBound(base, mongoEntryAtOrBeforeBound(upTo))
	}
	if fromSeq != nil {
		addMongoSeqFromBound(base, *fromSeq)
	}
	if createdAtFilter != nil {
		addMongoCreatedAtFilter(base, createdAtFilter)
	}
	return s.boundedDocsFromBase(ctx, base, fromSeq, afterEntryID, beforeEntryID, tail, limit, "bounded group channel scan failed")
}

func (s *MongoStore) boundedGroupAllChannelDocs(ctx context.Context, groupID string, clientID *string, suppressScopedWithoutClient bool, epochFilter *registrystore.MemoryEpochFilter, fromSeq *uint32, upToEntryID, afterEntryID, beforeEntryID *string, tail bool, limit int, createdAtFilter *registrystore.CreatedAtFilter) ([]entryDoc, *string, *string, error) {
	if limit <= 0 || limit > config.MaxPageSizeFromContext(ctx) {
		return nil, nil, nil, &registrystore.BadRequestError{Message: fmt.Sprintf("limit must be between 1 and %d", config.MaxPageSizeFromContext(ctx))}
	}
	base := bson.M{"conversation_group_id": groupID}
	addMongoAllChannelScope(base, clientID, suppressScopedWithoutClient)
	if upToEntryID != nil && *upToEntryID != "" {
		upTo, ok, err := s.visibleHistoryDocByID(ctx, bson.M{"conversation_group_id": groupID}, *upToEntryID)
		if err != nil {
			return nil, nil, nil, err
		}
		if !ok {
			return nil, nil, nil, &registrystore.NotFoundError{Resource: "entry", ID: *upToEntryID}
		}
		addMongoEntryBeforeBound(base, mongoEntryAtOrBeforeBound(upTo))
	}
	base, err := s.applyMongoEpochFilterToBase(ctx, base, epochFilter)
	if err != nil {
		return nil, nil, nil, err
	}
	if fromSeq != nil {
		addMongoSeqFromBound(base, *fromSeq)
	}
	if createdAtFilter != nil {
		addMongoCreatedAtFilter(base, createdAtFilter)
	}
	return s.boundedDocsFromBase(ctx, base, fromSeq, afterEntryID, beforeEntryID, tail, limit, "bounded group all-channel scan failed")
}

func (s *MongoStore) boundedGroupHistoryDocs(ctx context.Context, groupID string, fromSeq *uint32, upToEntryID, afterEntryID, beforeEntryID *string, tail bool, limit int, createdAtFilter *registrystore.CreatedAtFilter) ([]entryDoc, *string, *string, error) {
	if limit <= 0 || limit > config.MaxPageSizeFromContext(ctx) {
		return nil, nil, nil, &registrystore.BadRequestError{Message: fmt.Sprintf("limit must be between 1 and %d", config.MaxPageSizeFromContext(ctx))}
	}
	base := bson.M{
		"conversation_group_id": groupID,
		"channel":               string(model.ChannelHistory),
	}
	if upToEntryID != nil && *upToEntryID != "" {
		upTo, ok, err := s.visibleHistoryDocByID(ctx, bson.M{"conversation_group_id": groupID}, *upToEntryID)
		if err != nil {
			return nil, nil, nil, err
		}
		if !ok {
			return nil, nil, nil, &registrystore.NotFoundError{Resource: "entry", ID: *upToEntryID}
		}
		addMongoEntryBeforeBound(base, mongoEntryAtOrBeforeBound(upTo))
	}
	if fromSeq != nil {
		addMongoSeqFromBound(base, *fromSeq)
	}
	if createdAtFilter != nil {
		addMongoCreatedAtFilter(base, createdAtFilter)
	}

	if tail || beforeEntryID != nil {
		filter := cloneBsonM(base)
		if beforeEntryID != nil {
			anchor, ok, err := s.visibleHistoryDocByID(ctx, base, *beforeEntryID)
			if err != nil {
				return nil, nil, nil, err
			}
			if !ok {
				return nil, nil, nil, s.mongoCursorEntryError(ctx, "beforeCursor", *beforeEntryID)
			}
			if fromSeq != nil {
				addMongoEntryBeforeBound(filter, mongoSeqBeforeBound(anchor))
			} else {
				addMongoEntryBeforeBound(filter, mongoEntryBeforeBound(anchor))
			}
		}
		sortSpec := bson.D{{Key: "created_at", Value: -1}, {Key: "seq", Value: -1}, {Key: "_id", Value: -1}}
		if fromSeq != nil {
			sortSpec = bson.D{{Key: "seq", Value: -1}, {Key: "_id", Value: -1}}
		}
		cur, err := s.entries().Find(ctx, filter, options.Find().SetSort(sortSpec).SetLimit(int64(limit+1)))
		if err != nil {
			return nil, nil, nil, fmt.Errorf("bounded group history scan failed: %w", err)
		}
		var docs []entryDoc
		if err := cur.All(ctx, &docs); err != nil {
			return nil, nil, nil, fmt.Errorf("bounded group history decode failed: %w", err)
		}
		for lo, hi := 0, len(docs)-1; lo < hi; lo, hi = lo+1, hi-1 {
			docs[lo], docs[hi] = docs[hi], docs[lo]
		}
		hasMore := len(docs) > limit
		if hasMore {
			docs = docs[1:]
			c := docs[0].ID
			beforeCursor := &c
			var afterCursor *string
			if beforeEntryID != nil && len(docs) > 0 {
				ac := docs[len(docs)-1].ID
				afterCursor = &ac
			}
			return docs, afterCursor, beforeCursor, nil
		}
		var afterCursor *string
		if beforeEntryID != nil && len(docs) > 0 {
			c := docs[len(docs)-1].ID
			afterCursor = &c
		}
		return docs, afterCursor, nil, nil
	}

	filter := cloneBsonM(base)
	if afterEntryID != nil {
		anchor, ok, err := s.visibleHistoryDocByID(ctx, base, *afterEntryID)
		if err != nil {
			return nil, nil, nil, err
		}
		if !ok {
			return nil, nil, nil, s.mongoCursorEntryError(ctx, "afterCursor", *afterEntryID)
		}
		if fromSeq != nil {
			addMongoEntryAfterBound(filter, mongoSeqAfterBound(anchor))
		} else {
			addMongoEntryAfterBound(filter, mongoEntryAfterBound(anchor))
		}
	}
	sortSpec := defaultEntryDocSort()
	if fromSeq != nil {
		sortSpec = bson.D{{Key: "seq", Value: 1}, {Key: "_id", Value: 1}}
	}
	cur, err := s.entries().Find(ctx, filter, options.Find().SetSort(sortSpec).SetLimit(int64(limit+1)))
	if err != nil {
		return nil, nil, nil, fmt.Errorf("bounded group history scan failed: %w", err)
	}
	var docs []entryDoc
	if err := cur.All(ctx, &docs); err != nil {
		return nil, nil, nil, fmt.Errorf("bounded group history decode failed: %w", err)
	}
	hasMore := len(docs) > limit
	if hasMore {
		docs = docs[:limit]
		afterCursor := docs[len(docs)-1].ID
		var beforeCursor *string
		if afterEntryID != nil && len(docs) > 0 {
			bc := docs[0].ID
			beforeCursor = &bc
		}
		return docs, &afterCursor, beforeCursor, nil
	}
	var beforeCursor *string
	if afterEntryID != nil && len(docs) > 0 {
		c := docs[0].ID
		beforeCursor = &c
	}
	return docs, nil, beforeCursor, nil
}

func entryDocOrderLess(left, right entryDoc) bool {
	if !left.CreatedAt.Equal(right.CreatedAt) {
		return left.CreatedAt.Before(right.CreatedAt)
	}
	if left.Seq == nil || right.Seq == nil {
		if left.Seq == nil && right.Seq != nil {
			return true
		}
		if left.Seq != nil && right.Seq == nil {
			return false
		}
	} else if *left.Seq != *right.Seq {
		return *left.Seq < *right.Seq
	}
	return left.ID < right.ID
}

func (s *MongoStore) entryDocOrderKey(ctx context.Context, entryID string) (entryDoc, error) {
	var doc entryDoc
	err := s.entries().FindOne(ctx, bson.M{"_id": entryID}).Decode(&doc)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return entryDoc{}, &registrystore.NotFoundError{Resource: "entry", ID: entryID}
	}
	if err != nil {
		return entryDoc{}, err
	}
	return doc, nil
}

func mongoEntryBeforeBound(bound entryDoc) bson.A {
	conditions := bson.A{
		bson.M{"created_at": bson.M{"$lt": bound.CreatedAt}},
	}
	if bound.Seq == nil {
		return append(conditions, bson.M{
			"created_at": bound.CreatedAt,
			"seq":        nil,
			"_id":        bson.M{"$lt": bound.ID},
		})
	}
	return append(conditions,
		bson.M{"created_at": bound.CreatedAt, "seq": nil},
		bson.M{"created_at": bound.CreatedAt, "seq": bson.M{"$lt": *bound.Seq}},
		bson.M{"created_at": bound.CreatedAt, "seq": *bound.Seq, "_id": bson.M{"$lt": bound.ID}},
	)
}

func mongoEntryAtOrBeforeBound(bound entryDoc) bson.A {
	conditions := bson.A{
		bson.M{"created_at": bson.M{"$lt": bound.CreatedAt}},
	}
	if bound.Seq == nil {
		return append(conditions, bson.M{
			"created_at": bound.CreatedAt,
			"seq":        nil,
			"_id":        bson.M{"$lte": bound.ID},
		})
	}
	return append(conditions,
		bson.M{"created_at": bound.CreatedAt, "seq": nil},
		bson.M{"created_at": bound.CreatedAt, "seq": bson.M{"$lt": *bound.Seq}},
		bson.M{"created_at": bound.CreatedAt, "seq": *bound.Seq, "_id": bson.M{"$lte": bound.ID}},
	)
}

func addMongoEntryBeforeBound(filter bson.M, bound bson.A) {
	if existingAnd, ok := filter["$and"].(bson.A); ok {
		filter["$and"] = append(existingAnd, bson.M{"$or": bound})
		return
	}
	if existing, ok := filter["$or"]; ok {
		filter["$and"] = bson.A{bson.M{"$or": existing}, bson.M{"$or": bound}}
		delete(filter, "$or")
		return
	}
	filter["$or"] = bound
}

// fetchLatestMemoryEntries returns the latest-epoch context entries for the given
// conversation and clientID, using MemoryEntriesCache as a read-through layer.
func (s *MongoStore) fetchLatestMemoryEntries(ctx context.Context, conv convDoc, ancestry []forkAncestorDoc, clientID, agentID string) ([]model.Entry, error) {
	convID := string(conv.ID)
	cacheKey := scopedAgentCacheKey(clientID, agentID)
	if s.entriesCache != nil && s.entriesCache.Available() {
		cached, err := s.entriesCache.Get(ctx, convID, cacheKey)
		if err == nil && cached != nil {
			if security.CacheHitsTotal != nil {
				security.CacheHitsTotal.Inc()
			}
			return cached.Entries, nil
		}
	}

	docs, err := s.listLatestVisibleContextDocs(ctx, conv, ancestry, clientID)
	if err != nil {
		return nil, err
	}

	entries := make([]model.Entry, len(docs))
	for i, d := range docs {
		entries[i] = s.entryDocToModel(d)
	}

	if s.entriesCache != nil && s.entriesCache.Available() {
		if security.CacheMissesTotal != nil {
			security.CacheMissesTotal.Inc()
		}
		if len(entries) > 0 {
			var epoch *int64
			for i := range entries {
				if entries[i].Epoch != nil && (epoch == nil || *entries[i].Epoch > *epoch) {
					epoch = entries[i].Epoch
				}
			}
			if serr := s.entriesCache.Set(ctx, convID, cacheKey, registrycache.CachedMemoryEntries{Entries: entries, Epoch: epoch}, 0); serr != nil {
				log.Warn("entries cache set error", "err", serr)
			}
		}
	}
	return entries, nil
}

// warmEntriesCache re-fetches the latest context entries from the DB and updates the cache.
// Called after a successful SyncAgentEntry write to keep the cache warm.
func (s *MongoStore) warmEntriesCache(ctx context.Context, conv convDoc, ancestry []forkAncestorDoc, clientID, agentID string) {
	if s.entriesCache == nil || !s.entriesCache.Available() {
		return
	}
	convID := string(conv.ID)
	cacheKey := scopedAgentCacheKey(clientID, agentID)
	docs, err := s.listLatestVisibleContextDocs(ctx, conv, ancestry, clientID)
	if err != nil {
		log.Warn("warmEntriesCache: failed to list entries", "err", err)
		return
	}
	entries := make([]model.Entry, len(docs))
	for i, d := range docs {
		entries[i] = s.entryDocToModel(d)
	}
	if len(entries) == 0 {
		if rerr := s.entriesCache.Remove(ctx, convID, cacheKey); rerr != nil {
			log.Warn("warmEntriesCache: cache remove error", "err", rerr)
		}
		return
	}
	var epoch *int64
	for i := range entries {
		if entries[i].Epoch != nil && (epoch == nil || *entries[i].Epoch > *epoch) {
			epoch = entries[i].Epoch
		}
	}
	if serr := s.entriesCache.Set(ctx, convID, cacheKey, registrycache.CachedMemoryEntries{Entries: entries, Epoch: epoch}, 0); serr != nil {
		log.Warn("warmEntriesCache: cache set error", "err", serr)
	}
}

// flattenMemoryContentEntries flattens model.Entry content for comparison in SyncAgentEntry.
func flattenMemoryContentEntries(s *MongoStore, entries []model.Entry) ([]any, error) {
	result := make([]any, 0)
	for _, entry := range entries {
		content, err := s.decryptEntryContent(entry.ID.String(), entry.Content)
		if err != nil {
			return nil, fmt.Errorf("failed to decrypt entry content: %w", err)
		}
		result = append(result, parseContentArray(content)...)
	}
	return result, nil
}

func parseContentArray(raw []byte) []any {
	raw = []byte(strings.TrimSpace(string(raw)))
	if len(raw) == 0 {
		return []any{}
	}
	var list []any
	if err := json.Unmarshal(raw, &list); err == nil {
		return list
	}
	var obj any
	if err := json.Unmarshal(raw, &obj); err == nil {
		return []any{obj}
	}
	return []any{raw}
}

func marshalContentArray(content []any) json.RawMessage {
	b, err := json.Marshal(content)
	if err != nil {
		return json.RawMessage("[]")
	}
	return b
}

func isPrefixContent(existing, incoming []any) bool {
	if len(existing) > len(incoming) {
		return false
	}
	for i := range existing {
		if !reflect.DeepEqual(existing[i], incoming[i]) {
			return false
		}
	}
	return true
}

// filterEntryDocsByFromSeq filters docs to those with seq >= fromSeq and sorts by seq ASC.
// Docs without a seq (nil) are excluded.
func filterEntryDocsByFromSeq(entries []entryDoc, fromSeq uint32) []entryDoc {
	filtered := make([]entryDoc, 0, len(entries))
	for _, e := range entries {
		if e.Seq != nil && *e.Seq >= fromSeq {
			filtered = append(filtered, e)
		}
	}
	sort.Slice(filtered, func(i, j int) bool {
		return *filtered[i].Seq < *filtered[j].Seq
	})
	return filtered
}

// paginateEntryDocsBi applies bidirectional pagination to an ascending []entryDoc slice.
// Returns (page, afterCursor, beforeCursor, err).
func paginateEntryDocsBi(entries []entryDoc, afterEntryID *string, beforeEntryID *string, tail bool, limit int) ([]entryDoc, *string, *string, error) {
	if limit <= 0 {
		limit = 50
	}
	n := len(entries)
	if n == 0 {
		return []entryDoc{}, nil, nil, nil
	}
	if tail {
		start := n - limit
		if start < 0 {
			start = 0
		}
		page := entries[start:]
		var beforeCursor *string
		if start > 0 {
			c := entries[start].ID
			beforeCursor = &c
		}
		return page, nil, beforeCursor, nil
	}
	if beforeEntryID != nil {
		anchorIdx := -1
		for i, e := range entries {
			if e.ID == *beforeEntryID {
				anchorIdx = i
				break
			}
		}
		if anchorIdx < 0 {
			return nil, nil, nil, fmt.Errorf("beforeCursor entry not found in visible results")
		}
		end := anchorIdx
		start := end - limit
		if start < 0 {
			start = 0
		}
		page := entries[start:end]
		if len(page) == 0 {
			return []entryDoc{}, nil, nil, nil
		}
		var beforeCursor *string
		if start > 0 {
			c := entries[start].ID
			beforeCursor = &c
		}
		var afterCursor *string
		if anchorIdx < n {
			c := entries[end-1].ID
			afterCursor = &c
		}
		return page, afterCursor, beforeCursor, nil
	}
	// Forward pagination.
	start := 0
	if afterEntryID != nil {
		for i, e := range entries {
			if e.ID == *afterEntryID {
				start = i + 1
				break
			}
		}
	}
	if start >= n {
		return []entryDoc{}, nil, nil, nil
	}
	end := start + limit
	if end > n {
		end = n
	}
	page := entries[start:end]
	var afterCursor *string
	if end < n && len(page) > 0 {
		c := page[len(page)-1].ID
		afterCursor = &c
	}
	var beforeCursor *string
	if start > 0 && len(page) > 0 {
		c := page[0].ID
		beforeCursor = &c
	}
	return page, afterCursor, beforeCursor, nil
}

// lookupConversationTitle fetches and decrypts a conversation's title by ID.
func (s *MongoStore) lookupConversationTitle(ctx context.Context, conversationID string) *string {
	var doc convDoc
	err := s.conversations().FindOne(ctx, bson.M{"_id": conversationID}).Decode(&doc)
	if err != nil || len(doc.Title) == 0 {
		return nil
	}
	title, err := s.decryptConversationTitle(doc.ID, doc.Title)
	if err != nil {
		log.Warn("decrypt conversation title failed", "conversationID", conversationID, "error", err)
		return nil
	}
	return &title
}

// extractHighlight returns a truncated preview of indexed content (max 200 chars).
func extractHighlight(text string) string {
	const maxLength = 200
	if len(text) <= maxLength {
		return text
	}
	return text[:maxLength] + "..."
}

// --- Conversion helpers ---

func (s *MongoStore) entryDocToModel(d entryDoc) model.Entry {
	return model.Entry{
		AppendBatch:         d.AppendBatch,
		AppendBatchComplete: d.AppendBatchComplete,
		ID:                  strToUUID(d.ID),
		ConversationID:      string(d.ConversationID),
		ConversationGroupID: strToUUID(d.ConversationGroupID),
		UserID:              d.UserID,
		ClientID:            d.ClientID,
		AgentID:             d.AgentID,
		Channel:             model.Channel(d.Channel),
		Epoch:               d.Epoch,
		Seq:                 d.Seq,
		ContentType:         d.ContentType,
		Content:             d.Content,
		IndexedContent:      d.IndexedContent,
		IndexedAt:           d.IndexedAt,
		CreatedAt:           d.CreatedAt,
	}
}

func (s *MongoStore) removePartiallyAppendedEntries(ctx context.Context, entries []model.Entry) error {
	if len(entries) == 0 {
		return nil
	}
	ids := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.ID != uuid.Nil {
			ids = append(ids, uuidToStr(entry.ID))
		}
	}
	if len(ids) == 0 {
		return nil
	}
	if _, err := s.entries().DeleteMany(ctx, bson.M{"_id": bson.M{"$in": ids}}); err != nil {
		return fmt.Errorf("failed to roll back partially appended entries after duplicate sequence conflict: %w", err)
	}
	return nil
}

func (s *MongoStore) entryDocToModelWithContent(d entryDoc) (model.Entry, error) {
	entry := s.entryDocToModel(d)
	content, err := s.decryptEntryContent(d.ID, d.Content)
	if err != nil {
		return model.Entry{}, fmt.Errorf("failed to decrypt entry content: %w", err)
	}
	entry.Content = content
	return entry, nil
}

func (s *MongoStore) entryDocsToModelsWithContent(docs []entryDoc) ([]model.Entry, error) {
	entries := make([]model.Entry, len(docs))
	for i, doc := range docs {
		entry, err := s.entryDocToModelWithContent(doc)
		if err != nil {
			return nil, err
		}
		entries[i] = entry
	}
	return entries, nil
}

func (s *MongoStore) attachmentDocToModel(d attachmentDoc) model.Attachment {
	a := model.Attachment{
		ID:          strToUUID(d.ID),
		StorageKey:  d.StorageKey,
		Filename:    d.Filename,
		ContentType: d.ContentType,
		Size:        d.Size,
		SHA256:      d.SHA256,
		UserID:      d.UserID,
		Status:      d.Status,
		SourceURL:   d.SourceURL,
		ExpiresAt:   d.ExpiresAt,
		CreatedAt:   d.CreatedAt,
		ArchivedAt:  d.ArchivedAt,
	}
	a.EntryID = ptrStrToUUID(d.EntryID)
	a.AttemptID = ptrStrToUUID(d.AttemptID)
	return a
}
