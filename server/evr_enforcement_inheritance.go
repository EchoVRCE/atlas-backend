package server

import (
	"slices"
	"time"

	"github.com/heroiclabs/nakama-common/runtime"
)

// InheritedSuspensionStatus is where an inherited suspension stands in the
// guild that inherits it.
type InheritedSuspensionStatus string

const (
	// InheritedSuspensionApplied: the guild does not require review, so the
	// suspension applies automatically.
	InheritedSuspensionApplied InheritedSuspensionStatus = "applied"
	// InheritedSuspensionPending: waiting for a decision. Either it was never
	// reviewed, or the source guild made it harsher after it was approved; in
	// the latter case the terms that were approved still apply.
	InheritedSuspensionPending InheritedSuspensionStatus = "pending"
	// InheritedSuspensionApproved: reviewed, and applies.
	InheritedSuspensionApproved InheritedSuspensionStatus = "approved"
	// InheritedSuspensionRejected: rejected or voided by the inheriting guild.
	InheritedSuspensionRejected InheritedSuspensionStatus = "rejected"
)

// InheritedSuspensionReview is the inheriting guild's decision on one of its
// source guilds' suspensions. It affects the inheriting guild only.
type InheritedSuspensionReview struct {
	GroupID           string    `json:"group_id"` // The inheriting guild that made the decision
	RecordID          string    `json:"record_id"`
	Approved          bool      `json:"approved"`
	ReviewerUserID    string    `json:"reviewer_user_id"`
	ReviewerDiscordID string    `json:"reviewer_discord_id"`
	ReviewedAt        time.Time `json:"reviewed_at"`
	Notes             string    `json:"notes,omitempty"`

	// The terms as they stood when reviewed. An approval never extends to
	// harsher terms the source guild sets later.
	Expiry              time.Time `json:"suspension_expiry"`
	AllowPrivateLobbies bool      `json:"allow_private_lobbies"`
}

// GetInheritanceReview returns childGroupID's decision on a source guild's record.
func (s *GuildEnforcementJournal) GetInheritanceReview(childGroupID, recordID string) (InheritedSuspensionReview, bool) {
	review, ok := s.InheritanceReviews[childGroupID][recordID]
	return review, ok
}

func (s *GuildEnforcementJournal) setInheritanceReview(review InheritedSuspensionReview) {
	if s.InheritanceReviews == nil {
		s.InheritanceReviews = make(map[string]map[string]InheritedSuspensionReview)
	}
	if s.InheritanceReviews[review.GroupID] == nil {
		s.InheritanceReviews[review.GroupID] = make(map[string]InheritedSuspensionReview)
	}
	s.InheritanceReviews[review.GroupID][review.RecordID] = review
}

// mergeInheritanceReviews folds stored reviews into s, for mergeStored. The
// most recent decision on a record wins; s wins ties, being the write in flight.
func (s *GuildEnforcementJournal) mergeInheritanceReviews(stored *GuildEnforcementJournal) {
	for _, byRecordID := range stored.InheritanceReviews {
		for _, review := range byRecordID {
			if local, ok := s.GetInheritanceReview(review.GroupID, review.RecordID); !ok || review.ReviewedAt.After(local.ReviewedAt) {
				s.setInheritanceReview(review)
			}
		}
	}
}

// resolveInheritedSuspension decides whether a source guild's active suspension
// applies in childGroupID, and on what terms. It is the single source of truth
// for the join checks, the kick scope and the review queue.
func (s *GuildEnforcementJournal) resolveInheritedSuspension(childGroupID string, record GuildEnforcementRecord, reviewRequired bool) (effective GuildEnforcementRecord, applies bool, status InheritedSuspensionStatus) {
	review, reviewed := s.GetInheritanceReview(childGroupID, record.ID)
	switch {
	case s.IsVoid(childGroupID, record.ID), reviewed && !review.Approved:
		return record, false, InheritedSuspensionRejected
	case !reviewRequired:
		return record, true, InheritedSuspensionApplied
	case !reviewed:
		return record, false, InheritedSuspensionPending
	}

	status = InheritedSuspensionApproved
	effective = record
	if record.Expiry.After(review.Expiry) {
		effective.Expiry = review.Expiry
		status = InheritedSuspensionPending
	}
	if review.AllowPrivateLobbies && !record.AllowPrivateLobbies {
		effective.AllowPrivateLobbies = true
		status = InheritedSuspensionPending
	}
	return effective, !effective.IsExpired(), status
}

// isActiveSuspension reports whether a record currently suspends the player in
// the guild that issued it.
func (s *GuildEnforcementJournal) isActiveSuspension(record GuildEnforcementRecord, groupID string) bool {
	return record.IsSuspension() && !record.IsExpired() && !s.IsVoid(groupID, record.ID)
}

// activeInheritedSuspension returns the longest suspension from sourceGroupID
// that applies in childGroupID. Every active record is considered, not just the
// source guild's longest: that one may be pending or rejected here while a
// shorter one applies.
func (s *GuildEnforcementJournal) activeInheritedSuspension(sourceGroupID, childGroupID string, reviewRequired bool) (longest GuildEnforcementRecord, found bool) {
	for _, r := range s.RecordsByGroupID[sourceGroupID] {
		if !s.isActiveSuspension(r, sourceGroupID) {
			continue
		}
		effective, applies, _ := s.resolveInheritedSuspension(childGroupID, r, reviewRequired)
		if applies && (!found || effective.Expiry.After(longest.Expiry)) {
			longest, found = effective, true
		}
	}
	return longest, found
}

// InheritedSuspension is one row of a guild's inherited-suspension queue.
type InheritedSuspension struct {
	UserID        string                     `json:"user_id"`
	SourceGroupID string                     `json:"source_group_id"`
	RecordID      string                     `json:"record_id"`
	Status        InheritedSuspensionStatus  `json:"status"`
	Applies       bool                       `json:"applies"`          // Whether the player is suspended in the inheriting guild right now
	Review        *InheritedSuspensionReview `json:"review,omitempty"` // The latest decision, if any
}

// inheritedSuspensions lists the active suspensions childGroupID can inherit
// from sourceGroupIDs, with the matching records.
//
// Records are returned whole, moderator notes included, so the inheriting
// guild's moderators can judge them without access to the source guild.
// hideNotes reports records whose notes the caller must not see; nil hides none.
func (s *GuildEnforcementJournal) inheritedSuspensions(childGroupID string, sourceGroupIDs []string, reviewRequired bool, hideNotes func(GuildEnforcementRecord) bool) (rows []InheritedSuspension, records map[string][]GuildEnforcementRecord) {
	records = make(map[string][]GuildEnforcementRecord)
	for _, sourceGroupID := range sourceGroupIDs {
		if _, seen := records[sourceGroupID]; seen || sourceGroupID == childGroupID {
			continue
		}
		for _, r := range s.RecordsByGroupID[sourceGroupID] {
			if !s.isActiveSuspension(r, sourceGroupID) {
				continue
			}
			_, applies, status := s.resolveInheritedSuspension(childGroupID, r, reviewRequired)
			row := InheritedSuspension{
				UserID:        s.UserID,
				SourceGroupID: sourceGroupID,
				RecordID:      r.ID,
				Status:        status,
				Applies:       applies,
			}
			if review, ok := s.GetInheritanceReview(childGroupID, r.ID); ok {
				row.Review = &review
			}
			rows = append(rows, row)

			if hideNotes != nil && hideNotes(r) {
				r.AuditorNotes = ""
				r.EditLog = nil
			}
			records[sourceGroupID] = append(records[sourceGroupID], r)
		}
	}
	return rows, records
}

// reviewInheritedSuspension records childGroupID's decision on a suspension
// from one of sourceGroupIDs. A decision may be changed by reviewing again.
func (s *GuildEnforcementJournal) reviewInheritedSuspension(childGroupID string, sourceGroupIDs []string, recordID string, approved bool, reviewerUserID, reviewerDiscordID, notes string) (InheritedSuspensionReview, error) {
	var record *GuildEnforcementRecord
	var sourceGroupID string
	for _, id := range slices.Compact(slices.Clone(sourceGroupIDs)) {
		if id == childGroupID {
			continue
		}
		if record = s.GetRecord(id, recordID); record != nil {
			sourceGroupID = id
			break
		}
	}
	if record == nil {
		return InheritedSuspensionReview{}, runtime.NewError("inherited suspension not found", StatusNotFound)
	}
	if !s.isActiveSuspension(*record, sourceGroupID) {
		return InheritedSuspensionReview{}, runtime.NewError("this suspension is no longer active", StatusInvalidArgument)
	}
	if s.IsVoid(childGroupID, recordID) {
		return InheritedSuspensionReview{}, runtime.NewError("this suspension has already been voided in this guild", StatusInvalidArgument)
	}

	review := InheritedSuspensionReview{
		GroupID:             childGroupID,
		RecordID:            recordID,
		Approved:            approved,
		ReviewerUserID:      reviewerUserID,
		ReviewerDiscordID:   reviewerDiscordID,
		ReviewedAt:          time.Now().UTC(),
		Notes:               notes,
		Expiry:              record.Expiry,
		AllowPrivateLobbies: record.AllowPrivateLobbies,
	}
	s.setInheritanceReview(review)
	return review, nil
}
