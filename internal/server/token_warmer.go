package server

import (
	"context"
	"log"
	"time"
)

const tokenWarmInterval = 5 * time.Second

// runTokenWarmer keeps each account's short-lived Clerk session JWT cached.
// Clerk tokens live about 60s; refreshing in the background turns the
// inline token fetch (0.6-3s through the proxy) into a cache hit.
func (s *Server) runTokenWarmer(ctx context.Context) {
	ticker := time.NewTicker(tokenWarmInterval)
	defer ticker.Stop()
	var lastLog time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			for _, acc := range s.pool.Accounts() {
				if acc.SessionID == "" || acc.ClientJWT == "" {
					continue
				}
				wctx, cancel := context.WithTimeout(ctx, 20*time.Second)
				err := s.auth.Prewarm(wctx, acc.UID, acc.SessionID, acc.ClientJWT)
				cancel()
				if err != nil && time.Since(lastLog) > time.Minute {
					lastLog = time.Now()
					log.Printf("session jwt prewarm failed for %s: %v", acc.UID, err)
				}
			}
		}
	}
}
