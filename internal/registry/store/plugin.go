package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/chirino/memory-service/internal/config"
	"github.com/chirino/memory-service/internal/model"
	"github.com/google/uuid"
	"github.com/urfave/cli/v3"
)

var ErrAdminStatsSummaryUnsupported = errors.New("admin stats summary unsupported")

// PagedEntries is a paginated list of entries.
type PagedEntries struct {
	Data         []model.Entry `json:"data"`
	AfterCursor  *string       `json:"afterCursor,omitempty"`
	BeforeCursor *string       `json:"beforeCursor,omitempty"`
}

// SearchResult represents a single search result.
type SearchResult struct {
	EntryID           uuid.UUID    `json:"entryId"`
	ConversationID    string       `json:"conversationId"`
	ConversationTitle *string      `json:"conversationTitle,omitempty"`
	Score             float64      `json:"score"`
	Kind              string       `json:"kind,omitempty"`
	Highlights        *string      `json:"highlights,omitempty"`
	Entry             *model.Entry `json:"entry,omitempty"`
}

// SearchResults is a list of search results.
type SearchResults struct {
	Data        []SearchResult `json:"data"`
	AfterCursor *string        `json:"afterCursor"`
}

// ConversationSummary is a lightweight conversation representation for lists.
type ConversationSummary struct {
	ID                      string                 `json:"id"`
	Title                   string                 `json:"title"`
	OwnerUserID             string                 `json:"ownerUserId"`
	ClientID                string                 `json:"-"`
	AgentID                 *string                `json:"agentId,omitempty"`
	Metadata                map[string]interface{} `json:"metadata"`
	ConversationGroupID     uuid.UUID              `json:"-"`
	ForkedAtEntryID         *uuid.UUID             `json:"forkedAtEntryId,omitempty"`
	ForkedAtConversationID  *string                `json:"forkedAtConversationId,omitempty"`
	StartedByConversationID *string                `json:"startedByConversationId,omitempty"`
	StartedByEntryID        *uuid.UUID             `json:"startedByEntryId,omitempty"`
	CreatedAt               time.Time              `json:"createdAt"`
	UpdatedAt               time.Time              `json:"updatedAt"`
	ArchivedAt              *time.Time             `json:"archivedAt,omitempty"`
	AccessLevel             model.AccessLevel      `json:"accessLevel"`
}

// ConversationForkSummary represents a fork in a list.
type ConversationForkSummary struct {
	ID                     string     `json:"conversationId"`
	Title                  string     `json:"title"`
	ForkedAtEntryID        *uuid.UUID `json:"forkedAtEntryId,omitempty"`
	ForkedAtConversationID *string    `json:"forkedAtConversationId,omitempty"`
	CreatedAt              time.Time  `json:"createdAt"`
}

// ConversationForkOption is one continuation available at a visible fork point.
type ConversationForkOption struct {
	ConversationID string     `json:"conversationId"`
	EntryID        *uuid.UUID `json:"entryId,omitempty"`
	Title          string     `json:"title"`
	Preview        *string    `json:"preview,omitempty"`
	CreatedAt      time.Time  `json:"createdAt"`
}

// ConversationForkPoint describes alternatives attached to one entry in the
// requested conversation's visible history. The option whose EntryID matches
// EntryID is the active continuation.
type ConversationForkPoint struct {
	EntryID uuid.UUID                `json:"entryId"`
	Options []ConversationForkOption `json:"options"`
}

// ConversationForkNavigation is the complete fork-navigation snapshot for a
// requested conversation.
type ConversationForkNavigation struct {
	ConversationIDs []string                `json:"conversationIds"`
	ForkPoints      []ConversationForkPoint `json:"forkPoints"`
}

// ForkNavigationConversation is the datastore-neutral input used to assemble
// fork navigation after a store has resolved lineage and decrypted labels.
type ForkNavigationConversation struct {
	ID                     string
	Title                  string
	ForkedAtConversationID *string
	ForkedAtEntryID        *uuid.UUID
	FirstEntryID           *uuid.UUID
	FirstEntryPreview      *string
	FirstEntryCreatedAt    *time.Time
	CreatedAt              time.Time
}

// ConversationDetail is the full conversation for get/create/update.
type ConversationDetail struct {
	ConversationSummary
	HasResponseInProgress bool `json:"hasResponseInProgress,omitempty"`
}

// CreateConversationResult distinguishes new conversation creation from exact retry.
type CreateConversationResult struct {
	Conversation *ConversationDetail
	ExactRetry   bool // true when a client-supplied ID matched an existing conversation
}

// ConversationsMatch compares all semantically significant creation fields.
// Server-assigned fields (createdAt, updatedAt, conversationGroupID) are excluded.
// Identity fields (expectedOwnerUserID, clientID) come from the resolved creation request.
// Forks and started-by conversations inherit expectedOwnerUserID from their parent.
// The existingDecryptedTitle parameter should be the decrypted title from existing.Title.
func ConversationsMatch(existing *model.Conversation,
	expectedOwnerUserID, clientID, title string,
	existingDecryptedTitle string,
	metadata map[string]interface{},
	agentID *string,
	forkedAtConversationID *string,
	forkedAtEntryID *uuid.UUID,
	startedByConversationID *string,
	startedByEntryID *uuid.UUID) bool {
	if existing.OwnerUserID != expectedOwnerUserID {
		return false
	}
	if existing.ClientID != clientID {
		return false
	}
	// Request payload fields
	if existingDecryptedTitle != title {
		return false
	}
	if !metadataEqual(existing.Metadata, metadata) {
		return false
	}
	if !stringPointersEqual(existing.AgentID, agentID) {
		return false
	}
	// All lineage fields — forked-at and started-by
	if !stringPointersEqual(existing.ForkedAtConversationID, forkedAtConversationID) {
		return false
	}
	if !uuidPointersEqual(existing.ForkedAtEntryID, forkedAtEntryID) {
		return false
	}
	if !stringPointersEqual(existing.StartedByConversationID, startedByConversationID) {
		return false
	}
	if !uuidPointersEqual(existing.StartedByEntryID, startedByEntryID) {
		return false
	}
	return true
}

// UnarchiveConversationResult reports an unarchive attempt. Changed is true only
// for the caller that performed the transition; an already-active conversation is
// a successful no-op, and only the transition winner emits the update event.
type UnarchiveConversationResult struct {
	ConversationGroupID uuid.UUID
	Changed             bool
}

// ArchiveConversationResult reports an archive attempt. Changed is true only for
// the caller that performed the transition; an already-archived conversation is a
// successful no-op, and only the transition winner emits the update event.
type ArchiveConversationResult struct {
	ConversationGroupID uuid.UUID
	Changed             bool
}

// MemoryEpochFilter filters context entries by epoch.
type MemoryEpochFilter struct {
	Mode  string // "latest", "all", "epoch"
	Epoch *int64
}

type ArchiveFilter string

const (
	MemoryEpochModeLatest = "latest"
	MemoryEpochModeAll    = "all"
	MemoryEpochModeEpoch  = "epoch"

	ArchiveFilterExclude ArchiveFilter = "exclude"
	ArchiveFilterInclude ArchiveFilter = "include"
	ArchiveFilterOnly    ArchiveFilter = "only"
)

// ParseMemoryEpochFilter parses API epoch filter values:
// ""/"latest" => latest epoch
// "all"       => all epochs
// "<number>"  => specific epoch
func ParseMemoryEpochFilter(raw string) (*MemoryEpochFilter, error) {
	value := strings.TrimSpace(strings.ToLower(raw))
	switch value {
	case "", MemoryEpochModeLatest:
		return &MemoryEpochFilter{Mode: MemoryEpochModeLatest}, nil
	case MemoryEpochModeAll:
		return &MemoryEpochFilter{Mode: MemoryEpochModeAll}, nil
	default:
		epoch, err := strconv.ParseInt(value, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("invalid epoch filter %q; expected latest, all, or an integer epoch", raw)
		}
		return &MemoryEpochFilter{Mode: MemoryEpochModeEpoch, Epoch: &epoch}, nil
	}
}

func ParseArchiveFilter(raw string) (ArchiveFilter, error) {
	value := strings.TrimSpace(strings.ToLower(raw))
	switch ArchiveFilter(value) {
	case "", ArchiveFilterExclude:
		return ArchiveFilterExclude, nil
	case ArchiveFilterInclude:
		return ArchiveFilterInclude, nil
	case ArchiveFilterOnly:
		return ArchiveFilterOnly, nil
	default:
		return "", fmt.Errorf("invalid archive filter %q; expected exclude, include, or only", raw)
	}
}

// AdminConversationQuery holds parameters for admin conversation listing.
type AdminConversationQuery struct {
	Mode            model.ConversationListMode
	Ancestry        model.ConversationAncestryFilter
	UserID          *string
	Archived        ArchiveFilter
	ArchivedAfter   *time.Time
	ArchivedBefore  *time.Time
	MetadataFilters []ConversationMetadataPredicate
	AfterCursor     *string
	Limit           int
	Sort            ConversationSort
}

// CreatedAtFilter constrains entries by their createdAt timestamp.
// Exactly one of Eq, After, Before, or a combination of After+Before may be set.
type CreatedAtFilter struct {
	After  *time.Time // createdAt >= After
	Before *time.Time // createdAt <= Before
	Eq     *time.Time // createdAt = Eq (exclusive with After/Before)
}

// EntryListQuery holds all parameters for user and admin entry listing.
type EntryListQuery struct {
	AfterCursor     *string
	BeforeCursor    *string
	Tail            bool
	UpToEntryID     *string
	Limit           int
	Channel         *model.Channel
	EpochFilter     *MemoryEpochFilter
	ClientID        *string
	AgentID         *string
	AllForks        bool
	FromSeq         *uint32
	CreatedAtFilter *CreatedAtFilter
}

// AdminMessageQuery holds parameters for admin entry listing.
type AdminMessageQuery struct {
	AfterCursor     *string
	BeforeCursor    *string
	Tail            bool
	UpToEntryID     *string
	Limit           int
	Channel         *model.Channel
	EpochFilter     *MemoryEpochFilter
	AllForks        bool
	FromSeq         *uint32
	CreatedAtFilter *CreatedAtFilter
}

// AdminSearchQuery holds parameters for admin search.
type AdminSearchQuery struct {
	Query           string
	UserID          *string
	Limit           int
	IncludeEntry    bool
	IncludeArchived bool
	AfterCursor     *string
}

// AdminAttachmentQuery holds parameters for admin attachment listing.
type AdminAttachmentQuery struct {
	UserID      *string
	EntryID     *uuid.UUID
	Status      string // linked|unlinked|expired|all
	AfterCursor *string
	Limit       int
}

// AdminAttachment is the admin API attachment representation.
type AdminAttachment struct {
	model.Attachment
	RefCount int64 `json:"refCount"`
}

type AdminTotalStats struct {
	Total int64 `json:"total"`
}

type AdminConversationGroupStats struct {
	Total            int64      `json:"total"`
	Archived         int64      `json:"archived"`
	OldestArchivedAt *time.Time `json:"oldestArchivedAt"`
}

type AdminOutboxStats struct {
	Total    int64      `json:"total"`
	OldestAt *time.Time `json:"oldestAt"`
}

type AdminStatsSummary struct {
	ConversationGroups AdminConversationGroupStats `json:"conversationGroups"`
	Conversations      AdminTotalStats             `json:"conversations"`
	Entries            AdminTotalStats             `json:"entries"`
	OutboxEvents       *AdminOutboxStats           `json:"outboxEvents"`
}

type AdminStatsSummaryProvider interface {
	AdminStatsSummary(ctx context.Context) (*AdminStatsSummary, error)
}

type ClientCheckpoint struct {
	ClientID    string          `json:"clientId"`
	ContentType string          `json:"contentType"`
	Value       json.RawMessage `json:"value"`
	Revision    string          `json:"revision"`
	UpdatedAt   time.Time       `json:"updatedAt"`
}

type AdminCheckpointStore interface {
	AdminGetCheckpoint(ctx context.Context, clientID string) (*ClientCheckpoint, error)
	AdminPutCheckpoint(ctx context.Context, checkpoint ClientCheckpoint) (*ClientCheckpoint, error)
}

// CheckpointCASWrite adds optimistic concurrency and lease ownership to a
// checkpoint update. ExpectedRevision and LeaseToken are opaque to callers.
type CheckpointCASWrite struct {
	Checkpoint       ClientCheckpoint
	ExpectedRevision string
	LeaseToken       string
}

// ClientCheckpointLease is the renewable ownership grant for one checkpoint.
// Token is returned only when a lease is acquired and is never persisted in
// plaintext by a store.
type ClientCheckpointLease struct {
	ClientID   string
	Token      string
	Generation uint64
	ExpiresAt  time.Time
}

// AdminCheckpointLeaseStore is the optional checkpoint extension used by
// single-owner processors. Legacy AdminPutCheckpoint calls remain
// last-write-wins while no unexpired lease exists.
type AdminCheckpointLeaseStore interface {
	AdminCheckpointStore
	AdminPutCheckpointCAS(ctx context.Context, write CheckpointCASWrite) (*ClientCheckpoint, error)
	AdminAcquireCheckpointLease(ctx context.Context, clientID, token string, ttl time.Duration) (*ClientCheckpointLease, error)
	AdminRenewCheckpointLease(ctx context.Context, clientID, token string, ttl time.Duration) (*ClientCheckpointLease, error)
	AdminReleaseCheckpointLease(ctx context.Context, clientID, token string) error
}

type DeletedConversationGroup struct {
	ConversationGroupID uuid.UUID
	ConversationIDs     []string
	MemberUserIDs       []string
}

// AttachmentUpdate defines mutable attachment fields.
type AttachmentUpdate struct {
	StorageKey  *string
	Filename    *string
	ContentType *string
	Size        *int64
	SHA256      *string
	Status      *string
	SourceURL   *string
	ExpiresAt   *time.Time
	EntryID     *uuid.UUID
}

// CreateAttachmentResult distinguishes a newly created pending attachment from
// an existing row that already has the caller-supplied ID.
type CreateAttachmentResult struct {
	Attachment *model.Attachment
	// Created is false when the row already existed. The existing row is
	// returned unchanged, including its AttemptID.
	Created bool
}

// AttachmentFinalize holds the values written when a pending attachment becomes
// ready. A nil ContentType or ExpiresAt leaves the stored value unchanged.
type AttachmentFinalize struct {
	StorageKey  string
	Size        int64
	SHA256      string
	ContentType *string
	ExpiresAt   *time.Time
}

// OwnershipTransferDto is the API representation of an ownership transfer.
type OwnershipTransferDto struct {
	ID                  uuid.UUID `json:"id"`
	ConversationGroupID uuid.UUID `json:"-"`
	ConversationID      string    `json:"conversationId"`
	FromUserID          string    `json:"fromUserId"`
	ToUserID            string    `json:"toUserId"`
	CreatedAt           time.Time `json:"createdAt"`
}

const MaxConversationMetadataPredicates = 5

type ConversationMetadataOperator string

const (
	ConversationMetadataEqual    ConversationMetadataOperator = "="
	ConversationMetadataNotEqual ConversationMetadataOperator = "!="
)

type ConversationMetadataPredicate struct {
	Key      string
	Operator ConversationMetadataOperator
	Value    string
}

// IsValidMetadataKey returns true if key contains only safe characters for use as
// a JSON object key in metadata filter paths (alphanumeric, underscore, hyphen).
// Dots are intentionally rejected because Postgres, SQLite, and MongoDB interpret
// dots differently in filter paths (Postgres: literal; SQLite/MongoDB: path separator),
// which would produce inconsistent cross-store behavior. Keys with other characters
// are rejected to prevent unexpected query behaviour.
func IsValidMetadataKey(key string) bool {
	if key == "" {
		return false
	}
	for _, r := range key {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-') {
			return false
		}
	}
	return true
}

// MemoryStore defines the primary data access interface for the memory service.
type MemoryStore interface {
	// InReadTx runs fn in a read transaction scope.
	InReadTx(ctx context.Context, fn func(context.Context) error) error
	// InWriteTx runs fn in a write transaction scope.
	InWriteTx(ctx context.Context, fn func(context.Context) error) error

	// Conversations
	CreateConversation(ctx context.Context, userID string, clientID string, title string, metadata map[string]interface{}, agentID *string, forkedAtConversationID *string, forkedAtEntryID *uuid.UUID) (*ConversationDetail, error)
	// CreateConversationWithID creates a conversation with the given ID. Used by gRPC AppendEntry for fork-on-append.
	// Returns CreateConversationResult to distinguish new creation from exact retry (following #528 pattern).
	CreateConversationWithID(ctx context.Context, userID string, clientID string, convID string, title string, metadata map[string]interface{}, agentID *string, forkedAtConversationID *string, forkedAtEntryID *uuid.UUID) (*CreateConversationResult, error)
	ListConversations(ctx context.Context, userID string, query *string, afterCursor *string, limit int, mode model.ConversationListMode, ancestry model.ConversationAncestryFilter, archived ArchiveFilter, metadataFilters []ConversationMetadataPredicate, sort ...ConversationSort) ([]ConversationSummary, *string, error)
	GetConversation(ctx context.Context, userID string, conversationID string) (*ConversationDetail, error)
	UpdateConversation(ctx context.Context, userID string, conversationID string, title *string, metadataPatch MetadataPatch) (*ConversationDetail, error)
	ArchiveConversation(ctx context.Context, userID string, conversationID string) error
	// ArchiveConversationIfNeeded and UnarchiveConversationIfNeeded are idempotent;
	// see the result types for the Changed/event contract.
	ArchiveConversationIfNeeded(ctx context.Context, userID string, conversationID string) (ArchiveConversationResult, error)
	UnarchiveConversation(ctx context.Context, userID string, conversationID string) error
	UnarchiveConversationIfNeeded(ctx context.Context, userID string, conversationID string) (UnarchiveConversationResult, error)
	// Memberships
	ListMemberships(ctx context.Context, userID string, conversationID string, afterCursor *string, limit int) ([]model.ConversationMembership, *string, error)
	ShareConversation(ctx context.Context, userID string, conversationID string, targetUserID string, accessLevel model.AccessLevel) (*model.ConversationMembership, error)
	UpdateMembership(ctx context.Context, userID string, conversationID string, memberUserID string, accessLevel model.AccessLevel) (*model.ConversationMembership, error)
	DeleteMembership(ctx context.Context, userID string, conversationID string, memberUserID string) error
	// GetGroupMemberUserIDs returns all user IDs with membership (any access level) in the given conversation group.
	GetGroupMemberUserIDs(ctx context.Context, conversationGroupID uuid.UUID) ([]string, error)

	// Forks
	ListForks(ctx context.Context, userID string, conversationID string, clientID *string) (*ConversationForkNavigation, error)
	ListChildConversations(ctx context.Context, userID string, conversationID string, afterCursor *string, limit int) ([]ConversationSummary, *string, error)

	// Ownership Transfers
	ListPendingTransfers(ctx context.Context, userID string, role string, afterCursor *string, limit int) ([]OwnershipTransferDto, *string, error)
	GetTransfer(ctx context.Context, userID string, transferID uuid.UUID) (*OwnershipTransferDto, error)
	CreateOwnershipTransfer(ctx context.Context, userID string, conversationID string, toUserID string) (*OwnershipTransferDto, error)
	AcceptTransfer(ctx context.Context, userID string, transferID uuid.UUID) error
	DeleteTransfer(ctx context.Context, userID string, transferID uuid.UUID) error

	// Entries
	GetEntries(ctx context.Context, userID string, conversationID string, query EntryListQuery) (*PagedEntries, error)
	GetEntriesBySequence(ctx context.Context, userID string, conversationID string, sequences []uint32) ([]model.Entry, error)
	// RecoverAppendBatch loads the reserved positions and completes missing ones
	// on non-atomic stores. The anchor comes from GetEntriesBySequence in this scope.
	RecoverAppendBatch(ctx context.Context, anchor model.Entry, request SequencedAppendRequest) (SequencedAppendMatch, error)
	AppendEntries(ctx context.Context, userID string, conversationID string, entries []CreateEntryRequest, clientID *string, agentID *string, epoch *int64) ([]model.Entry, error)
	// AppendEntriesBeforeUnarchive permits insertion while the conversation is archived.
	// Callers must derive this authority from a validated archived=false patch and must
	// unarchive only after insertion or exact duplicate recovery succeeds.
	AppendEntriesBeforeUnarchive(ctx context.Context, userID string, conversationID string, entries []CreateEntryRequest, clientID *string, agentID *string, epoch *int64) ([]model.Entry, error)
	GetEntryGroupID(ctx context.Context, entryID uuid.UUID) (uuid.UUID, error)
	SyncAgentEntry(ctx context.Context, userID string, conversationID string, entry CreateEntryRequest, clientID string, agentID *string) (*SyncResult, error)

	// Admin entry access
	AdminGetEntryByID(ctx context.Context, entryID uuid.UUID) (*model.Entry, error)

	// Indexing
	IndexEntries(ctx context.Context, entries []IndexEntryRequest) (*IndexConversationsResponse, error)
	ListUnindexedEntries(ctx context.Context, limit int, afterCursor *string) ([]model.Entry, *string, error)
	FindEntriesPendingVectorIndexing(ctx context.Context, limit int) ([]model.Entry, error)
	SetIndexedAt(ctx context.Context, entryID uuid.UUID, conversationGroupID uuid.UUID, indexedAt time.Time) error

	// Search
	ListConversationGroupIDs(ctx context.Context, userID string) ([]uuid.UUID, error)
	FetchSearchResultDetails(ctx context.Context, userID string, entryIDs []uuid.UUID, includeEntry bool) ([]SearchResult, error)
	SearchEntries(ctx context.Context, userID string, query string, afterCursor *string, limit int, includeEntry bool, groupByConversation bool) (*SearchResults, error)

	// Admin
	AdminListConversations(ctx context.Context, query AdminConversationQuery) ([]ConversationSummary, *string, error)
	AdminGetConversation(ctx context.Context, conversationID string) (*ConversationDetail, error)
	AdminSetConversationArchived(ctx context.Context, conversationID string, archived bool) error
	AdminGetEntries(ctx context.Context, conversationID string, query AdminMessageQuery) (*PagedEntries, error)
	AdminListMemberships(ctx context.Context, conversationID string, afterCursor *string, limit int) ([]model.ConversationMembership, *string, error)
	AdminListForks(ctx context.Context, conversationID string) (*ConversationForkNavigation, error)
	AdminListChildConversations(ctx context.Context, conversationID string, afterCursor *string, limit int) ([]ConversationSummary, *string, error)
	AdminSearchEntries(ctx context.Context, query AdminSearchQuery) (*SearchResults, error)
	AdminListAttachments(ctx context.Context, query AdminAttachmentQuery) ([]AdminAttachment, *string, error)
	AdminGetAttachment(ctx context.Context, attachmentID uuid.UUID) (*AdminAttachment, error)
	// AdminDeleteAttachment atomically deletes metadata and queues cleanup for
	// the storage key from the exact row deleted.
	AdminDeleteAttachment(ctx context.Context, attachmentID uuid.UUID) error

	// Attachments
	CreateAttachment(ctx context.Context, userID string, conversationID string, attachment model.Attachment) (*model.Attachment, error)
	// CreateAttachmentWithID creates an unlinked pending attachment (status
	// "uploading" or "downloading", no storage key) under a caller-supplied ID
	// and a fresh store-minted AttemptID. If a row with the ID already exists
	// and belongs to userID it is returned unchanged with Created=false. A row
	// owned by another user yields NotFoundError and reveals nothing about it.
	CreateAttachmentWithID(ctx context.Context, userID string, attachmentID uuid.UUID, attachment model.Attachment) (*CreateAttachmentResult, error)
	// FinalizeAttachment moves a pending attachment to "ready" in one conditional
	// write that matches the ID, owner and attempt ID while the status is still
	// "uploading" or "downloading". When nothing matches (finished, failed,
	// deleted or replaced under the same ID) it returns NotFoundError and
	// changes nothing; the caller owns the storage key it tried to commit.
	FinalizeAttachment(ctx context.Context, userID string, attachmentID uuid.UUID, attemptID uuid.UUID, finalize AttachmentFinalize) (*model.Attachment, error)
	// MarkAttachmentFailed moves a pending attachment to "failed" under the same
	// conditions as FinalizeAttachment. It reports whether a row changed; false is
	// not an error (the attempt already finished or was replaced).
	MarkAttachmentFailed(ctx context.Context, userID string, attachmentID uuid.UUID, attemptID uuid.UUID) (bool, error)
	// DeleteExpiredAttachment deletes the row only if its ID and attempt ID
	// (nil matches rows without one) are unchanged, it is unlinked, and its
	// expiry is in the past at deletion time. The storage-key blob delete is
	// queued in the same transaction only when a row was deleted. It reports
	// whether a row was deleted; false is a skip, not a failure.
	DeleteExpiredAttachment(ctx context.Context, attachmentID uuid.UUID, attemptID *uuid.UUID) (bool, error)
	CloneAttachment(ctx context.Context, userID string, sourceAttachmentID uuid.UUID) (*model.Attachment, error)
	UpdateAttachment(ctx context.Context, userID string, attachmentID uuid.UUID, update AttachmentUpdate) (*model.Attachment, error)
	LinkAttachmentToEntry(ctx context.Context, userID string, attachmentID uuid.UUID, entryID uuid.UUID) (*model.Attachment, error)
	GetAttachment(ctx context.Context, userID string, conversationID string, attachmentID uuid.UUID) (*model.Attachment, error)
	// DeleteAttachment atomically deletes metadata and queues cleanup for the
	// storage key from the exact row deleted.
	DeleteAttachment(ctx context.Context, userID string, conversationID string, attachmentID uuid.UUID) error

	// Eviction
	FindEvictableGroupIDs(ctx context.Context, filter ConversationEvictionFilter, limit int) ([]uuid.UUID, error)
	CountEvictableGroups(ctx context.Context, filter ConversationEvictionFilter) (int64, error)
	// LoadDeletedConversationGroups requires a write scope and expands started-child
	// descendants to whole fork groups, capturing their conversations and recipients.
	// Delete exactly the returned groups in the same scope.
	LoadDeletedConversationGroups(ctx context.Context, groupIDs []uuid.UUID) ([]DeletedConversationGroup, error)
	HardDeleteConversationGroups(ctx context.Context, groupIDs []uuid.UUID) error

	// Tasks
	CreateTask(ctx context.Context, taskType string, taskBody map[string]interface{}) error
	ClaimReadyTasks(ctx context.Context, limit int) ([]model.Task, error)
	DeleteTask(ctx context.Context, taskID uuid.UUID) error
	FailTask(ctx context.Context, taskID uuid.UUID, errMsg string, retryDelay time.Duration) error
	RegisterAttachmentBlobReference(ctx context.Context, storageKey string) error
	QueueAttachmentBlobDelete(ctx context.Context, storageKey string) error
	PrepareAttachmentBlobDelete(ctx context.Context, taskID uuid.UUID, storageKey string) (referenced bool, err error)
	CompleteAttachmentBlobDelete(ctx context.Context, taskID uuid.UUID) error

	// Admin attachment lookup by storage key (for token-based downloads)
	AdminGetAttachmentByStorageKey(ctx context.Context, storageKey string) (*AdminAttachment, error)
}

// CreateEntryRequest is the input for creating an entry.
type CreateEntryRequest struct {
	Content                 json.RawMessage `json:"content"`
	ContentType             string          `json:"contentType"`
	Channel                 string          `json:"channel"`
	IndexedContent          *string         `json:"indexedContent,omitempty"`
	Seq                     *uint32         `json:"seq,omitempty"`
	Role                    *string         `json:"role,omitempty"`
	UserID                  *string         `json:"userId,omitempty"`
	AgentID                 *string         `json:"agentId,omitempty"`
	ForkedAtConversationID  *string         `json:"forkedAtConversationId,omitempty"`
	ForkedAtEntryID         *uuid.UUID      `json:"forkedAtEntryId,omitempty"`
	StartedByConversationID *string         `json:"startedByConversationId,omitempty"`
	StartedByEntryID        *uuid.UUID      `json:"startedByEntryId,omitempty"`
}

// SyncResult is the result of a sync operation.
type SyncResult struct {
	Entry            *model.Entry `json:"entry,omitempty"`
	Epoch            *int64       `json:"epoch"`
	NoOp             bool         `json:"noOp"`
	EpochIncremented bool         `json:"epochIncremented"`
}

// IndexEntryRequest is the input for indexing an entry.
type IndexEntryRequest struct {
	EntryID        uuid.UUID `json:"entryId"`
	ConversationID string    `json:"conversationId"`
	IndexedContent string    `json:"indexedContent"`
}

// IndexConversationsResponse is the result of indexing.
type IndexConversationsResponse struct {
	Indexed int `json:"indexed"`
}

// Loader creates a MemoryStore from config.
type Loader func(ctx context.Context) (MemoryStore, error)

// Plugin represents a store plugin.
type Plugin struct {
	Name   string
	Loader Loader
	Flags  func(cfg *config.Config) []cli.Flag
	Apply  func(cfg *config.Config, cmd *cli.Command)
}

var plugins []Plugin

// Register adds a store plugin.
func Register(p Plugin) {
	plugins = append(plugins, p)
}

// Names returns all registered store plugin names.
func Names() []string {
	names := make([]string, len(plugins))
	for i, p := range plugins {
		names[i] = p.Name
	}
	return names
}

// Select returns the loader for the named store plugin.
func Select(name string) (Loader, error) {
	for _, p := range plugins {
		if p.Name == name {
			return p.Loader, nil
		}
	}
	return nil, fmt.Errorf("unknown store %q; valid: %v", name, Names())
}

// PluginFlags returns CLI flags contributed by all registered store plugins.
func PluginFlags(cfg *config.Config) []cli.Flag {
	var flags []cli.Flag
	for _, p := range plugins {
		if p.Flags != nil {
			flags = append(flags, p.Flags(cfg)...)
		}
	}
	return flags
}

// ApplyAll calls Apply on all registered plugins that define one.
func ApplyAll(cfg *config.Config, cmd *cli.Command) {
	for _, p := range plugins {
		if p.Apply != nil {
			p.Apply(cfg, cmd)
		}
	}
}
