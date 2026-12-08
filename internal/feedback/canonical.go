package feedback

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
	"unicode"
)

// CanonicalIdempotencyKey hashes the normalized request identity.
//
// Runtime metadata (wall clock, seq, projected state hash) is intentionally
// excluded so a retry from another process computes the same key.
//
// The actor IS part of the identity: two different users voting on the same
// Feishu card (or the same trace) are two different requests and must both be
// appended to the chain. Zeroing the actor made the second vote look like a
// retry of the first one and silently swallowed it.
func CanonicalIdempotencyKey(event Event) (string, error) {
	normalized, err := normalizeEventForKey(event)
	if err != nil {
		return "", err
	}
	data, err := CanonicalJSON(normalized)
	if err != nil {
		return "", fmt.Errorf("feedback: canonical idempotency key: %w", err)
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

// IdempotencyKey returns an explicit key or the canonical request hash.
func IdempotencyKey(event Event) (string, error) {
	if key := strings.TrimSpace(event.IdempotencyKey); key != "" {
		if len(key) > 512 {
			return "", fmt.Errorf("feedback: idempotency_key too long")
		}
		return key, nil
	}
	return CanonicalIdempotencyKey(event)
}

func normalizeEventForKey(event Event) (Event, error) {
	event.Op = strings.TrimSpace(event.Op)
	event.SchemaVersion = strings.TrimSpace(event.SchemaVersion)
	event.TraceID = strings.TrimSpace(event.TraceID)
	event.Type = strings.TrimSpace(event.Type)
	event.EntityID = strings.TrimSpace(event.EntityID)
	event.FactKey = strings.TrimSpace(event.FactKey)
	event.FeedbackScope = strings.TrimSpace(event.FeedbackScope)
	event.ExpectedAction = strings.TrimSpace(event.ExpectedAction)
	event.CorrectionKind = strings.TrimSpace(event.CorrectionKind)
	event.CorrelationID = strings.TrimSpace(event.CorrelationID)
	event.ScopeMarker = strings.TrimSpace(event.ScopeMarker)
	if event.ExpectedEntryVersion > 0 {
		event.ExpectedEntryVersionSet = true
	}
	if event.ExpectedStateVersion > 0 {
		event.ExpectedStateVersionSet = true
	}
	event.IdempotencyKey = ""
	// The actor stays part of the identity (see CanonicalIdempotencyKey).
	event.Actor = strings.TrimSpace(event.Actor)
	event.Timestamp = 0
	event.StateVersion = 0
	event.StateHash = ""
	event.DerivedFromSeq = 0
	event.Applied = false
	event.ReasonCodes = nil
	event.CacheEpoch = 0
	event.InvalidationRequired = false
	event.ShadowValidated = false
	event.StaleBinding = false
	// Verdict is derived from the two metric arms. RollbackTo is the request
	// target itself and therefore remains part of the canonical identity.
	event.Verdict = ""

	refs := make([]TargetRef, 0, len(event.TargetRefs))
	seen := map[string]bool{}
	for _, ref := range event.TargetRefs {
		ref.Ref = strings.TrimSpace(ref.Ref)
		ref.EntryID = strings.TrimSpace(ref.EntryID)
		ref.ContentHash = strings.TrimSpace(ref.ContentHash)
		ref.Scope = strings.TrimSpace(ref.Scope)
		ref.ProjectID = strings.TrimSpace(ref.ProjectID)
		ref.Doc = strings.TrimSpace(ref.Doc)
		identity := ref.Ref + "\x00" + ref.EntryID + "\x00" + ref.ContentHash + "\x00" + ref.Doc
		if seen[identity] {
			continue
		}
		seen[identity] = true
		refs = append(refs, ref)
	}
	sort.Slice(refs, func(i, j int) bool {
		if refs[i].Ref != refs[j].Ref {
			return refs[i].Ref < refs[j].Ref
		}
		if refs[i].EntryID != refs[j].EntryID {
			return refs[i].EntryID < refs[j].EntryID
		}
		return refs[i].ContentHash < refs[j].ContentHash
	})
	event.TargetRefs = refs
	if event.TargetRefs == nil {
		event.TargetRefs = []TargetRef{}
	}
	return event, nil
}

// ValidateScope accepts only the three scope forms understood by Claims.
func ValidateScope(scope string) error {
	scope = strings.TrimSpace(scope)
	if scope == "" {
		return fmt.Errorf("feedback: feedback_scope required")
	}
	if strings.IndexFunc(scope, unicode.IsSpace) >= 0 {
		return fmt.Errorf("feedback: invalid feedback_scope %q", scope)
	}
	switch {
	case scope == "global":
		return nil
	case strings.HasPrefix(scope, "project:"):
		if strings.TrimPrefix(scope, "project:") != "" {
			return nil
		}
	case strings.HasPrefix(scope, "org:"):
		if strings.TrimPrefix(scope, "org:") != "" {
			return nil
		}
	}
	return fmt.Errorf("feedback: invalid feedback_scope %q", scope)
}

// ValidateEvent validates the canonical event contract without I/O.
func ValidateEvent(event Event) error {
	switch event.Op {
	case OpFeedback:
		if strings.TrimSpace(event.Type) == "" {
			return fmt.Errorf("feedback: type required")
		}
		if event.Legacy || event.ScopeMarker == LegacyNoScope || event.FeedbackScope == "" {
			// Legacy payloads remain audit-only and deliberately retain the old
			// permissive type behavior.
			return nil
		}
		if err := ValidateScope(event.FeedbackScope); err != nil {
			return err
		}
		switch event.Type {
		case TypeUp, TypeDown, TypeCorrection, TypeGap, TypeConfirm:
		default:
			return fmt.Errorf("feedback: unsupported type %q", event.Type)
		}
		if event.ExpectedAction != "" {
			switch event.ExpectedAction {
			case "A0", "A1", "A2", "A3", "A4":
			default:
				return fmt.Errorf("feedback: invalid expected_action %q", event.ExpectedAction)
			}
		}
		if event.Type == TypeCorrection {
			if strings.TrimSpace(event.CorrectionContent) == "" {
				return fmt.Errorf("feedback: correction_content required")
			}
			if event.CorrectionKind != CorrectionSupersede && event.CorrectionKind != CorrectionConflict {
				return fmt.Errorf("feedback: correction_kind must be supersede|conflict")
			}
		}
		if event.Type != TypeGap && len(event.TargetRefs) == 0 {
			return fmt.Errorf("feedback: target_refs required for %s", event.Type)
		}
		for _, ref := range event.TargetRefs {
			if strings.TrimSpace(ref.Ref) == "" {
				return fmt.Errorf("feedback: target ref required")
			}
			if event.Type != TypeGap && (ref.EntryID == "" || ref.ContentHash == "" || ref.EntryVersion <= 0) {
				return fmt.Errorf("feedback: target ref must bind an entry snapshot")
			}
		}
		return nil
	case OpFeedbackRegression:
		if err := ValidateScope(event.FeedbackScope); err != nil {
			return err
		}
		if event.Baseline == nil || event.Candidate == nil {
			return fmt.Errorf("feedback: regression requires baseline and candidate metrics")
		}
		return nil
	case OpFeedbackRollback:
		if err := ValidateScope(event.FeedbackScope); err != nil {
			return err
		}
		if event.RollbackTo < 0 {
			return fmt.Errorf("feedback: rollback_to must be non-negative")
		}
		return nil
	default:
		return fmt.Errorf("feedback: unsupported op %q", event.Op)
	}
}
