//go:build !nopostgresql

package postgres

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/charmbracelet/log"
	"github.com/chirino/memory-service/internal/config"
	"github.com/chirino/memory-service/internal/dataencryption"
	"github.com/chirino/memory-service/internal/episodic"
	episodicqdrant "github.com/chirino/memory-service/internal/plugin/store/episodicqdrant"
	"github.com/chirino/memory-service/internal/postgresdb"
	registryepisodic "github.com/chirino/memory-service/internal/registry/episodic"
	registrystore "github.com/chirino/memory-service/internal/registry/store"
	internaltracing "github.com/chirino/memory-service/internal/tracing"
	"github.com/google/uuid"
	pgvec "github.com/pgvector/pgvector-go"
	"gorm.io/gorm"
	"gorm.io/plugin/opentelemetry/tracing"
)

func init() {
	registryepisodic.Register(registryepisodic.Plugin{
		Name: "postgres",
		Loader: func(ctx context.Context) (registryepisodic.EpisodicStore, error) {
			cfg := config.FromContext(ctx)
			db, err := postgresdb.Open(cfg.DBURL, &gorm.Config{})
			if err != nil {
				return nil, fmt.Errorf("episodic store: failed to connect to postgres: %w", err)
			}
			tp := internaltracing.ProviderFromContextOrNoop(ctx)
			if err := db.Use(tracing.NewPlugin(
				tracing.WithTracerProvider(tp),
				tracing.WithoutMetrics(),
				tracing.WithoutQueryVariables(),
			)); err != nil {
				return nil, fmt.Errorf("episodic store: register otelgorm plugin: %w", err)
			}
			sqlDB, err := db.DB()
			if err != nil {
				return nil, err
			}
			sqlDB.SetMaxOpenConns(cfg.DBMaxOpenConns)
			sqlDB.SetMaxIdleConns(cfg.DBMaxIdleConns)

			ps := &PostgresStore{db: db, cfg: cfg}
			if !cfg.EncryptionDBDisabled {
				ps.enc = dataencryption.FromContext(ctx)
			}
			store := &postgresEpisodicStore{db: db, s: ps}
			if strings.EqualFold(strings.TrimSpace(cfg.VectorType), "qdrant") {
				client, qErr := episodicqdrant.New(cfg, internaltracing.ProviderFromContext(ctx), internaltracing.OutboundPropagatorFromContext(ctx))
				if qErr != nil {
					log.Warn("Episodic qdrant unavailable; falling back to local vector backend", "err", qErr)
				} else {
					store.qdrant = client
				}
			}
			return store, nil
		},
	})
}

// postgresEpisodicStore implements registryepisodic.EpisodicStore using GORM + PostgreSQL.
type postgresEpisodicStore struct {
	db                    *gorm.DB
	s                     *PostgresStore // for encrypt/decrypt helpers
	qdrant                *episodicqdrant.Client
	putAfterRevisionCheck func() // test-only synchronization hook: fires after the ExpectedRevision / ExpectedRevisionID / CreateOnly checks, before the archive
	putAfterAdvisoryLock  func() // test-only synchronization hook: fires after advisory lock is acquired
}

func (e *postgresEpisodicStore) InReadTx(ctx context.Context, fn func(context.Context) error) error {
	return e.s.InReadTx(ctx, fn)
}

func (e *postgresEpisodicStore) InWriteTx(ctx context.Context, fn func(context.Context) error) error {
	return e.s.InWriteTx(ctx, fn)
}

// memoryRow is the GORM-level row for the memories table.
type memoryRow struct {
	ID               uuid.UUID              `gorm:"primaryKey;type:uuid;column:id"`
	Namespace        string                 `gorm:"not null;column:namespace"`
	Key              string                 `gorm:"not null;column:key"`
	ValueEncrypted   []byte                 `gorm:"column:value_encrypted"` // nullable for tombstones
	PolicyAttributes map[string]interface{} `gorm:"type:jsonb;serializer:json;column:policy_attributes"`
	IndexedContent   map[string]string      `gorm:"type:jsonb;serializer:json;column:indexed_content"`
	Kind             int16                  `gorm:"not null;default:0;column:kind"`
	Revision         int64                  `gorm:"not null;default:1;column:revision"`
	DeletedReason    *int16                 `gorm:"column:deleted_reason"`
	CreatedAt        time.Time              `gorm:"not null;column:created_at"`
	ExpiresAt        *time.Time             `gorm:"column:expires_at"`
	ArchivedAt       *time.Time             `gorm:"column:archived_at"`
	IndexedAt        *time.Time             `gorm:"column:indexed_at"`
	MemoryKind       string                 `gorm:"column:memory_kind"` // always non-empty
}

func (memoryRow) TableName() string { return "memories" }

type memoryUsageRow struct {
	Namespace     string    `gorm:"primaryKey;column:namespace"`
	Key           string    `gorm:"primaryKey;column:key"`
	FetchCount    int64     `gorm:"column:fetch_count"`
	LastFetchedAt time.Time `gorm:"column:last_fetched_at"`
}

func (memoryUsageRow) TableName() string { return "memory_usage_stats" }

type adminMemoryCursor struct {
	CreatedAt time.Time `json:"createdAt"`
	ID        string    `json:"id"`
}

type adminOffsetCursor struct {
	Offset int `json:"offset"`
}

func matchesMemoryArchiveFilter(archivedAt *time.Time, deletedReason *int16, archived registryepisodic.ArchiveFilter) bool {
	if archivedAt == nil {
		return archived != registryepisodic.ArchiveFilterOnly
	}
	if deletedReason == nil {
		return false
	}
	switch *deletedReason {
	case 1:
		return archived != registryepisodic.ArchiveFilterExclude
	case 2:
		return false
	default:
		return false
	}
}

func postgresMemoryArchiveWhere(alias string, archived registryepisodic.ArchiveFilter) string {
	switch archived {
	case registryepisodic.ArchiveFilterInclude:
		return fmt.Sprintf("(%s.archived_at IS NULL OR %s.deleted_reason = 1)", alias, alias)
	case registryepisodic.ArchiveFilterOnly:
		return fmt.Sprintf("%s.deleted_reason = 1", alias)
	default:
		return fmt.Sprintf("%s.archived_at IS NULL", alias)
	}
}

func (e *postgresEpisodicStore) encodeNS(ns []string) (string, error) {
	// Pass 0 as maxDepth to skip depth check (checked in handler).
	return episodic.EncodeNamespace(ns, 0)
}

func (e *postgresEpisodicStore) decodeNS(encoded string) ([]string, error) {
	return episodic.DecodeNamespace(encoded)
}

const memoryValueFieldDomain = "memory.value"

func (e *postgresEpisodicStore) encryptMemoryValue(id uuid.UUID, plaintext []byte) ([]byte, error) {
	if e.s.enc == nil || plaintext == nil {
		return plaintext, nil
	}
	return e.s.enc.EncryptField(plaintext, memoryValueFieldDomain, strings.ToLower(id.String()))
}

func (e *postgresEpisodicStore) decryptMemoryValue(id uuid.UUID, ciphertext []byte) ([]byte, error) {
	if e.s.enc == nil || ciphertext == nil {
		return ciphertext, nil
	}
	return e.s.enc.DecryptField(ciphertext, memoryValueFieldDomain, strings.ToLower(id.String()))
}

// LookupMemoryByID is the pre-flight exact-retry check. It looks up a memory row
// by its UUID and compares it against req without performing any write. Called by
// handlers before ResolveKindForWrite so that exact retries bypass kind-writability.
//
// Returns:
//   - (*MemoryWriteResult{ExactRetry: true}, nil): row found, MemoriesMatch is true.
//   - (nil, nil): no row exists for the id — proceed to new-write path.
//   - (nil, *store.NotFoundError): row exists but deleted_reason is 1 or 2.
//   - (nil, *store.MemoryRevisionIDConflictError): namespace/key differ or MemoriesMatch false.
//   - (nil, err): store-level error.
func (e *postgresEpisodicStore) LookupMemoryByID(ctx context.Context, id uuid.UUID, req registryepisodic.PutMemoryRequest) (*registryepisodic.MemoryWriteResult, error) {
	nsEncoded, err := e.encodeNS(req.Namespace)
	if err != nil {
		return nil, err
	}

	var row memoryRow
	result := e.s.dbFor(ctx).
		Where("id = ?", id).
		Limit(1).
		Find(&row)
	if result.Error != nil {
		return nil, fmt.Errorf("lookup memory by id: %w", result.Error)
	}
	if result.RowsAffected == 0 {
		// No row — caller proceeds to new-write path.
		return nil, nil
	}

	// Check namespace and key before decrypting — per the Lead-ruled requirement,
	// namespace/key divergence is returned as a conflict without touching the value.
	if row.Namespace != nsEncoded || row.Key != req.Key {
		return nil, &registrystore.MemoryRevisionIDConflictError{
			ConflictError: &registrystore.ConflictError{
				Message: "memory revision ID already in use with different namespace or key",
				Code:    registrystore.MemoryRevisionAlreadyExistsCode,
			},
			RevisionID: id.String(),
		}
	}

	// Row exists — check deleted_reason.
	if row.DeletedReason != nil {
		dr := *row.DeletedReason
		if dr == 1 || dr == 2 {
			return nil, &registrystore.NotFoundError{Resource: "memory", ID: id.String()}
		}
	}

	// Decrypt and unmarshal the value for MemoriesMatch.
	var value map[string]interface{}
	if len(row.ValueEncrypted) > 0 {
		plain, err := e.decryptMemoryValue(row.ID, row.ValueEncrypted)
		if err != nil {
			return nil, fmt.Errorf("decrypt memory value for lookup: %w", err)
		}
		if err := json.Unmarshal(plain, &value); err != nil {
			return nil, fmt.Errorf("unmarshal memory value for lookup: %w", err)
		}
	}

	existing := registryepisodic.MemoryExistingFields{
		Namespace:  row.Namespace,
		Key:        row.Key,
		Value:      value,
		Index:      row.IndexedContent,
		CreatedAt:  row.CreatedAt,
		ExpiresAt:  row.ExpiresAt,
		MemoryKind: row.MemoryKind,
	}
	if !registryepisodic.MemoriesMatch(existing, req, nsEncoded) {
		return nil, &registrystore.MemoryRevisionIDConflictError{
			ConflictError: &registrystore.ConflictError{
				Message: "memory revision ID already in use with different content",
				Code:    registrystore.MemoryRevisionAlreadyExistsCode,
			},
			RevisionID: id.String(),
		}
	}

	// Exact retry — return stored result with ExactRetry=true.
	ns, err := e.decodeNS(row.Namespace)
	if err != nil {
		return nil, fmt.Errorf("decode namespace: %w", err)
	}
	return &registryepisodic.MemoryWriteResult{
		ID:         row.ID,
		Namespace:  ns,
		Key:        row.Key,
		Attributes: row.PolicyAttributes,
		MemoryKind: row.MemoryKind,
		CreatedAt:  row.CreatedAt,
		ExpiresAt:  row.ExpiresAt,
		Revision:   row.Revision,
		ExactRetry: true,
	}, nil
}

// PutMemory upserts a memory. On update, the previous active row is archived.
// When req.RevisionID is non-nil, an advisory lock on the ID is taken at the
// start of the transaction so that concurrent first-writers serialize correctly
// and the second writer sees the committed row via the post-lock lookup.
func (e *postgresEpisodicStore) PutMemory(ctx context.Context, req registryepisodic.PutMemoryRequest) (*registryepisodic.MemoryWriteResult, error) {
	nsEncoded, err := e.encodeNS(req.Namespace)
	if err != nil {
		return nil, err
	}

	// Use caller-supplied ID when present; otherwise generate one.
	newID := uuid.New()
	if req.RevisionID != nil {
		newID = *req.RevisionID
	}

	// Single UTC-truncated timestamp for both CreatedAt and ExpiresAt so that
	// the first response and any subsequent retry return identical strings.
	now := time.Now().UTC().Truncate(time.Microsecond)

	// Encrypt the value using newID as the AAD (consistent with the caller-supplied UUID).
	valueJSON, err := json.Marshal(req.Value)
	if err != nil {
		return nil, fmt.Errorf("marshal value: %w", err)
	}
	valueEnc, err := e.encryptMemoryValue(newID, valueJSON)
	if err != nil {
		return nil, fmt.Errorf("encrypt value: %w", err)
	}

	var expiresAt *time.Time
	if req.TTLSeconds > 0 {
		t := now.Add(time.Duration(req.TTLSeconds) * time.Second)
		expiresAt = &t
	}

	indexedContent := req.Index
	if indexedContent == nil {
		indexedContent = map[string]string{}
	}

	var kind int16
	revision := int64(1)
	// Use the scoped write handle so this inner transaction shares the outer scope.
	scopedDB, dbErr := e.s.writeDBFor(ctx, "put memory")
	if dbErr != nil {
		return nil, dbErr
	}
	err = scopedDB.Transaction(func(tx *gorm.DB) error {
		// When a caller-supplied RevisionID is set, take an advisory transaction lock
		// so concurrent first-writers serialize. The lock key is slot 2 (slots 0 and 1
		// are used by conversation groups). The lock is released automatically at
		// commit or rollback of this transaction.
		if req.RevisionID != nil {
			if err := tx.Exec("SELECT pg_advisory_xact_lock(hashtextextended(?, 2))", newID.String()).Error; err != nil {
				return fmt.Errorf("advisory lock: %w", err)
			}
			if e.putAfterAdvisoryLock != nil {
				e.putAfterAdvisoryLock()
			}
			// In-transaction lookup: after the advisory lock the second concurrent writer
			// sees the row committed by the first writer and can return ExactRetry=true.
			var existing []memoryRow
			if err := tx.Where("id = ?", newID).Limit(1).Find(&existing).Error; err != nil {
				return fmt.Errorf("in-tx lookup by id: %w", err)
			}
			if len(existing) > 0 {
				row := existing[0]
				// Namespace/key check before decryption.
				if row.Namespace != nsEncoded || row.Key != req.Key {
					return &registrystore.MemoryRevisionIDConflictError{
						ConflictError: &registrystore.ConflictError{
							Message: "memory revision ID already in use with different namespace or key",
							Code:    registrystore.MemoryRevisionAlreadyExistsCode,
						},
						RevisionID: newID.String(),
					}
				}
				// deleted_reason check.
				if row.DeletedReason != nil {
					dr := *row.DeletedReason
					if dr == 1 || dr == 2 {
						return &registrystore.NotFoundError{Resource: "memory", ID: newID.String()}
					}
				}
				// Decrypt and match.
				var value map[string]interface{}
				if len(row.ValueEncrypted) > 0 {
					plain, err := e.decryptMemoryValue(row.ID, row.ValueEncrypted)
					if err != nil {
						return fmt.Errorf("decrypt memory value (in-tx lookup): %w", err)
					}
					if err := json.Unmarshal(plain, &value); err != nil {
						return fmt.Errorf("unmarshal memory value (in-tx lookup): %w", err)
					}
				}
				ef := registryepisodic.MemoryExistingFields{
					Namespace:  row.Namespace,
					Key:        row.Key,
					Value:      value,
					Index:      row.IndexedContent,
					CreatedAt:  row.CreatedAt,
					ExpiresAt:  row.ExpiresAt,
					MemoryKind: row.MemoryKind,
				}
				if !registryepisodic.MemoriesMatch(ef, req, nsEncoded) {
					return &registrystore.MemoryRevisionIDConflictError{
						ConflictError: &registrystore.ConflictError{
							Message: "memory revision ID already in use with different content",
							Code:    registrystore.MemoryRevisionAlreadyExistsCode,
						},
						RevisionID: newID.String(),
					}
				}
				// Exact retry — signal the caller via the sentinel. The caller calls
				// LookupMemoryByID outside the transaction to build the full result.
				return errExactRetrySignal
			}
		}

		// Step 3 — idempotency mode checks (only reached when RevisionID is set and
		// no row was found, or when RevisionID is nil).
		var active []memoryRow
		if err := tx.Raw(`
			SELECT *
			FROM memories
			WHERE namespace = ? AND key = ? AND archived_at IS NULL
			ORDER BY created_at DESC, id DESC
			LIMIT 1`,
			nsEncoded, req.Key,
		).Scan(&active).Error; err != nil {
			return fmt.Errorf("load active row: %w", err)
		}

		// create-only check: fail if an active row already exists.
		if req.CreateOnly {
			if len(active) > 0 {
				return &registryepisodic.CreateOnlyConflictError{}
			}
		}

		// expected-active-revision-ID check: active row ID must match.
		if req.ExpectedRevisionID != nil {
			if len(active) == 0 || active[0].ID != *req.ExpectedRevisionID {
				var actualID string
				if len(active) > 0 {
					actualID = active[0].ID.String()
				}
				return &registrystore.ExpectedActiveRevisionIDMismatchError{
					ConflictError: &registrystore.ConflictError{
						Message: "active revision ID does not match expected_revision_id",
						Code:    registrystore.ExpectedActiveRevisionIDMismatchCode,
					},
					ExpectedID: req.ExpectedRevisionID.String(),
					ActualID:   actualID,
				}
			}
		}

		if req.ExpectedRevision != nil {
			if len(active) == 0 || active[0].Revision != *req.ExpectedRevision {
				return registryepisodic.ErrMemoryRevisionConflict
			}
		}
		if expected := req.AuthorizedPredecessor; expected != nil {
			if !expected.Exists {
				if len(active) != 0 {
					return registryepisodic.ErrMemoryRevisionConflict
				}
			} else if len(active) != 1 || active[0].ID != expected.ID || active[0].Revision != expected.Revision {
				return registryepisodic.ErrMemoryRevisionConflict
			}
		}
		predecessor := req.AuthorizedPredecessor
		// boundByExpectedRevisionID is true whenever the caller supplied
		// expected_revision_id, whether the archive is bound by it or by an
		// AuthorizedPredecessor, so a raced zero-row archive maps to the same
		// expected-revision-ID mismatch as the check above rather than the bare
		// revision conflict.
		boundByExpectedRevisionID := req.ExpectedRevisionID != nil
		if predecessor == nil && (req.ExpectedRevision != nil || req.ExpectedRevisionID != nil) {
			// Bind the later archive to the exact row whose revision or ID was checked.
			// Under READ COMMITTED a namespace/key-only update could otherwise
			// archive a concurrently committed replacement.
			predecessor = &registryepisodic.MemoryPredecessorExpectation{
				Exists: true, ID: active[0].ID, Revision: active[0].Revision,
			}
		}
		if (req.ExpectedRevision != nil || req.ExpectedRevisionID != nil || req.CreateOnly) && e.putAfterRevisionCheck != nil {
			e.putAfterRevisionCheck()
		}
		if len(active) > 0 {
			revision = active[0].Revision + 1
		}

		// Soft-delete the current active row for this (namespace, key), if any.
		// Set deleted_reason=0 (superseded by update) and reset indexed_at so the indexer
		// removes the old vector entry.
		deletedReason := int16(0)
		var result *gorm.DB
		switch expected := predecessor; {
		case req.CreateOnly:
			// Create-only never archives: an active row seen here would already have
			// returned CreateOnlyConflictError, and one committed since is rejected
			// atomically by memories_active_idx at the insert below.
			result = tx
		case expected != nil && !expected.Exists:
			result = tx
		case expected != nil:
			result = tx.Exec(`
				UPDATE memories
				SET archived_at = ?, indexed_at = NULL, deleted_reason = ?, revision = revision + 1
				WHERE id = ? AND revision = ? AND archived_at IS NULL`,
				now, deletedReason, expected.ID, expected.Revision,
			)
		default:
			result = tx.Exec(`
				UPDATE memories
				SET archived_at = ?, indexed_at = NULL, deleted_reason = ?, revision = revision + 1
				WHERE namespace = ? AND key = ? AND archived_at IS NULL`,
				now, deletedReason, nsEncoded, req.Key,
			)
		}
		if result.Error != nil {
			return fmt.Errorf("archive previous row: %w", result.Error)
		}
		if predecessor != nil && predecessor.Exists && result.RowsAffected != 1 {
			if boundByExpectedRevisionID {
				// The row validated against expected_revision_id was replaced between the
				// check and the archive. Report the current active ID, as the check does.
				var actualID string
				var current []memoryRow
				if err := tx.Raw(`
					SELECT *
					FROM memories
					WHERE namespace = ? AND key = ? AND archived_at IS NULL
					ORDER BY created_at DESC, id DESC
					LIMIT 1`,
					nsEncoded, req.Key,
				).Scan(&current).Error; err != nil {
					return fmt.Errorf("reload active row: %w", err)
				}
				if len(current) > 0 {
					actualID = current[0].ID.String()
				}
				return &registrystore.ExpectedActiveRevisionIDMismatchError{
					ConflictError: &registrystore.ConflictError{
						Message: "active revision ID does not match expected_revision_id",
						Code:    registrystore.ExpectedActiveRevisionIDMismatchCode,
					},
					ExpectedID: req.ExpectedRevisionID.String(),
					ActualID:   actualID,
				}
			}
			return registryepisodic.ErrMemoryRevisionConflict
		}
		// kind=0 (add) if no previous row existed, kind=1 (update) if one was archived.
		if result.RowsAffected > 0 {
			kind = 1
		}

		// Insert the new row. MemoryKind must be non-empty (resolved before PutMemory is called).
		if req.MemoryKind == "" {
			return fmt.Errorf("internal error: MemoryKind must be resolved before PutMemory")
		}
		row := memoryRow{
			ID:               newID,
			Namespace:        nsEncoded,
			Key:              req.Key,
			ValueEncrypted:   valueEnc,
			PolicyAttributes: req.PolicyAttributes,
			IndexedContent:   indexedContent,
			Kind:             kind,
			Revision:         revision,
			CreatedAt:        now,
			ExpiresAt:        expiresAt,
			MemoryKind:       req.MemoryKind,
			// IndexedAt NULL = pending vector sync
		}
		if err := tx.Create(&row).Error; err != nil {
			if pgErr, ok := pgUniqueViolation(err); ok {
				// A create-only write that loses the race for the active (namespace, key)
				// slot is a create-only conflict; any other unique violation stays the
				// bare revision conflict.
				if req.CreateOnly && pgErr.ConstraintName == "memories_active_idx" {
					return &registryepisodic.CreateOnlyConflictError{}
				}
				return registryepisodic.ErrMemoryRevisionConflict
			}
			return err
		}
		return nil
	})
	if err != nil {
		if errors.Is(err, errExactRetrySignal) {
			// The in-transaction lookup found an exact retry. Look up the stored row
			// outside the transaction (transaction already committed by the first writer)
			// to build the result. We re-use LookupMemoryByID for this.
			retryResult, lookupErr := e.LookupMemoryByID(ctx, newID, req)
			if lookupErr != nil {
				return nil, lookupErr
			}
			if retryResult == nil {
				// Should not happen — row was present inside the transaction.
				return nil, fmt.Errorf("exact retry row disappeared after commit")
			}
			return retryResult, nil
		}
		return nil, err
	}

	return &registryepisodic.MemoryWriteResult{
		ID:         newID,
		Namespace:  req.Namespace,
		Key:        req.Key,
		Attributes: req.PolicyAttributes,
		MemoryKind: req.MemoryKind,
		CreatedAt:  now,
		ExpiresAt:  expiresAt,
		Revision:   revision,
	}, nil
}

// errExactRetrySignal is a package-private sentinel used to signal an exact-retry
// result from inside a GORM transaction closure. It is never returned to callers.
var errExactRetrySignal = errors.New("exact retry detected inside transaction")

// GetMemoryRowKind returns the canonical kind of the row matching (namespace, key) and archive filter
// without loading the value. Used for pre-authz kind lookup. Uses the scoped transaction handle.
func (e *postgresEpisodicStore) GetMemoryRowKind(ctx context.Context, namespace []string, key string, archived registryepisodic.ArchiveFilter) (string, bool, error) {
	nsEncoded, err := e.encodeNS(namespace)
	if err != nil {
		return "", false, err
	}
	whereClause := "namespace = ? AND key = ? AND " + postgresMemoryArchiveWhere("memories", archived)
	args := []interface{}{nsEncoded, key}
	var kind string
	result := e.s.dbFor(ctx).Raw(
		`SELECT memory_kind FROM memories WHERE `+whereClause+` ORDER BY created_at DESC, id DESC LIMIT 1 FOR UPDATE`,
		args...,
	).Scan(&kind)
	if result.Error != nil {
		return "", false, fmt.Errorf("get memory kind: %w", result.Error)
	}
	if result.RowsAffected == 0 {
		return "", false, nil
	}
	return kind, true, nil
}

func (e *postgresEpisodicStore) GetMemoryPredecessor(ctx context.Context, namespace []string, key string) (*registryepisodic.MemoryPredecessor, error) {
	nsEncoded, err := e.encodeNS(namespace)
	if err != nil {
		return nil, err
	}
	var row struct {
		ID         uuid.UUID `gorm:"column:id"`
		Revision   int64     `gorm:"column:revision"`
		MemoryKind string    `gorm:"column:memory_kind"`
	}
	result := e.s.dbFor(ctx).Raw(`
		SELECT id, revision, memory_kind
		FROM memories
		WHERE namespace = ? AND key = ? AND archived_at IS NULL
		ORDER BY created_at DESC, id DESC
		LIMIT 1`, nsEncoded, key).Scan(&row)
	if result.Error != nil {
		return nil, fmt.Errorf("get memory predecessor: %w", result.Error)
	}
	if result.RowsAffected == 0 {
		return nil, nil
	}
	return &registryepisodic.MemoryPredecessor{ID: row.ID, Revision: row.Revision, MemoryKind: row.MemoryKind}, nil
}

func (e *postgresEpisodicStore) GetMemory(ctx context.Context, namespace []string, key string, archived registryepisodic.ArchiveFilter) (*registryepisodic.MemoryItem, error) {
	nsEncoded, err := e.encodeNS(namespace)
	if err != nil {
		return nil, err
	}

	var rows []memoryRow
	result := e.s.dbFor(ctx).Raw(`
		SELECT *
		FROM memories
		WHERE namespace = ? AND key = ? AND `+postgresMemoryArchiveWhere("memories", archived)+`
		ORDER BY created_at DESC, id DESC
		LIMIT 1`,
		nsEncoded, key,
	).Scan(&rows)
	if result.Error != nil {
		return nil, fmt.Errorf("get memory: %w", result.Error)
	}
	if len(rows) == 0 {
		return nil, nil
	}
	row := rows[0]
	return e.rowToItem(row, namespace)
}

func (e *postgresEpisodicStore) IncrementMemoryLoads(ctx context.Context, keys []registryepisodic.MemoryKey, fetchedAt time.Time) error {
	if len(keys) == 0 {
		return nil
	}

	type usageKey struct {
		namespace string
		key       string
	}

	unique := make(map[string]usageKey, len(keys))
	for _, item := range keys {
		if item.Key == "" {
			continue
		}
		nsEncoded, err := e.encodeNS(item.Namespace)
		if err != nil {
			return err
		}
		k := nsEncoded + "\x00" + item.Key
		if _, ok := unique[k]; ok {
			continue
		}
		unique[k] = usageKey{namespace: nsEncoded, key: item.Key}
	}
	if len(unique) == 0 {
		return nil
	}

	values := make([]string, 0, len(unique))
	args := make([]interface{}, 0, len(unique)*3)
	for _, item := range unique {
		values = append(values, "(?, ?, 1, ?)")
		args = append(args, item.namespace, item.key, fetchedAt)
	}

	query := `
		INSERT INTO memory_usage_stats (namespace, key, fetch_count, last_fetched_at)
		VALUES ` + strings.Join(values, ",") + `
		ON CONFLICT (namespace, key) DO UPDATE
		SET fetch_count = memory_usage_stats.fetch_count + EXCLUDED.fetch_count,
			last_fetched_at = GREATEST(memory_usage_stats.last_fetched_at, EXCLUDED.last_fetched_at)`

	db, dbErr := e.s.writeDBFor(ctx, "increment memory loads")
	if dbErr != nil {
		return dbErr
	}
	return db.Exec(query, args...).Error
}

func (e *postgresEpisodicStore) GetMemoryUsage(ctx context.Context, namespace []string, key string) (*registryepisodic.MemoryUsage, error) {
	nsEncoded, err := e.encodeNS(namespace)
	if err != nil {
		return nil, err
	}

	var row memoryUsageRow
	result := e.s.dbFor(ctx).
		Where("namespace = ? AND key = ?", nsEncoded, key).
		Limit(1).
		Find(&row)
	if result.Error != nil {
		return nil, fmt.Errorf("get memory usage: %w", result.Error)
	}
	if result.RowsAffected == 0 {
		return nil, nil
	}
	return &registryepisodic.MemoryUsage{
		FetchCount:    row.FetchCount,
		LastFetchedAt: row.LastFetchedAt,
	}, nil
}

func (e *postgresEpisodicStore) ListTopMemoryUsage(ctx context.Context, req registryepisodic.ListTopMemoryUsageRequest) ([]registryepisodic.TopMemoryUsageItem, error) {
	limit := req.Limit
	if limit <= 0 {
		limit = 100
	}
	limit = config.ClampPageSize(ctx, limit)

	q := e.s.dbFor(ctx).Table("memory_usage_stats")
	if len(req.Prefix) > 0 {
		nsEncoded, err := e.encodeNS(req.Prefix)
		if err != nil {
			return nil, err
		}
		q = q.Where("namespace = ? OR namespace LIKE ?", nsEncoded, episodic.NamespacePrefixPattern(nsEncoded))
	}

	switch req.Sort {
	case registryepisodic.MemoryUsageSortLastFetchedAt:
		q = q.Order("last_fetched_at DESC, fetch_count DESC")
	default:
		q = q.Order("fetch_count DESC, last_fetched_at DESC")
	}
	q = q.Limit(limit)

	var rows []memoryUsageRow
	if err := q.Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("list top memory usage: %w", err)
	}

	out := make([]registryepisodic.TopMemoryUsageItem, 0, len(rows))
	for _, row := range rows {
		ns, err := e.decodeNS(row.Namespace)
		if err != nil {
			continue
		}
		out = append(out, registryepisodic.TopMemoryUsageItem{
			Namespace: ns,
			Key:       row.Key,
			Usage: registryepisodic.MemoryUsage{
				FetchCount:    row.FetchCount,
				LastFetchedAt: row.LastFetchedAt,
			},
		})
	}
	return out, nil
}

// ArchiveMemory archives the active memory for (namespace, key).
func (e *postgresEpisodicStore) ArchiveMemory(ctx context.Context, namespace []string, key string, expectedRevision *int64) error {
	nsEncoded, err := e.encodeNS(namespace)
	if err != nil {
		return err
	}
	deletedReason := int16(1)
	args := []interface{}{deletedReason, nsEncoded, key}
	where := "namespace = ? AND key = ? AND archived_at IS NULL"
	if expectedRevision != nil {
		where += " AND revision = ?"
		args = append(args, *expectedRevision)
	}
	db, dbErr := e.s.writeDBFor(ctx, "archive memory")
	if dbErr != nil {
		return dbErr
	}
	result := db.Exec(`
		UPDATE memories
		SET archived_at = NOW(), indexed_at = NULL, deleted_reason = ?, revision = revision + 1
		WHERE `+where,
		args...,
	)
	if result.Error != nil {
		return result.Error
	}
	if expectedRevision != nil && result.RowsAffected == 0 {
		return registryepisodic.ErrMemoryRevisionConflict
	}
	return nil
}

// SearchMemories performs attribute-filter-only search within the namespace prefix.
func (e *postgresEpisodicStore) SearchMemories(ctx context.Context, sq registryepisodic.MemorySearchQuery) ([]registryepisodic.MemoryItem, error) {
	nsEncoded, err := e.encodeNS(sq.NamespacePrefix)
	if err != nil {
		return nil, err
	}

	archiveWhere := postgresMemoryArchiveWhere("candidate", sq.Archived)
	q := e.s.dbFor(ctx).
		Table("memories AS m").
		Select("m.*").
		Joins(`
			JOIN (
				SELECT namespace, key, MAX(created_at) AS max_created_at
					FROM memories AS candidate
					WHERE (namespace = ? OR namespace LIKE ?)
					  AND `+archiveWhere+`
				GROUP BY namespace, key
			) latest
			ON m.namespace = latest.namespace
			AND m.key = latest.key
			AND m.created_at = latest.max_created_at`,
			nsEncoded, episodic.NamespacePrefixPattern(nsEncoded),
		).
		Where(postgresMemoryArchiveWhere("m", sq.Archived)).
		Limit(sq.Limit)

	if !sq.Filter.Empty() {
		clause, args := buildSQLFilter(sq.Filter)
		if clause != "" {
			q = q.Where(clause, args...)
		}
	}
	if sq.MemoryKind != "" {
		if strings.Contains(sq.MemoryKind, "/") {
			q = q.Where("m.memory_kind = ?", sq.MemoryKind)
		} else {
			safeFamily := escapeSQLLike(sq.MemoryKind)
			q = q.Where("m.memory_kind LIKE ? ESCAPE '\\'", safeFamily+"/%")
		}
	}
	if sq.Sort != nil {
		dir := "ASC"
		if strings.ToLower(sq.Sort.Direction) == "desc" {
			dir = "DESC"
		}
		field := sq.Sort.Field
		q = q.Order(fmt.Sprintf("%s %s NULLS LAST, m.created_at DESC, m.id DESC", postgresAttrSortExpr(field, sq.Sort.Type), dir))
	} else {
		q = q.Order("m.created_at DESC, m.id DESC")
	}

	var rows []memoryRow
	if err := q.Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("search memories: %w", err)
	}

	items := make([]registryepisodic.MemoryItem, 0, len(rows))
	for _, row := range rows {
		ns, _ := e.decodeNS(row.Namespace)
		item, err := e.rowToItem(row, ns)
		if err != nil {
			log.Warn("Failed to decrypt memory row", "id", row.ID, "err", err)
			continue
		}
		items = append(items, *item)
	}
	return items, nil
}

// ListNamespaces returns distinct current namespaces under the given prefix.
func (e *postgresEpisodicStore) ListNamespaces(ctx context.Context, req registryepisodic.ListNamespacesRequest) ([][]string, error) {
	var rawNS []string
	q := e.s.dbFor(ctx).Table("memories AS m").Select("DISTINCT m.namespace")
	archiveWhere := postgresMemoryArchiveWhere("candidate", req.Archived)
	if len(req.Prefix) > 0 {
		nsEncoded, err := e.encodeNS(req.Prefix)
		if err != nil {
			return nil, err
		}
		q = q.Joins(`
			JOIN (
				SELECT namespace, key, MAX(created_at) AS max_created_at
					FROM memories AS candidate
					WHERE (namespace = ? OR namespace LIKE ?)
					  AND `+archiveWhere+`
				GROUP BY namespace, key
			) latest
			ON m.namespace = latest.namespace
			AND m.key = latest.key
			AND m.created_at = latest.max_created_at`,
			nsEncoded, episodic.NamespacePrefixPattern(nsEncoded),
		)
	} else {
		q = q.Joins(`
			JOIN (
				SELECT namespace, key, MAX(created_at) AS max_created_at
					FROM memories AS candidate
					WHERE ` + archiveWhere + `
				GROUP BY namespace, key
			) latest
			ON m.namespace = latest.namespace
			AND m.key = latest.key
			AND m.created_at = latest.max_created_at`)
	}
	q = q.Where(postgresMemoryArchiveWhere("m", req.Archived))
	if req.MemoryKind != "" {
		if strings.Contains(req.MemoryKind, "/") {
			q = q.Where("m.memory_kind = ?", req.MemoryKind)
		} else {
			q = q.Where("m.memory_kind LIKE ? ESCAPE '\\'", escapeSQLLike(req.MemoryKind)+"/%")
		}
	}
	if filterSQL, filterArgs := buildSQLFilter(req.Filter); filterSQL != "" {
		q = q.Where(strings.ReplaceAll(filterSQL, "policy_attributes", "m.policy_attributes"), filterArgs...)
	}
	result := q.Pluck("namespace", &rawNS)
	if result.Error != nil {
		return nil, fmt.Errorf("list namespaces: %w", result.Error)
	}

	// Decode, filter by suffix, truncate to maxDepth, and deduplicate.
	seen := make(map[string]bool)
	var out [][]string
	for _, encoded := range rawNS {
		if len(req.Suffix) > 0 && !episodic.MatchesSuffix(encoded, req.Suffix) {
			continue
		}
		var truncated string
		if req.MaxDepth > 0 {
			truncated = episodic.NamespaceTruncate(encoded, req.MaxDepth)
		} else {
			truncated = encoded
		}
		if seen[truncated] {
			continue
		}
		seen[truncated] = true
		decoded, err := e.decodeNS(truncated)
		if err != nil {
			continue
		}
		out = append(out, decoded)
	}
	return out, nil
}

// FindMemoriesPendingIndexing returns memories where indexed_at IS NULL.
// Archived rows remain eligible so the indexer can either preserve archived-search vectors
// or remove vectors for expired/superseded rows based on deleted_reason.
func (e *postgresEpisodicStore) FindMemoriesPendingIndexing(ctx context.Context, limit int) ([]registryepisodic.PendingMemory, error) {
	var rows []memoryRow
	if err := e.s.dbFor(ctx).
		Where("indexed_at IS NULL").
		Limit(limit).
		Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("find pending indexing: %w", err)
	}
	out := make([]registryepisodic.PendingMemory, 0, len(rows))
	for _, row := range rows {
		pm := registryepisodic.PendingMemory{
			ID:               row.ID,
			Namespace:        row.Namespace,
			PolicyAttributes: row.PolicyAttributes,
			IndexedContent:   row.IndexedContent,
			ArchivedAt:       row.ArchivedAt,
			MemoryKind:       row.MemoryKind,
			Revision:         row.Revision,
		}
		if row.DeletedReason != nil {
			value := int32(*row.DeletedReason)
			pm.DeletedReason = &value
		}
		out = append(out, pm)
	}
	return out, nil
}

// SetMemoryIndexedAt marks a memory as indexed.
func (e *postgresEpisodicStore) SetMemoryIndexedAt(ctx context.Context, memoryID uuid.UUID, indexedAt time.Time) error {
	db, dbErr := e.s.writeDBFor(ctx, "set memory indexed at")
	if dbErr != nil {
		return dbErr
	}
	return db.Exec(
		"UPDATE memories SET indexed_at = ? WHERE id = ?", indexedAt, memoryID,
	).Error
}

// UpsertMemoryVectors upserts vector embeddings (stored in memory_vectors via raw SQL — no pgvector driver required here).
func (e *postgresEpisodicStore) UpsertMemoryVectors(ctx context.Context, items []registryepisodic.MemoryVectorUpsert) error {
	if len(items) == 0 {
		return nil
	}
	if e.qdrant != nil {
		return e.qdrant.UpsertMemoryVectors(ctx, items)
	}
	tx, dbErr := e.s.writeDBFor(ctx, "upsert memory vectors")
	if dbErr != nil {
		return dbErr
	}
	for _, item := range items {
		vec := pgvec.NewVector(item.Embedding)
		if item.MemoryKind == "" {
			return fmt.Errorf("internal error: MemoryVectorUpsert.MemoryKind must be non-empty for memory %s", item.MemoryID)
		}
		if err := tx.Exec(`
			INSERT INTO memory_vectors (memory_id, field_name, namespace, policy_attributes, embedding, memory_kind, memory_revision)
			VALUES (?, ?, ?, ?, ?::vector, ?, ?)
			ON CONFLICT (memory_id, field_name)
			DO UPDATE SET
			  namespace = EXCLUDED.namespace,
			  policy_attributes = EXCLUDED.policy_attributes,
			  embedding = EXCLUDED.embedding,
			  memory_kind = EXCLUDED.memory_kind,
			  memory_revision = EXCLUDED.memory_revision`,
			item.MemoryID, item.FieldName, item.Namespace, item.PolicyAttributes, vec, item.MemoryKind, item.MemoryRevision,
		).Error; err != nil {
			return fmt.Errorf("upsert memory vector %s/%s: %w", item.MemoryID, item.FieldName, err)
		}
	}
	return nil
}

// DeleteMemoryVectors removes all vector rows for the given memory_id.
func (e *postgresEpisodicStore) DeleteMemoryVectors(ctx context.Context, memoryID uuid.UUID) error {
	if e.qdrant != nil {
		return e.qdrant.DeleteMemoryVectors(ctx, memoryID)
	}
	db, dbErr := e.s.writeDBFor(ctx, "delete memory vectors")
	if dbErr != nil {
		return dbErr
	}
	return db.Exec(
		"DELETE FROM memory_vectors WHERE memory_id = ?", memoryID,
	).Error
}

// SearchMemoryVectors performs ANN search via pgvector (raw SQL).
// This is a fallback; the indexer service calls the vector store directly for ANN.
func (e *postgresEpisodicStore) SearchMemoryVectors(ctx context.Context, namespacePrefix string, embedding []float32, filter registryepisodic.AttributeFilter, memoryKind string, limit int, archived registryepisodic.ArchiveFilter) ([]registryepisodic.MemoryVectorSearch, error) {
	if e.qdrant != nil {
		return e.qdrant.SearchMemoryVectors(ctx, namespacePrefix, embedding, filter, memoryKind, limit, archived)
	}
	if limit <= 0 {
		return nil, nil
	}
	vec := pgvec.NewVector(embedding)

	var whereFilter string
	var args []interface{}
	args = append(args, vec)
	namespaceWhere := ""
	if namespacePrefix != "" {
		namespaceWhere = " AND (mv.namespace = ? OR mv.namespace LIKE ?)"
		args = append(args, namespacePrefix, episodic.NamespacePrefixPattern(namespacePrefix))
	}
	if !filter.Empty() {
		clause, filterArgs := buildSQLFilter(filter)
		if clause != "" {
			clause = strings.ReplaceAll(clause, "policy_attributes", "mv.policy_attributes")
			whereFilter = " AND " + clause
			args = append(args, filterArgs...)
		}
	}
	if memoryKind != "" {
		if strings.Contains(memoryKind, "/") {
			whereFilter += " AND m.memory_kind = ?"
			args = append(args, memoryKind)
		} else {
			whereFilter += " AND m.memory_kind LIKE ? ESCAPE '\\'"
			args = append(args, escapeSQLLike(memoryKind)+"/%")
		}
	}
	args = append(args, limit)

	query := `
		SELECT memory_id, MAX(1 - (embedding <=> ?::vector)) AS score
		FROM memory_vectors mv
		JOIN memories m ON m.id = mv.memory_id
		            AND mv.memory_revision = m.revision
		            AND mv.memory_kind = m.memory_kind
		WHERE ` + postgresMemoryArchiveWhere("m", archived) + namespaceWhere + whereFilter + `
		GROUP BY memory_id
		ORDER BY score DESC
		LIMIT ?`

	rows, err := e.s.dbFor(ctx).Raw(query, args...).Rows()
	if err != nil {
		return nil, fmt.Errorf("search memory vectors: %w", err)
	}
	defer rows.Close()

	var out []registryepisodic.MemoryVectorSearch
	for rows.Next() {
		var item registryepisodic.MemoryVectorSearch
		if err := rows.Scan(&item.MemoryID, &item.Score); err != nil {
			return nil, fmt.Errorf("scan memory vectors: %w", err)
		}
		// SQL JOIN already enforced revision and schema freshness — skip client checks.
		item.PrimaryValidated = true
		out = append(out, item)
	}
	return out, nil
}

// GetMemoriesByIDs retrieves active memories by UUID.
func (e *postgresEpisodicStore) GetMemoriesByIDs(ctx context.Context, ids []uuid.UUID, archived registryepisodic.ArchiveFilter) ([]registryepisodic.MemoryItem, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	var rows []memoryRow
	if err := e.s.dbFor(ctx).
		Where("id IN ?", ids).
		Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("get memories by ids: %w", err)
	}
	items := make([]registryepisodic.MemoryItem, 0, len(rows))
	for _, row := range rows {
		if !matchesMemoryArchiveFilter(row.ArchivedAt, row.DeletedReason, archived) {
			continue
		}
		ns, _ := e.decodeNS(row.Namespace)
		item, err := e.rowToItem(row, ns)
		if err != nil {
			log.Warn("Failed to decrypt memory", "id", row.ID, "err", err)
			continue
		}
		items = append(items, *item)
	}
	return items, nil
}

// ExpireMemories archives memories whose TTL has elapsed.
func (e *postgresEpisodicStore) ExpireMemories(ctx context.Context) (int64, error) {
	changes, err := e.ExpireMemoriesWithChanges(ctx)
	return int64(len(changes)), err
}

func (e *postgresEpisodicStore) ExpireMemoriesWithChanges(ctx context.Context) ([]registryepisodic.MemoryLifecycleChange, error) {
	db, dbErr := e.s.writeDBFor(ctx, "expire memories")
	if dbErr != nil {
		return nil, dbErr
	}
	deletedReason := int16(2)
	var changes []registryepisodic.MemoryLifecycleChange
	result := db.Raw(`
		UPDATE memories
		SET archived_at = NOW(), indexed_at = NULL, deleted_reason = ?, revision = revision + 1
		WHERE expires_at <= NOW() AND archived_at IS NULL
		RETURNING id, memory_kind, revision, created_at, expires_at, archived_at`,
		deletedReason,
	).Scan(&changes)
	return changes, result.Error
}

// HardDeleteEvictableUpdates hard-deletes rows with deleted_reason=0 (superseded by update)
// that have been re-indexed (indexed_at IS NOT NULL). Returns the number deleted.
func (e *postgresEpisodicStore) HardDeleteEvictableUpdates(ctx context.Context, limit int) (int64, error) {
	db, dbErr := e.s.writeDBFor(ctx, "hard delete evictable updates")
	if dbErr != nil {
		return 0, dbErr
	}
	result := db.Exec(`
		DELETE FROM memories
		WHERE id IN (
			SELECT id FROM memories
			WHERE deleted_reason = 0 AND indexed_at IS NOT NULL
			ORDER BY archived_at ASC
			LIMIT ?
		)`, limit)
	return result.RowsAffected, result.Error
}

// TombstoneDeletedMemories clears encrypted data from rows with deleted_reason IN (1,2)
// that have been re-indexed (indexed_at IS NOT NULL). Returns the number tombstoned.
func (e *postgresEpisodicStore) TombstoneDeletedMemories(ctx context.Context, limit int) (int64, error) {
	changes, err := e.TombstoneDeletedMemoriesWithChanges(ctx, limit)
	return int64(len(changes)), err
}

func (e *postgresEpisodicStore) TombstoneDeletedMemoriesWithChanges(ctx context.Context, limit int) ([]registryepisodic.MemoryLifecycleChange, error) {
	db, dbErr := e.s.writeDBFor(ctx, "tombstone deleted memories")
	if dbErr != nil {
		return nil, dbErr
	}
	var changes []registryepisodic.MemoryLifecycleChange
	result := db.Raw(`
		UPDATE memories
		SET value_encrypted = NULL,
		    policy_attributes = '{}'::jsonb,
		    revision = revision + 1,
		    indexed_at = NULL
		WHERE id IN (
			SELECT id FROM memories
			WHERE deleted_reason IN (1, 2) AND indexed_at IS NOT NULL AND value_encrypted IS NOT NULL
			ORDER BY archived_at ASC
			LIMIT ?
		)
		RETURNING id, memory_kind, revision, created_at, expires_at, archived_at`, limit).Scan(&changes)
	return changes, result.Error
}

// HardDeleteExpiredTombstones hard-deletes tombstone rows older than olderThan.
// Returns the number deleted.
func (e *postgresEpisodicStore) HardDeleteExpiredTombstones(ctx context.Context, olderThan time.Time, limit int) (int64, error) {
	changes, err := e.HardDeleteExpiredTombstonesWithChanges(ctx, olderThan, limit)
	return int64(len(changes)), err
}

func (e *postgresEpisodicStore) HardDeleteExpiredTombstonesWithChanges(ctx context.Context, olderThan time.Time, limit int) ([]registryepisodic.MemoryLifecycleChange, error) {
	db, dbErr := e.s.writeDBFor(ctx, "hard delete expired tombstones")
	if dbErr != nil {
		return nil, dbErr
	}
	var changes []registryepisodic.MemoryLifecycleChange
	result := db.Raw(`
		DELETE FROM memories
		WHERE id IN (
			SELECT id FROM memories
			WHERE deleted_reason IN (1, 2) AND value_encrypted IS NULL AND archived_at <= ?
			ORDER BY archived_at ASC
			LIMIT ?
		)
		RETURNING id, memory_kind, revision, created_at, expires_at, archived_at`, olderThan, limit).Scan(&changes)
	return changes, result.Error
}

// ListMemoryEvents returns a paginated, time-ordered stream of memory lifecycle events.
// Write events come from rows with kind IN (0,1); delete/expired events come from
// rows with deleted_reason IN (1,2).
func (e *postgresEpisodicStore) ListMemoryEvents(ctx context.Context, req registryepisodic.ListEventsRequest) (*registryepisodic.MemoryEventPage, error) {
	limit := req.Limit
	if limit <= 0 {
		limit = 50
	}
	limit = config.ClampPageSize(ctx, limit)

	// Decode cursor.
	var cursorOccurredAt time.Time
	var cursorID string
	if req.AfterCursor != "" {
		raw, err := base64.StdEncoding.DecodeString(req.AfterCursor)
		if err == nil {
			var cur registryepisodic.EventCursor
			if err = json.Unmarshal(raw, &cur); err == nil {
				cursorOccurredAt = cur.OccurredAt
				cursorID = cur.ID
			}
		}
	}

	// Determine which kinds to include in each sub-query.
	includeAdd, includeUpdate, includeExpired := true, true, true
	if len(req.Kinds) > 0 {
		includeAdd, includeUpdate, includeExpired = false, false, false
		for _, k := range req.Kinds {
			switch k {
			case registryepisodic.EventKindAdd:
				includeAdd = true
			case registryepisodic.EventKindUpdate:
				includeUpdate = true
			case registryepisodic.EventKindExpired:
				includeExpired = true
			}
		}
	}

	// Namespace prefix filter.
	var nsFilter string
	var nsArgs []interface{}
	if len(req.NamespacePrefix) > 0 {
		enc, err := e.encodeNS(req.NamespacePrefix)
		if err != nil {
			return nil, err
		}
		nsFilter = " AND (e.namespace = ? OR e.namespace LIKE ?)"
		nsArgs = []interface{}{enc, episodic.NamespacePrefixPattern(enc)}
	}

	// Build sub-queries and UNION them.
	var parts []string
	var args []interface{}

	writeKinds := []interface{}{}
	if includeAdd {
		writeKinds = append(writeKinds, int16(0))
	}
	if includeUpdate {
		writeKinds = append(writeKinds, int16(1))
	}
	if len(writeKinds) > 0 {
		ph := strings.Repeat("?,", len(writeKinds))
		ph = ph[:len(ph)-1]
		parts = append(parts, `
			SELECT id, namespace, key,
				CASE kind WHEN 0 THEN 'add' ELSE 'update' END AS event_kind,
				created_at AS occurred_at,
				value_encrypted, policy_attributes, expires_at,
				memory_kind
			FROM memories WHERE kind IN (`+ph+`)`)
		args = append(args, writeKinds...)
	}

	if includeUpdate {
		parts = append(parts, `
			SELECT id, namespace, key,
				'update' AS event_kind,
				archived_at AS occurred_at,
				value_encrypted, policy_attributes, expires_at,
				memory_kind
			FROM memories WHERE deleted_reason = 1`)
	}
	if includeExpired {
		parts = append(parts, `
			SELECT id, namespace, key,
				'expired' AS event_kind,
				archived_at AS occurred_at,
				NULL::bytea AS value_encrypted, NULL::jsonb AS policy_attributes, expires_at,
				memory_kind
			FROM memories WHERE deleted_reason = 2`)
	}

	if len(parts) == 0 {
		return &registryepisodic.MemoryEventPage{}, nil
	}

	union := strings.Join(parts, " UNION ALL ")
	outerWhere := "1=1"
	var outerArgs []interface{}

	if !cursorOccurredAt.IsZero() {
		outerWhere += " AND (e.occurred_at > ? OR (e.occurred_at = ? AND e.id::text > ?))"
		outerArgs = append(outerArgs, cursorOccurredAt, cursorOccurredAt, cursorID)
	}
	if req.After != nil {
		outerWhere += " AND e.occurred_at > ?"
		outerArgs = append(outerArgs, req.After)
	}
	if req.Before != nil {
		outerWhere += " AND e.occurred_at < ?"
		outerArgs = append(outerArgs, req.Before)
	}
	if req.MemoryKind != "" {
		if strings.Contains(req.MemoryKind, "/") {
			outerWhere += " AND e.memory_kind = ?"
			outerArgs = append(outerArgs, req.MemoryKind)
		} else {
			outerWhere += " AND e.memory_kind LIKE ? ESCAPE '\\'"
			outerArgs = append(outerArgs, escapeSQLLike(req.MemoryKind)+"/%")
		}
	}
	if filterSQL, filterArgs := buildSQLFilter(req.Filter); filterSQL != "" {
		outerWhere += " AND " + strings.ReplaceAll(filterSQL, "policy_attributes", "e.policy_attributes")
		outerArgs = append(outerArgs, filterArgs...)
	}

	finalSQL := fmt.Sprintf(`
		SELECT e.id, e.namespace, e.key, e.event_kind, e.occurred_at, e.value_encrypted, e.policy_attributes, e.expires_at, e.memory_kind
		FROM (%s) e
		WHERE %s%s
		ORDER BY e.occurred_at ASC, e.id ASC
		LIMIT ?`, union, outerWhere, nsFilter)

	// Assemble all args: inner args, outer args, ns args, limit.
	allArgs := append(args, outerArgs...)
	allArgs = append(allArgs, nsArgs...)
	allArgs = append(allArgs, limit+1) // fetch one extra to detect next page

	type scanRow struct {
		ID             uuid.UUID  `gorm:"column:id"`
		Namespace      string     `gorm:"column:namespace"`
		Key            string     `gorm:"column:key"`
		EventKind      string     `gorm:"column:event_kind"`
		OccurredAt     time.Time  `gorm:"column:occurred_at"`
		ValueEncrypted []byte     `gorm:"column:value_encrypted"`
		PolicyAttrsRaw []byte     `gorm:"column:policy_attributes"`
		ExpiresAt      *time.Time `gorm:"column:expires_at"`
		MemoryKind     string     `gorm:"column:memory_kind"`
	}
	var rows []scanRow
	if err := e.s.dbFor(ctx).Raw(finalSQL, allArgs...).Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("list memory events: %w", err)
	}

	hasMore := len(rows) > limit
	if hasMore {
		rows = rows[:limit]
	}

	events := make([]registryepisodic.MemoryEvent, 0, len(rows))
	for _, row := range rows {
		ns, _ := e.decodeNS(row.Namespace)

		var value map[string]interface{}
		var attrs map[string]interface{}
		if row.EventKind == registryepisodic.EventKindAdd || row.EventKind == registryepisodic.EventKindUpdate {
			if len(row.ValueEncrypted) > 0 {
				plain, err := e.decryptMemoryValue(row.ID, row.ValueEncrypted)
				if err != nil {
					return nil, fmt.Errorf("decrypt memory event value: %w", err)
				}
				if err := json.Unmarshal(plain, &value); err != nil {
					return nil, fmt.Errorf("unmarshal memory event value: %w", err)
				}
			}
			if len(row.PolicyAttrsRaw) > 0 {
				_ = json.Unmarshal(row.PolicyAttrsRaw, &attrs)
			}
		}

		events = append(events, registryepisodic.MemoryEvent{
			ID:         row.ID,
			Namespace:  ns,
			Key:        row.Key,
			Kind:       row.EventKind,
			OccurredAt: row.OccurredAt,
			Value:      value,
			Attributes: attrs,
			ExpiresAt:  row.ExpiresAt,
			MemoryKind: row.MemoryKind,
		})
	}

	var afterCursor string
	if hasMore && len(events) > 0 {
		last := events[len(events)-1]
		cur := registryepisodic.EventCursor{OccurredAt: last.OccurredAt, ID: last.ID.String()}
		raw, _ := json.Marshal(cur)
		afterCursor = base64.StdEncoding.EncodeToString(raw)
	}

	return &registryepisodic.MemoryEventPage{
		Events:      events,
		AfterCursor: afterCursor,
	}, nil
}

// AdminGetMemoryByID retrieves any memory by UUID.
func (e *postgresEpisodicStore) AdminGetMemoryByID(ctx context.Context, memoryID uuid.UUID) (*registryepisodic.MemoryItem, error) {
	return e.adminGetMemoryByID(ctx, memoryID)
}

func (e *postgresEpisodicStore) adminGetMemoryByID(ctx context.Context, memoryID uuid.UUID) (*registryepisodic.MemoryItem, error) {
	var row memoryRow
	result := e.s.dbFor(ctx).Where("id = ?", memoryID).Limit(1).Find(&row)
	if result.Error != nil {
		return nil, result.Error
	}
	if result.RowsAffected == 0 {
		return nil, nil
	}
	ns, _ := e.decodeNS(row.Namespace)
	return e.rowToItem(row, ns)
}

// AdminForceDeleteMemory hard-deletes any memory by UUID.
func (e *postgresEpisodicStore) AdminForceDeleteMemory(ctx context.Context, memoryID uuid.UUID) error {
	db, dbErr := e.s.writeDBFor(ctx, "admin force delete memory")
	if dbErr != nil {
		return dbErr
	}
	return db.Exec("DELETE FROM memories WHERE id = ?", memoryID).Error
}

// AdminCountPendingIndexing returns the number of memories pending vector sync.
func (e *postgresEpisodicStore) AdminCountPendingIndexing(ctx context.Context) (int64, error) {
	var count int64
	err := e.s.dbFor(ctx).
		Table("memories").
		Where("indexed_at IS NULL").
		Count(&count).Error
	return count, err
}

// AdminListMemories retrieves latest memory rows across users without policy injection.
func (e *postgresEpisodicStore) AdminListMemories(ctx context.Context, query registryepisodic.AdminMemoryQuery) (registryepisodic.AdminMemoryPage, error) {
	return e.AdminListEventSnapshotMemories(ctx, query)
}

func (e *postgresEpisodicStore) AdminListEventSnapshotMemories(ctx context.Context, query registryepisodic.AdminMemoryQuery) (registryepisodic.AdminMemoryPage, error) {
	limit := query.Limit
	if limit <= 0 {
		limit = 50
	}
	limit = config.ClampPageSize(ctx, limit)

	q, err := e.adminLatestMemoryQuery(ctx, query.NamespacePrefix, query.Archived)
	if err != nil {
		return registryepisodic.AdminMemoryPage{}, err
	}
	q = q.Where(postgresMemoryArchiveWhere("m", query.Archived))
	if query.KeyPrefix != "" {
		q = q.Where("m.key LIKE ?", query.KeyPrefix+"%")
	}
	if query.CreatedAfter != nil {
		q = q.Where("m.created_at >= ?", *query.CreatedAfter)
	}
	if query.CreatedBefore != nil {
		q = q.Where("m.created_at <= ?", *query.CreatedBefore)
	}
	if query.ExpiresBefore != nil {
		q = q.Where("m.expires_at IS NOT NULL AND m.expires_at <= ?", *query.ExpiresBefore)
	}
	if query.AfterCursor != "" {
		if cur, ok := decodeAdminMemoryCursor(query.AfterCursor); ok {
			q = q.Where("(m.created_at < ? OR (m.created_at = ? AND m.id < ?))", cur.CreatedAt, cur.CreatedAt, cur.ID)
		}
	}
	if query.MemoryKind != "" {
		if strings.Contains(query.MemoryKind, "/") {
			q = q.Where("m.memory_kind = ?", query.MemoryKind)
		} else {
			safeFamily := escapeSQLLike(query.MemoryKind)
			q = q.Where("m.memory_kind LIKE ? ESCAPE '\\'", safeFamily+"/%")
		}
	}
	if !query.Filter.Empty() {
		clause, args := buildSQLFilter(query.Filter)
		if clause != "" {
			q = q.Where(clause, args...)
		}
	}

	var rows []memoryRow
	if err := q.Order("m.created_at DESC, m.id DESC").Limit(limit + 1).Find(&rows).Error; err != nil {
		return registryepisodic.AdminMemoryPage{}, fmt.Errorf("admin list memories: %w", err)
	}
	return e.adminRowsToPage(rows, limit)
}

// AdminSearchMemories retrieves latest matching memory rows across users without policy injection.
func (e *postgresEpisodicStore) AdminSearchMemories(ctx context.Context, query registryepisodic.AdminMemorySearchQuery) ([]registryepisodic.MemoryItem, error) {
	limit := query.Limit
	if limit <= 0 {
		limit = 10
	}
	limit = config.ClampPageSize(ctx, limit)
	q, err := e.adminLatestMemoryQuery(ctx, query.NamespacePrefix, query.Archived)
	if err != nil {
		return nil, err
	}
	q = q.Where(postgresMemoryArchiveWhere("m", query.Archived))
	if query.KeyPrefix != "" {
		q = q.Where("m.key LIKE ?", query.KeyPrefix+"%")
	}
	if !query.Filter.Empty() {
		clause, args := buildSQLFilter(query.Filter)
		if clause != "" {
			q = q.Where(clause, args...)
		}
	}
	if query.MemoryKind != "" {
		if strings.Contains(query.MemoryKind, "/") {
			q = q.Where("m.memory_kind = ?", query.MemoryKind)
		} else {
			safeFamily := escapeSQLLike(query.MemoryKind)
			q = q.Where("m.memory_kind LIKE ? ESCAPE '\\'", safeFamily+"/%")
		}
	}
	if query.Sort != nil {
		dir := "ASC"
		if strings.ToLower(query.Sort.Direction) == "desc" {
			dir = "DESC"
		}
		field := query.Sort.Field
		q = q.Order(fmt.Sprintf("%s %s NULLS LAST, m.created_at DESC, m.id DESC", postgresAttrSortExpr(field, query.Sort.Type), dir))
	} else {
		q = q.Order("m.created_at DESC, m.id DESC")
	}
	var rows []memoryRow
	if err := q.Limit(limit).Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("admin search memories: %w", err)
	}
	items := make([]registryepisodic.MemoryItem, 0, len(rows))
	for _, row := range rows {
		ns, _ := e.decodeNS(row.Namespace)
		item, err := e.rowToItem(row, ns)
		if err != nil {
			log.Warn("Failed to decrypt memory row", "id", row.ID, "err", err)
			continue
		}
		items = append(items, *item)
	}
	return items, nil
}

// AdminListNamespaces retrieves memory namespaces across users without policy injection.
func (e *postgresEpisodicStore) AdminListNamespaces(ctx context.Context, query registryepisodic.AdminNamespaceQuery) (registryepisodic.AdminNamespacePage, error) {
	limit := query.Limit
	if limit <= 0 {
		limit = 200
	}
	limit = config.ClampPageSize(ctx, limit)
	offset := decodeAdminOffsetCursor(query.AfterCursor)
	namespaces, err := e.ListNamespaces(ctx, registryepisodic.ListNamespacesRequest{
		Prefix:   query.NamespacePrefix,
		Suffix:   query.Suffix,
		MaxDepth: query.MaxDepth,
		Archived: query.Archived,
	})
	if err != nil {
		return registryepisodic.AdminNamespacePage{}, err
	}
	if offset > len(namespaces) {
		offset = len(namespaces)
	}
	end := offset + limit
	if end > len(namespaces) {
		end = len(namespaces)
	}
	page := registryepisodic.AdminNamespacePage{Namespaces: namespaces[offset:end]}
	if end < len(namespaces) {
		page.AfterCursor = encodeAdminOffsetCursor(end)
	}
	return page, nil
}

func (e *postgresEpisodicStore) adminLatestMemoryQuery(ctx context.Context, namespacePrefix []string, archived registryepisodic.ArchiveFilter) (*gorm.DB, error) {
	q := e.s.dbFor(ctx).Table("memories AS m")
	archiveWhere := postgresMemoryArchiveWhere("candidate", archived)
	if len(namespacePrefix) > 0 {
		nsEncoded, err := e.encodeNS(namespacePrefix)
		if err != nil {
			return nil, err
		}
		q = q.Joins(`
			JOIN (
				SELECT namespace, key, MAX(created_at) AS max_created_at
				FROM memories AS candidate
				WHERE (namespace = ? OR namespace LIKE ?)
				  AND `+archiveWhere+`
				GROUP BY namespace, key
			) latest
			ON m.namespace = latest.namespace
			AND m.key = latest.key
			AND m.created_at = latest.max_created_at`,
			nsEncoded, episodic.NamespacePrefixPattern(nsEncoded),
		)
	} else {
		q = q.Joins(`
			JOIN (
				SELECT namespace, key, MAX(created_at) AS max_created_at
				FROM memories AS candidate
				WHERE ` + archiveWhere + `
				GROUP BY namespace, key
			) latest
			ON m.namespace = latest.namespace
			AND m.key = latest.key
			AND m.created_at = latest.max_created_at`)
	}
	return q, nil
}

func (e *postgresEpisodicStore) adminRowsToPage(rows []memoryRow, limit int) (registryepisodic.AdminMemoryPage, error) {
	page := registryepisodic.AdminMemoryPage{}
	if len(rows) > limit {
		next := rows[limit-1]
		page.AfterCursor = encodeAdminMemoryCursor(adminMemoryCursor{CreatedAt: next.CreatedAt, ID: next.ID.String()})
		rows = rows[:limit]
	}
	for _, row := range rows {
		ns, _ := e.decodeNS(row.Namespace)
		item, err := e.rowToItem(row, ns)
		if err != nil {
			log.Warn("Failed to decrypt memory row", "id", row.ID, "err", err)
			continue
		}
		page.Items = append(page.Items, *item)
	}
	return page, nil
}

func encodeAdminMemoryCursor(cur adminMemoryCursor) string {
	raw, _ := json.Marshal(cur)
	return base64.StdEncoding.EncodeToString(raw)
}

func decodeAdminMemoryCursor(cursor string) (adminMemoryCursor, bool) {
	raw, err := base64.StdEncoding.DecodeString(cursor)
	if err != nil {
		return adminMemoryCursor{}, false
	}
	var cur adminMemoryCursor
	if err := json.Unmarshal(raw, &cur); err != nil {
		return adminMemoryCursor{}, false
	}
	return cur, !cur.CreatedAt.IsZero() && cur.ID != ""
}

func encodeAdminOffsetCursor(offset int) string {
	raw, _ := json.Marshal(adminOffsetCursor{Offset: offset})
	return base64.StdEncoding.EncodeToString(raw)
}

func decodeAdminOffsetCursor(cursor string) int {
	if cursor == "" {
		return 0
	}
	raw, err := base64.StdEncoding.DecodeString(cursor)
	if err != nil {
		return 0
	}
	var cur adminOffsetCursor
	if err := json.Unmarshal(raw, &cur); err != nil || cur.Offset < 0 {
		return 0
	}
	return cur.Offset
}

// rowToItem decrypts a memoryRow into a MemoryItem.
func (e *postgresEpisodicStore) rowToItem(row memoryRow, namespace []string) (*registryepisodic.MemoryItem, error) {
	// Decrypt value. nil means the row is a tombstone (data cleared after eviction).
	var value map[string]interface{}
	if len(row.ValueEncrypted) > 0 {
		valuePlain, err := e.decryptMemoryValue(row.ID, row.ValueEncrypted)
		if err != nil {
			return nil, fmt.Errorf("decrypt value: %w", err)
		}
		if err := json.Unmarshal(valuePlain, &value); err != nil {
			return nil, fmt.Errorf("unmarshal value: %w", err)
		}
	}

	return &registryepisodic.MemoryItem{
		ID:         row.ID,
		Namespace:  namespace,
		Key:        row.Key,
		Value:      value,
		Attributes: row.PolicyAttributes,
		MemoryKind: row.MemoryKind,
		CreatedAt:  row.CreatedAt,
		ExpiresAt:  row.ExpiresAt,
		ArchivedAt: row.ArchivedAt,
		Revision:   row.Revision,
	}, nil
}

// buildSQLFilter builds a WHERE clause fragment using the shared helper.
// Returns the clause and args, ready for gorm.DB.Where(clause, args...).
func buildSQLFilter(filter registryepisodic.AttributeFilter) (string, []interface{}) {
	if filter.Empty() {
		return "", nil
	}
	var clauses []string
	var args []interface{}
	for _, cond := range filter.Conditions {
		switch cond.Op {
		case registryepisodic.AttributeFilterOpEq:
			value := cond.Values[0]
			arrayJSON, _ := json.Marshal([]interface{}{value.Raw})
			clauses = append(clauses, "((jsonb_typeof(policy_attributes -> ?) <> 'array' AND policy_attributes->>? = ?) OR (jsonb_typeof(policy_attributes -> ?) = 'array' AND (policy_attributes -> ?) @> ?::jsonb))")
			args = append(args, cond.Field, cond.Field, value.Text, cond.Field, cond.Field, string(arrayJSON))
		case registryepisodic.AttributeFilterOpIn:
			var parts []string
			for _, value := range cond.Values {
				arrayJSON, _ := json.Marshal([]interface{}{value.Raw})
				parts = append(parts, "((jsonb_typeof(policy_attributes -> ?) <> 'array' AND policy_attributes->>? = ?) OR (jsonb_typeof(policy_attributes -> ?) = 'array' AND (policy_attributes -> ?) @> ?::jsonb))")
				args = append(args, cond.Field, cond.Field, value.Text, cond.Field, cond.Field, string(arrayJSON))
			}
			clauses = append(clauses, "("+strings.Join(parts, " OR ")+")")
		case registryepisodic.AttributeFilterOpExists:
			clauses = append(clauses, "((policy_attributes -> ?) IS NOT NULL AND (policy_attributes -> ?) <> 'null'::jsonb AND (jsonb_typeof(policy_attributes -> ?) <> 'array' OR jsonb_array_length(policy_attributes -> ?) > 0))")
			args = append(args, cond.Field, cond.Field, cond.Field, cond.Field)
		case registryepisodic.AttributeFilterOpGte, registryepisodic.AttributeFilterOpLte:
			sqlOp := ">="
			if cond.Op == registryepisodic.AttributeFilterOpLte {
				sqlOp = "<="
			}
			value := cond.Values[0]
			if cond.RangeKind == registryepisodic.AttributeFilterRangeTime {
				clauses = append(clauses, fmt.Sprintf("(jsonb_typeof(policy_attributes -> ?) = 'string' AND (policy_attributes->>?)::timestamptz %s ?::timestamptz)", sqlOp))
				args = append(args, cond.Field, cond.Field, value.Text)
			} else {
				clauses = append(clauses, fmt.Sprintf("(jsonb_typeof(policy_attributes -> ?) = 'number' AND (policy_attributes->>?)::double precision %s ?)", sqlOp))
				args = append(args, cond.Field, cond.Field, value.Raw)
			}
		}
	}
	if len(clauses) == 0 {
		return "", nil
	}
	return strings.Join(clauses, " AND "), args
}

// postgresAttrSortExpr returns the JSONB-extraction expression for an ORDER BY clause,
// with an appropriate type cast based on the declared attribute type.
// The field name is pre-validated by ValidateAttributeFilterField (only [A-Za-z0-9_.-]).
func postgresAttrSortExpr(field, attrType string) string {
	switch attrType {
	case "number":
		return fmt.Sprintf(`(policy_attributes->>'%s')::double precision`, field)
	case "boolean":
		return fmt.Sprintf(`(policy_attributes->>'%s')::boolean`, field)
	case "timestamp":
		return fmt.Sprintf(`(policy_attributes->>'%s')::timestamptz`, field)
	default:
		// string, string[], or unknown — binary text collation
		return fmt.Sprintf(`(policy_attributes->>'%s') COLLATE "C"`, field)
	}
}

// escapeSQLLike escapes SQL LIKE wildcard characters ('%' and '_') and the
// escape character itself ('\') so that family names with those bytes cannot
// be used as wildcards in family-prefix patterns.
func escapeSQLLike(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `%`, `\%`)
	s = strings.ReplaceAll(s, `_`, `\_`)
	return s
}
