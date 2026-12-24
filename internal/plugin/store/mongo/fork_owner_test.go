//go:build !nomongo

package mongo

import (
	"testing"

	"github.com/chirino/memory-service/internal/model"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// Older forks store their creator as the owner. They must still accept exact
// retries, and must not pass that owner on to new forks.
func TestForkOwnerWithOlderForks(t *testing.T) {
	_, s, ctx := setupTestMongoStore(t, false)

	parent, err := s.CreateConversation(ctx, "alice", "app", "root", nil, nil, nil, nil)
	require.NoError(t, err)
	_, err = s.ShareConversation(ctx, "alice", parent.ID, "bob", model.AccessLevelWriter)
	require.NoError(t, err)
	_, err = s.CreateConversationWithID(ctx, "bob", "app", "old-fork", "fork", nil, nil, &parent.ID, nil)
	require.NoError(t, err)
	_, err = s.conversations().UpdateByID(ctx, "old-fork", bson.M{"$set": bson.M{"owner_user_id": "bob"}})
	require.NoError(t, err)

	retry, err := s.CreateConversationWithID(ctx, "bob", "app", "old-fork", "fork", nil, nil, &parent.ID, nil)
	require.NoError(t, err)
	require.True(t, retry.ExactRetry)

	oldForkID := "old-fork"
	nested, err := s.CreateConversationWithID(ctx, "bob", "app", "new-fork", "fork", nil, nil, &oldForkID, nil)
	require.NoError(t, err)
	require.Equal(t, "alice", nested.Conversation.OwnerUserID)
}
