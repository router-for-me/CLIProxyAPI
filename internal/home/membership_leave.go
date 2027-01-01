package home

import (
	"context"
	"errors"
	"time"

	log "github.com/sirupsen/logrus"
)

// LeaveMembership is best effort after the service has drained and flushed
// the original owner. Neither Close nor a replacement lifetime can send it.
func (c *Client) LeaveMembership(ctx context.Context) error {
	if c == nil || ctx == nil || ctx.Err() != nil {
		return nil
	}
	c.mu.Lock()
	if !c.managed || !c.releaseReady || c.leaveToken == "" || c.legacyMembership ||
		c.heartbeatOK.Load() || !c.dispatchFenced.Load() || c.releaseFenced.Load() || c.ambiguousDispatch.Load() ||
		recoveryState(c.recoveryState.Load()) != recoveryStateStable ||
		c.balance.moving || c.balance.returning || c.balance.request.ID != "" {
		c.mu.Unlock()
		return nil
	}
	token := c.leaveToken
	c.leaveToken = ""
	c.mu.Unlock()

	// Use a one-shot control connection so shutdown can interrupt even a
	// stalled TLS handshake or reply. Never log a reply containing the receipt.
	started := time.Now()
	reply, errLeave := c.controlCommand(ctx, "", "membership leave", "CLUSTER", "LEAVE", token)
	if errLeave != nil || reply != "OK" {
		return errors.New("Home membership leave was not acknowledged")
	}
	log.Infof("Home accepted membership leave in %s", time.Since(started).Round(time.Millisecond))
	return nil
}
