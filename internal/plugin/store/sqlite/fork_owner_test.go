//go:build !nosqlite

package sqlite

import (
	"context"
	"testing"

	"github.com/chirino/memory-service/internal/model"
	"github.com/stretchr/testify/require"
)

// Older forks store their creator as the owner. They must still accept exact
// retries, and must not pass that owner on to new forks.
func TestForkOwnerWithOlderForks(t *testing.T) {
	store, ctx := newAttachmentTaskSQLiteStore(t)
	s := store.(*SQLiteStore)

	require.NoError(t, store.InWriteTx(ctx, func(ctx context.Context) error {
		parent, err := s.CreateConversation(ctx, "alice", "app", "root", nil, nil, nil, nil)
		require.NoError(t, err)
		_, err = s.ShareConversation(ctx, "alice", parent.ID, "bob", model.AccessLevelWriter)
		require.NoError(t, err)
		_, err = s.CreateConversationWithID(ctx, "bob", "app", "old-fork", "fork", nil, nil, &parent.ID, nil)
		require.NoError(t, err)
		require.NoError(t, s.writeDBFor(ctx, "test").Model(&model.Conversation{}).Where("id = ?", "old-fork").Update("owner_user_id", "bob").Error)

		retry, err := s.CreateConversationWithID(ctx, "bob", "app", "old-fork", "fork", nil, nil, &parent.ID, nil)
		require.NoError(t, err)
		require.True(t, retry.ExactRetry)

		oldForkID := "old-fork"
		nested, err := s.CreateConversationWithID(ctx, "bob", "app", "new-fork", "fork", nil, nil, &oldForkID, nil)
		require.NoError(t, err)
		require.Equal(t, "alice", nested.Conversation.OwnerUserID)
		return nil
	}))
}
