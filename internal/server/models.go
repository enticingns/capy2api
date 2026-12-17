package server

import (
	"context"
	"log"
	"net/http"
	"sync"
	"time"

	"capy2api/internal/upstream"
)

const (
	// modelCacheTTL is how long a discovered model list is considered fresh.
	modelCacheTTL = 10 * time.Minute
	// modelRetryBackoff keeps a failed discovery from being retried on every
	// single request.
	modelRetryBackoff = 30 * time.Second
)

// acctModels is one account's cached catalog/free-model discovery.
type acctModels struct {
	free    []upstream.FreeModel
	freeAt  time.Time
	freeTry time.Time
	freeErr error

	all    []upstream.Model
	allAt  time.Time
	allTry time.Time
	allErr error
}

// modelCache keeps discovered model lists per account. A failed refresh keeps
// the previous list; discovery results are never smeared across accounts.
type modelCache struct {
	ttl  time.Duration
	mu   sync.Mutex
	per  map[string]*acctModels
	seed int
}

func newModelCache(ttl time.Duration) *modelCache {
	if ttl <= 0 {
		ttl = modelCacheTTL
	}
	return &modelCache{ttl: ttl, per: map[string]*acctModels{}}
}

func (c *modelCache) fresh(at, now time.Time) bool {
	return !at.IsZero() && now.Sub(at) < c.ttl
}

func (c *modelCache) setFree(uid string, free []upstream.FreeModel, err error) {
	now := time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	m := c.per[uid]
	if m == nil {
		m = &acctModels{}
		c.per[uid] = m
	}
	m.freeTry = now
	if err == nil || len(free) > 0 {
		m.free = append([]upstream.FreeModel(nil), free...)
		m.freeAt = now
	}
	m.freeErr = err
}

func (c *modelCache) setAll(uid string, all []upstream.Model, err error) {
	now := time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	m := c.per[uid]
	if m == nil {
		m = &acctModels{}
		c.per[uid] = m
	}
	m.allTry = now
	if err == nil || len(all) > 0 {
		m.all = append([]upstream.Model(nil), all...)
		m.allAt = now
	}
	m.allErr = err
}

func (c *modelCache) mergedFree() (list []upstream.FreeModel, lastAt time.Time, lastErr error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	seen := map[string]int{}
	for _, m := range c.per {
		if m.freeAt.After(lastAt) {
			lastAt = m.freeAt
		}
		if m.freeErr != nil {
			lastErr = m.freeErr
		}
		for _, f := range m.free {
			if i, ok := seen[f.ID]; ok {
				if f.Ads && !list[i].Ads {
					list[i].Ads = true
				}
				continue
			}
			seen[f.ID] = len(list)
			list = append(list, f)
		}
	}
	return list, lastAt, lastErr
}

func (c *modelCache) mergedAll() (list []upstream.Model, lastAt time.Time, lastErr error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	seen := map[string]bool{}
	for _, m := range c.per {
		if m.allAt.After(lastAt) {
			lastAt = m.allAt
		}
		if m.allErr != nil {
			lastErr = m.allErr
		}
		for _, model := range m.all {
			if seen[model.ID] {
				continue
			}
			seen[model.ID] = true
			list = append(list, model)
		}
	}
	return list, lastAt, lastErr
}

// staleAccounts returns account ids that need discovery, rotated so repeated
// refreshes do not always start with the same account.
func (c *modelCache) staleAccounts(uids []string, adsOnly bool) []string {
	now := time.Now()
	backoff := modelRetryBackoff
	if c.ttl < backoff {
		backoff = c.ttl
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []string
	for _, uid := range uids {
		m := c.per[uid]
		var at, try time.Time
		var err error
		if m != nil {
			if adsOnly {
				at, try, err = m.freeAt, m.freeTry, m.freeErr
			} else {
				at, try, err = m.allAt, m.allTry, m.allErr
			}
		}
		if c.fresh(at, now) {
			continue
		}
		if err != nil && !try.IsZero() && now.Sub(try) < backoff {
			continue
		}
		out = append(out, uid)
	}
	if len(out) > 1 {
		c.seed = (c.seed + 1) % len(out)
		out = append(out[c.seed:], out[:c.seed]...)
	}
	return out
}

func (c *modelCache) status() map[string]any {
	now := time.Now()
	free, freeAt, freeErr := c.mergedFree()
	all, allAt, allErr := c.mergedAll()
	c.mu.Lock()
	defer c.mu.Unlock()
	accounts := make(map[string]any, len(c.per))
	for uid, m := range c.per {
		row := map[string]any{}
		if !m.freeAt.IsZero() {
			row["free_count"] = len(m.free)
			row["free_age_s"] = int(now.Sub(m.freeAt).Seconds())
		}
		if m.freeErr != nil {
			row["free_error"] = m.freeErr.Error()
		}
		if !m.allAt.IsZero() {
			row["all_count"] = len(m.all)
			row["all_age_s"] = int(now.Sub(m.allAt).Seconds())
		}
		if m.allErr != nil {
			row["all_error"] = m.allErr.Error()
		}
		accounts[uid] = row
	}
	out := map[string]any{
		"free_count": len(free),
		"all_count":  len(all),
		"ttl_s":      int(c.ttl.Seconds()),
		"accounts":   accounts,
	}
	if !freeAt.IsZero() {
		out["free_at"] = freeAt.UTC().Format(time.RFC3339)
		out["free_stale"] = !c.fresh(freeAt, now)
	}
	if freeErr != nil {
		out["free_error"] = freeErr.Error()
	}
	if !allAt.IsZero() {
		out["all_at"] = allAt.UTC().Format(time.RFC3339)
		out["all_stale"] = !c.fresh(allAt, now)
	}
	if allErr != nil {
		out["all_error"] = allErr.Error()
	}
	return out
}

// discoveryEnabled reports whether /v1/models is answered from discovery.
func (s *Server) discoveryEnabled() bool {
	return s.cfg.Models.AdsOnly && len(s.cfg.Models.Allow) == 0
}

// modelFilter returns the model id Acquire should filter on, or "" when
// selection should not be restricted (manual allow list / allow_unknown).
func (s *Server) modelFilter(model string) string {
	if s.cfg.Models.AllowUnknown || len(s.cfg.Models.Allow) > 0 {
		return ""
	}
	return model
}

// refreshModels refreshes stale account caches, single-flight. It is used both
// by background refresher and on-demand discovery.
func (s *Server) refreshModels(ctx context.Context, adsOnly bool) error {
	s.refreshMu.Lock()
	if s.refreshing {
		ch := s.refreshCh
		s.refreshMu.Unlock()
		select {
		case <-ch:
			s.refreshMu.Lock()
			err := s.refreshErr
			s.refreshMu.Unlock()
			return err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	stale := s.models.staleAccounts(s.pool.UIDs(), adsOnly)
	if len(stale) == 0 {
		s.refreshMu.Unlock()
		return nil
	}
	s.refreshing = true
	ch := make(chan struct{})
	s.refreshCh = ch
	s.refreshMu.Unlock()

	var firstErr error
	for _, uid := range stale {
		if err := s.refreshAccountModels(ctx, uid, adsOnly); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			log.Printf("models: refresh %s failed: %v", uid, err)
		}
		if ctx.Err() != nil {
			if firstErr == nil {
				firstErr = ctx.Err()
			}
			break
		}
	}

	s.refreshMu.Lock()
	s.refreshing = false
	s.refreshErr = firstErr
	close(ch)
	s.refreshMu.Unlock()
	return firstErr
}

func (s *Server) refreshAccountModels(ctx context.Context, uid string, adsOnly bool) error {
	l, err := s.pool.AcquireOne(ctx, uid)
	if err != nil {
		return err
	}
	defer l.Release()

	acc := l.Acc
	jwt, err := s.auth.SessionJWT(ctx, acc.UID, acc.SessionID, acc.ClientJWT)
	if err != nil {
		l.NoteResult(err)
		s.recordModelErr(uid, adsOnly, err)
		return err
	}
	if adsOnly {
		free, err := s.client.ListFreeModels(ctx, jwt, acc.DefaultOrg())
		l.NoteResult(err)
		s.models.setFree(uid, free, err)
		if err == nil && len(free) > 0 {
			ids := make([]string, 0, len(free))
			for _, f := range free {
				ids = append(ids, f.ID)
			}
			if e := s.pool.Get(uid); e != nil {
				e.SetModels(ids)
			}
		}
		return err
	}
	models, err := s.client.ListModels(ctx, jwt)
	l.NoteResult(err)
	s.models.setAll(uid, models, err)
	if err == nil && len(models) > 0 {
		ids := make([]string, 0, len(models))
		for _, m := range models {
			ids = append(ids, m.ID)
		}
		if e := s.pool.Get(uid); e != nil {
			e.SetModels(ids)
		}
	}
	return err
}

func (s *Server) recordModelErr(uid string, adsOnly bool, err error) {
	if adsOnly {
		s.models.setFree(uid, nil, err)
	} else {
		s.models.setAll(uid, nil, err)
	}
}

// refreshFreeOnDemand refreshes the free-model cache if it is stale/empty.
func (s *Server) refreshFreeOnDemand(ctx context.Context) {
	free, lastAt, _ := s.models.mergedFree()
	if len(free) > 0 && s.models.fresh(lastAt, time.Now()) {
		return
	}
	if s.pool.Count() == 0 {
		return
	}
	_ = s.refreshModels(ctx, true)
}

// freeModels returns the union of cached free-model sets, refreshing when
// stale. Discovery failures preserve the old cache.
func (s *Server) freeModels(ctx context.Context) ([]upstream.FreeModel, error) {
	s.refreshFreeOnDemand(ctx)
	free, _, err := s.models.mergedFree()
	if len(free) > 0 {
		return free, nil
	}
	return free, err
}

// FreeModels exposes the cached free-model union to the panel without
// consuming a pool lease.
func (s *Server) FreeModels(ctx context.Context) ([]upstream.FreeModel, error) {
	return s.freeModels(ctx)
}

// catalog returns the union of cached full catalogs, refreshing when stale.
func (s *Server) catalog(ctx context.Context) ([]upstream.Model, error) {
	all, lastAt, err := s.models.mergedAll()
	if len(all) > 0 && s.models.fresh(lastAt, time.Now()) {
		return all, nil
	}
	if s.pool.Count() > 0 {
		_ = s.refreshModels(ctx, false)
		all, _, err = s.models.mergedAll()
	}
	if len(all) > 0 {
		return all, nil
	}
	return all, err
}

func containsFree(list []upstream.FreeModel, id string) bool {
	for _, f := range list {
		if f.ID == id {
			return true
		}
	}
	return false
}

// modelAllowed decides which models the gateway serves.
//
// Priority:
//  1. models.allow (manual override) when non-empty it is authoritative.
//  2. models.ads_only (default true) the discovered free set.
//  3. otherwise pass everything through.
//
// models.allow_unknown bypasses the restriction in all cases.
func (s *Server) modelAllowed(ctx context.Context, id string) bool {
	if s.cfg.Models.AllowUnknown {
		return true
	}
	if len(s.cfg.Models.Allow) > 0 {
		for _, a := range s.cfg.Models.Allow {
			if a == id {
				return true
			}
		}
		return false
	}
	if !s.cfg.Models.AdsOnly {
		return true
	}
	free, lastAt, err := s.models.mergedFree()
	if containsFree(free, id) {
		return true
	}
	if len(free) == 0 || !s.models.fresh(lastAt, time.Now()) {
		_ = s.refreshModels(ctx, true)
		free, _, err = s.models.mergedFree()
	}
	if err != nil || len(free) == 0 {
		// Discovery failed: fail open rather than lock every client out.
		return true
	}
	return containsFree(free, id)
}

// decorateModelObject adds capability hints that agent clients (Cline,
// Magpie, OpenAI Responses SDKs) read when deciding whether a model can be
// used for text + reasoning. Existing fields from upstream are preserved.
func decorateModelObject(obj map[string]any) map[string]any {
	if _, ok := obj["modalities"]; !ok {
		obj["modalities"] = map[string]any{"input": []string{"text"}}
	}
	if _, ok := obj["supports_reasoning"]; !ok {
		obj["supports_reasoning"] = true
	}
	return obj
}

func (s *Server) modelObject(id, name string, created int64) map[string]any {
	obj := map[string]any{
		"id": id, "object": "model", "created": created, "owned_by": "capy",
	}
	if name != "" {
		obj["name"] = name
	}
	return decorateModelObject(obj)
}

// handleModels serves the model list.
func (s *Server) handleModels(w http.ResponseWriter, r *http.Request) {
	if !s.authorize(r) {
		writeErr(w, http.StatusUnauthorized, "invalid_api_key", "invalid api key")
		return
	}
	hidden := map[string]bool{}
	for _, h := range s.cfg.Models.Hidden {
		hidden[h] = true
	}
	created := s.modelsCreated()

	// Manual override list.
	if len(s.cfg.Models.Allow) > 0 {
		data := make([]map[string]any, 0, len(s.cfg.Models.Allow))
		for _, id := range s.cfg.Models.Allow {
			if hidden[id] {
				continue
			}
			data = append(data, s.modelObject(id, "", created))
		}
		writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": data})
		return
	}

	// Discovered free set.
	if s.cfg.Models.AdsOnly {
		free, err := s.freeModels(r.Context())
		if err != nil && len(free) == 0 {
			log.Printf("models: free discovery failed, serving default only: %v", err)
			if s.cfg.Upstream.DefaultModel != "" {
				free = []upstream.FreeModel{{ID: s.cfg.Upstream.DefaultModel, Name: s.cfg.Upstream.DefaultModel}}
			}
		}
		data := make([]map[string]any, 0, len(free))
		for _, f := range free {
			if hidden[f.ID] {
				continue
			}
			obj := s.modelObject(f.ID, f.Name, created)
			if f.Ads {
				obj["tier"] = "free-ads"
			} else {
				obj["tier"] = "free"
			}
			if f.Provider != "" {
				obj["provider"] = f.Provider
			}
			data = append(data, obj)
		}
		writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": data})
		return
	}

	// Pass-through catalogue.
	cat, err := s.catalog(r.Context())
	if err != nil && len(cat) == 0 && s.cfg.Upstream.DefaultModel != "" {
		cat = []upstream.Model{{ID: s.cfg.Upstream.DefaultModel}}
	}
	data := make([]map[string]any, 0, len(cat))
	for _, m := range cat {
		if hidden[m.ID] {
			continue
		}
		data = append(data, s.modelObject(m.ID, m.Name, created))
	}
	writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": data})
}

// handleModelByID serves GET /v1/models/{model}, which several OpenAI-compatible
// SDKs call to verify a configured model exists.
func (s *Server) handleModelByID(w http.ResponseWriter, r *http.Request) {
	if !s.authorize(r) {
		writeErr(w, http.StatusUnauthorized, "invalid_api_key", "invalid api key")
		return
	}
	id := r.PathValue("model")
	for _, h := range s.cfg.Models.Hidden {
		if h == id {
			id = ""
			break
		}
	}
	if id == "" {
		writeErr(w, http.StatusNotFound, "model_not_found", "model not found")
		return
	}
	created := s.modelsCreated()
	if len(s.cfg.Models.Allow) > 0 {
		for _, a := range s.cfg.Models.Allow {
			if a == id {
				writeJSON(w, http.StatusOK, s.modelObject(id, "", created))
				return
			}
		}
		writeErr(w, http.StatusNotFound, "model_not_found", "model not found")
		return
	}
	if s.cfg.Models.AdsOnly {
		free, _ := s.freeModels(r.Context())
		for _, f := range free {
			if f.ID == id {
				obj := s.modelObject(f.ID, f.Name, created)
				if f.Ads {
					obj["tier"] = "free-ads"
				} else {
					obj["tier"] = "free"
				}
				if f.Provider != "" {
					obj["provider"] = f.Provider
				}
				writeJSON(w, http.StatusOK, obj)
				return
			}
		}
		writeErr(w, http.StatusNotFound, "model_not_found", "model not found")
		return
	}
	cat, _ := s.catalog(r.Context())
	for _, m := range cat {
		if m.ID == id {
			writeJSON(w, http.StatusOK, s.modelObject(m.ID, m.Name, created))
			return
		}
	}
	writeErr(w, http.StatusNotFound, "model_not_found", "model not found")
}

// runModelRefresher warms the model cache at startup and refreshes it at ~80%
// of the TTL in the background until ctx is cancelled.
func (s *Server) runModelRefresher(ctx context.Context) {
	if s.discoveryEnabled() || !s.cfg.Models.AdsOnly {
		warmCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
		_ = s.refreshModels(warmCtx, s.cfg.Models.AdsOnly)
		cancel()
	}
	interval := s.models.ttl * 8 / 10
	if interval <= 0 {
		interval = time.Minute
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if len(s.cfg.Models.Allow) > 0 {
				continue
			}
			rctx, cancel := context.WithTimeout(ctx, 45*time.Second)
			_ = s.refreshModels(rctx, s.cfg.Models.AdsOnly)
			cancel()
		}
	}
}
