package server

// "Everyone has it": a website cosmetic can be owned by every player instead of only the members a manager gives it
// to. Such items join the default cosmetics (cosmeticDefaults), in both modes, for the whole process. A player only
// sees the item where their index carries it (their guild's own items, and items their guild added), so in effect
// everyone who can see it owns it.
//
// The set is rebuilt from the AtlasCDN store at boot and after every change the site makes (create, delete, toggle).

import (
	"context"
	"net/http"
	"sync"
)

var everyoneCosmetics struct {
	sync.RWMutex
	names map[string]bool
}

// everyoneCosmeticNames: a copy of the current set.
func everyoneCosmeticNames() map[string]bool {
	everyoneCosmetics.RLock()
	defer everyoneCosmetics.RUnlock()
	out := make(map[string]bool, len(everyoneCosmetics.names))
	for n := range everyoneCosmetics.names {
		out[n] = true
	}
	return out
}

func setEveryoneCosmetics(names map[string]bool) {
	everyoneCosmetics.Lock()
	everyoneCosmetics.names = names
	everyoneCosmetics.Unlock()
}

// refreshEveryone rebuilds the set from the stored assets.
func (s *AssetSite) refreshEveryone(ctx context.Context) {
	if s.cdn == nil {
		return
	}
	assets, err := s.cdn.store.Assets(ctx)
	if err != nil {
		s.logger.WithField("error", err).Warn("asset site: everyone-owned cosmetics not refreshed")
		return
	}
	names := map[string]bool{}
	for _, a := range assets {
		if a.Item != nil && a.Item.Everyone && a.Item.InternalName != "" {
			names[a.Item.InternalName] = true
		}
	}
	setEveryoneCosmetics(names)
}

// setEveryone: POST api/guilds/<gid>/assets/<id>/everyone {everyone}: every player owns the guild's item, or not.
func (s *AssetSite) setEveryone(w http.ResponseWriter, r *http.Request, sc siteCtx, id string) {
	var req struct {
		Everyone bool `json:"everyone"`
	}
	if err := readSiteJSON(r, &req); err != nil {
		cdnError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	a := s.ownAsset(w, r, sc, id)
	if a == nil {
		return
	}
	if a.Item == nil {
		cdnError(w, http.StatusBadRequest, "only cosmetics can be owned")
		return
	}
	a.Item.Everyone = req.Everyone
	if err := s.cdn.store.PutAsset(r.Context(), *a); err != nil {
		cdnError(w, http.StatusInternalServerError, "storage unavailable")
		return
	}
	s.refreshEveryone(r.Context())
	s.dir.RefreshAllProfiles() // players in game own (or lose) it now
	s.logger.WithFields(map[string]any{"uid": sc.user.UserID, "item": a.Item.InternalName, "everyone": req.Everyone}).Info("asset site: everyone-owned changed")
	cdnJSON(w, http.StatusOK, map[string]any{"asset_id": id, "everyone": req.Everyone})
}
