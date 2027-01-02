package cli

import (
	"time"

	internalplan "github.com/sparrow-agent/sparrow-agent/internal/plan"
	"github.com/sparrow-agent/sparrow-agent/internal/session"
	pubsession "github.com/sparrow-agent/sparrow-agent/session"
)

// PersistPlanState appends a custom sparrow.plan_state entry descending from
// parentLeafID when the session is already persisted on disk. It returns the
// new leaf ID (or parentLeafID unchanged if persistence was skipped).
func PersistPlanState(store *session.Store, sessionID, parentLeafID string, st internalplan.PersistedState) (string, error) {
	if store == nil || store.Public() == nil || sessionID == "" {
		return parentLeafID, nil
	}
	raw, err := internalplan.EncodeState(st)
	if err != nil {
		return parentLeafID, err
	}
	entry := pubsession.Entry{
		ID:        pubsession.NewEntryID(),
		ParentID:  parentLeafID,
		Timestamp: time.Now().UTC(),
		Type:      pubsession.EntryTypeCustom,
		Custom: &pubsession.CustomData{
			CustomType: pubsession.PlanStateCustomType,
			Data:       raw,
		},
	}
	appended, err := store.Public().Append(sessionID, entry)
	if err != nil {
		return parentLeafID, err
	}
	if len(appended) == 0 {
		return parentLeafID, nil
	}
	return appended[len(appended)-1].ID, nil
}

// LoadPlanState resolves the latest valid sparrow.plan_state entry along the
// specified branch (or the session's active leaf when leafID is empty).
func LoadPlanState(store *session.Store, sessionID, leafID string) (internalplan.PersistedState, bool) {
	if store == nil || store.Public() == nil || sessionID == "" {
		return internalplan.PersistedState{Mode: internalplan.ModeDefault}, false
	}
	res, err := store.Public().ResolveBranch(sessionID, leafID)
	if err != nil || res == nil {
		return internalplan.PersistedState{Mode: internalplan.ModeDefault}, false
	}
	return internalplan.ResolveFromPath(res.Path)
}
