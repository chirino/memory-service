package store

import "github.com/chirino/memory-service/internal/model"

// CheckMembershipLevel applies to both the member's current level and any
// proposed grant. Only an ownership transfer can change an owner membership.
func CheckMembershipLevel(caller, level model.AccessLevel) error {
	switch level {
	case model.AccessLevelReader, model.AccessLevelWriter:
		if caller.IsAtLeast(model.AccessLevelManager) {
			return nil
		}
	case model.AccessLevelManager:
		if caller == model.AccessLevelOwner {
			return nil
		}
	}
	return &ForbiddenError{}
}

// CheckMembershipGrant validates a proposed grant on both create and update.
func CheckMembershipGrant(userID, memberUserID string, caller, level model.AccessLevel) error {
	if userID == memberUserID {
		return &ForbiddenError{}
	}
	if level == model.AccessLevelOwner {
		return &ValidationError{Field: "accessLevel", Message: "cannot set owner access; use ownership transfer"}
	}
	return CheckMembershipLevel(caller, level)
}
