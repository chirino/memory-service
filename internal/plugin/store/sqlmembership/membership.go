// Package sqlmembership implements membership changes shared by the SQL stores.
package sqlmembership

import (
	"github.com/chirino/memory-service/internal/model"
	registrystore "github.com/chirino/memory-service/internal/registry/store"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

func target(db *gorm.DB, groupID uuid.UUID, memberUserID string, caller model.AccessLevel) (*model.ConversationMembership, error) {
	var m model.ConversationMembership
	result := db.Where("conversation_group_id = ? AND user_id = ?", groupID, memberUserID).Limit(1).Find(&m)
	if result.Error != nil {
		return nil, result.Error
	}
	if result.RowsAffected == 0 {
		return nil, &registrystore.NotFoundError{Resource: "membership", ID: memberUserID}
	}
	if err := registrystore.CheckMembershipLevel(caller, m.AccessLevel); err != nil {
		return nil, err
	}
	return &m, nil
}

// Match the level we authorized so a concurrent promotion or ownership
// transfer cannot turn a permitted change into a write to a protected member.
func checkedMember(db *gorm.DB, m *model.ConversationMembership) *gorm.DB {
	return db.Where("conversation_group_id = ? AND user_id = ? AND access_level = ?", m.ConversationGroupID, m.UserID, m.AccessLevel)
}

func Update(db *gorm.DB, groupID uuid.UUID, memberUserID string, caller, level model.AccessLevel) (*model.ConversationMembership, error) {
	m, err := target(db, groupID, memberUserID, caller)
	if err != nil {
		return nil, err
	}
	result := checkedMember(db, m).Model(&model.ConversationMembership{}).Update("access_level", level)
	if result.Error != nil {
		return nil, result.Error
	}
	if result.RowsAffected == 0 {
		return nil, &registrystore.ForbiddenError{}
	}
	m.AccessLevel = level
	return m, nil
}

func Delete(db *gorm.DB, groupID uuid.UUID, memberUserID string, caller model.AccessLevel) error {
	m, err := target(db, groupID, memberUserID, caller)
	if err != nil {
		return err
	}
	// Removing the pending transfer recipient cancels the transfer.
	if err := db.Where("conversation_group_id = ? AND to_user_id = ?", groupID, memberUserID).Delete(&model.OwnershipTransfer{}).Error; err != nil {
		return err
	}
	result := checkedMember(db, m).Delete(&model.ConversationMembership{})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return &registrystore.ForbiddenError{}
	}
	return nil
}
