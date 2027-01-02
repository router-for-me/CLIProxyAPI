package home

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/redis/go-redis/v9"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	log "github.com/sirupsen/logrus"
)

const redisChannelRebalance = "rebalance"

// ErrRebalanceRequested asks the supervisor to reconnect without draining safe active executions.
var ErrRebalanceRequested = errors.New("home cluster rebalance requested")

var errRebalanceEnableBusy = errors.New("register Home rebalance: lock busy")

// Older Homes returned the PostgreSQL error directly after locking the
// membership. Accept only their exact RESP reply, never arbitrary error text.
func isRebalanceLockReply(reply redis.Error) bool {
	return reply.Error() == "ERR rebalance_enable_busy" ||
		reply.Error() == "ERR ERROR: canceling statement due to lock timeout (SQLSTATE 55P03)"
}

type rebalanceInstruction struct {
	ID     string      `json:"id"`
	Term   int64       `json:"term"`
	Target clusterNode `json:"target"`
}

// Preserve both causes for callers while keeping the target's preflight failure
// separate from the source's RESULT failure for reconnect decisions.
type rebalancePreflightError struct {
	target string
	probe  error
	report error
}

func (e *rebalancePreflightError) Error() string {
	return errors.Join(e.probe, e.report).Error()
}

func (e *rebalancePreflightError) Unwrap() []error {
	if e.report == nil {
		return []error{e.probe}
	}
	return []error{e.probe, e.report}
}

type clusterBalanceState struct {
	moving           bool
	returning        bool
	target           clusterNode
	origin           clusterNode
	request          rebalanceInstruction
	result           string
	reporting        <-chan struct{}
	registered       bool
	unsupported      bool
	latencySupported bool
}

// RebalancePending identifies a claimed, preflighted move, including the
// interval in which the supervisor is still settling the source's dispatches.
func (c *Client) RebalancePending() bool {
	return c.RebalancePlanID() != ""
}

// RebalancePlanID returns the plan that is handing off this membership.
func (c *Client) RebalancePlanID() string {
	if c == nil {
		return ""
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.balance.moving {
		return c.balance.request.ID
	}
	return ""
}

// RebalanceRollback reports the first return to the original Home after a
// failed planned takeover. NewLifetime never carries this retry privilege.
func (c *Client) RebalanceRollback() bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.rollbackSelected && recoveryState(c.recoveryState.Load()) == recoveryStateSwitchingTakeover
}

func (c *Client) canExecuteRebalanceLocked() bool {
	return c.managed && c.clusterDiscoveryEnabledLocked() && !c.legacyMembership &&
		c.lifecycle.LifecycleConfigRevision > 0 && c.heartbeatOK.Load() &&
		!c.dispatchFenced.Load() && !c.ambiguousDispatch.Load() &&
		recoveryState(c.recoveryState.Load()) == recoveryStateStable && !c.balance.moving
}

func (c *Client) rebalanceCommand(ctx context.Context, address string, args ...any) (string, error) {
	return c.controlCommand(ctx, address, "rebalance", args...)
}

// controlCommand owns a cancellable transport independent of issued dispatches.
func (c *Client) controlCommand(ctx context.Context, address, operation string, args ...any) (string, error) {
	if errContext := ctx.Err(); errContext != nil {
		return "", errContext
	}
	c.mu.Lock()
	if address == "" {
		address, _ = c.addrLocked()
	}
	options, errOptions := c.redisOptionsLocked(address)
	c.mu.Unlock()
	if errOptions != nil {
		return "", errOptions
	}
	options.ReadTimeout = -1
	options.WriteTimeout = -1
	baseDialer := contextRedisDialer(options)
	options.Dialer = func(dialCtx context.Context, network, dialAddress string) (net.Conn, error) {
		// The pool can dial on a background context. Cancel that dial, including
		// a pending TLS handshake, when this command's owner stops waiting.
		dialCtx, cancelDial := context.WithCancel(dialCtx)
		defer cancelDial()
		stop := context.AfterFunc(ctx, cancelDial)
		defer stop()
		conn, errDial := baseDialer(dialCtx, network, dialAddress)
		if errDial != nil {
			return nil, errDial
		}
		if ctx.Err() != nil {
			_ = closeUnderlyingTransport(conn)
			return nil, context.Cause(ctx)
		}
		return newPluginSyncCancelableConn(ctx, conn), nil
	}
	command := redis.NewClient(options)
	stopCancel := context.AfterFunc(ctx, func() { _ = command.Close() })
	defer func() {
		stopCancel()
		if errClose := command.Close(); errClose != nil && ctx.Err() == nil {
			log.Debugf("Home %s transport close failed: %v", operation, errClose)
		}
	}()
	raw, errCommand := command.Do(ctx, args...).Text()
	if errCommand != nil {
		return "", fmt.Errorf("Home %s %v: %w", operation, args[0], errCommand)
	}
	return raw, nil
}

func (c *Client) syncClusterBalance(ctx context.Context) error {
	c.mu.Lock()
	eligible := c.canExecuteRebalanceLocked() && !c.balance.unsupported
	registered, request, result := c.balance.registered, c.balance.request, c.balance.result
	c.mu.Unlock()
	if !eligible {
		return nil
	}
	if !registered {
		raw, errEnable := c.rebalanceCommand(ctx, "", "CLUSTER", "BALANCE", "ENABLE")
		if errEnable != nil {
			var reply redis.Error
			if errors.As(errEnable, &reply) && isRebalanceLockReply(reply) {
				return fmt.Errorf("%w: %w", errRebalanceEnableBusy, errEnable)
			}
			message := strings.ToLower(errEnable.Error())
			if isHomeCommandUnsupported(errEnable) || strings.Contains(message, "unsupported subcommand") || strings.Contains(message, "rebalance unsupported") {
				// Legacy Home has no capability code; only an explicit unsupported reply disables balancing.
				c.mu.Lock()
				c.balance.unsupported = true
				c.mu.Unlock()
				return nil
			}
			return fmt.Errorf("register Home rebalance: %w", errEnable)
		}
		var response struct {
			OK           bool     `json:"ok"`
			Capabilities []string `json:"capabilities"`
		}
		if errJSON := json.Unmarshal([]byte(raw), &response); errJSON != nil {
			return fmt.Errorf("decode Home rebalance ENABLE response: %w", errJSON)
		}
		if !response.OK {
			return nil
		}
		c.mu.Lock()
		c.balance.registered = true
		for _, capability := range response.Capabilities {
			if capability == clusterLatencyCapability {
				c.balance.latencySupported = true
			}
		}
		c.mu.Unlock()
	}
	if result == "" {
		return nil
	}

	raw, errResult := c.rebalanceCommand(ctx, "", "CLUSTER", "BALANCE", "RESULT", request.ID, result)
	if errResult != nil {
		return fmt.Errorf("report Home rebalance result: %w", errResult)
	}
	var response struct {
		OK bool `json:"ok"`
	}
	if errJSON := json.Unmarshal([]byte(raw), &response); errJSON != nil {
		return fmt.Errorf("decode Home rebalance RESULT response: %w", errJSON)
	}
	if !response.OK {
		return nil
	}
	c.mu.Lock()
	if c.balance.request.ID == request.ID && c.balance.result == result {
		c.balance.result = ""
		c.balance.request = rebalanceInstruction{}
	}
	c.mu.Unlock()
	return nil
}

// Check discovery and config on the target while the source can still dispatch.
// Never reuse a pre-takeover command connection for controlled operations.
func (c *Client) preflightRebalance(ctx context.Context, target clusterNode) ([]clusterNode, error) {
	candidate := c.NewLifetime()
	candidate.homeCfg.Host, candidate.homeCfg.Port = target.IP, target.Port
	candidate.pinRecoveryTarget()
	defer candidate.Close()
	stop := context.AfterFunc(ctx, candidate.Close)
	defer stop()
	if errPing := candidate.Ping(ctx); errPing != nil {
		return nil, errPing
	}
	raw, errGet := candidate.GetConfig(ctx)
	if errGet != nil {
		return nil, fmt.Errorf("read target config: %w", errGet)
	}
	cfg, errParse := config.ParseConfigBytes(raw)
	if errParse != nil {
		return nil, fmt.Errorf("parse target config: %w", errParse)
	}
	if cfg.CredentialConcurrency.LifecycleConfigRevision <= 0 {
		return nil, errors.New("Home rebalance target lacks membership takeover support")
	}
	c.mu.Lock()
	revision := c.membershipRevision
	c.mu.Unlock()
	if revision > 0 && revision != cfg.CredentialConcurrency.LifecycleConfigRevision {
		return nil, errors.New("Home rebalance target requires a different membership revision")
	}
	if errValidate := config.ValidateCredentialConcurrency(cfg.CredentialConcurrency.WithDefaults()); errValidate != nil {
		return nil, errValidate
	}
	return candidate.clusterNodes, nil
}

// executeClusterRebalance claims an exact persisted plan before touching any transport.
// This lifetime keeps its original address; only the supervisor's replacement uses the target.
func (c *Client) executeClusterRebalance(ctx context.Context, payload []byte) error {
	var request rebalanceInstruction
	if errJSON := json.Unmarshal(payload, &request); errJSON != nil {
		return fmt.Errorf("decode Home rebalance instruction: %w", errJSON)
	}
	request.Target.IP = strings.TrimSpace(request.Target.IP)
	if request.ID == "" || request.Term <= 0 || request.Target.IP == "" || request.Target.Port <= 0 || request.Target.Port > 65535 {
		return nil
	}
	c.mu.Lock()
	eligible := c.canExecuteRebalanceLocked() && c.balance.registered && c.balance.result == "" && c.balance.reporting == nil &&
		(request.Target.IP != strings.TrimSpace(c.homeCfg.Host) || request.Target.Port != c.homeCfg.Port)
	c.mu.Unlock()
	if !eligible || ctx.Err() != nil {
		return nil
	}
	raw, errClaim := c.rebalanceCommand(ctx, "", "CLUSTER", "BALANCE", "CLAIM", request.ID, request.Term, request.Target.IP, request.Target.Port)
	if errClaim != nil {
		return errClaim
	}
	var response struct {
		OK bool `json:"ok"`
	}
	if errJSON := json.Unmarshal([]byte(raw), &response); errJSON != nil {
		return fmt.Errorf("decode Home rebalance CLAIM response: %w", errJSON)
	}
	if !response.OK {
		return nil
	}
	c.mu.Lock()
	c.balance.request = request
	c.balance.result = "failed"
	c.mu.Unlock()
	target := clusterNodeAddress(request.Target)
	nodes, errPreflight := c.preflightRebalance(ctx, request.Target)
	if errPreflight != nil {
		errReport := c.syncClusterBalance(ctx)
		c.mu.Lock()
		recovered := errReport == nil && ctx.Err() == nil && c.canExecuteRebalanceLocked() && c.balance.result == ""
		c.mu.Unlock()
		if !recovered {
			return &rebalancePreflightError{target: target, probe: errPreflight, report: errReport}
		}
		// No switch occurred. An acknowledged failure and a healthy source safely end this plan, not the subscription.
		log.Warnf("Home rebalance preflight failed; failure reported, keeping source: plan=%q target=%q error=%v", request.ID, target, errPreflight)
		return nil
	}
	c.mu.Lock()
	if ctx.Err() != nil || !c.canExecuteRebalanceLocked() {
		c.mu.Unlock()
		return c.syncClusterBalance(ctx)
	}
	c.balance.origin = clusterNode{IP: strings.TrimSpace(c.homeCfg.Host), Port: c.homeCfg.Port}
	c.clusterNodes = nodes
	c.balance.target = request.Target
	c.balance.result = ""
	c.balance.moving = true
	c.markMembershipTakeoverEligible()
	origin := c.balance.origin
	c.mu.Unlock()
	log.Infof("executing Home rebalance plan: plan=%q from=%q to=%q", request.ID, clusterNodeAddress(origin), clusterNodeAddress(request.Target))
	return ErrRebalanceRequested
}

func (c *Client) finishClusterRebalance(ctx context.Context, workers *sync.WaitGroup) error {
	c.mu.Lock()
	var reporting chan struct{}
	if c.balance.moving || c.balance.returning {
		if c.balance.moving {
			c.balance.result = "success"
		}
		c.balance.moving = false
		c.balance.returning = false
		reporting = make(chan struct{})
		c.balance.reporting = reporting
	}
	c.mu.Unlock()
	if reporting != nil {
		// SUBSCRIBE committed ownership and the fresh command probe passed.
		// ENABLE and RESULT update only the planner, including after rollback.
		// Keep new claims disabled until the report is acknowledged.
		workers.Go(func() {
			defer close(reporting)
			c.reportCompletedRebalance(ctx)
		})
		return nil
	}
	return c.syncClusterBalance(ctx)
}

// Only an explicit lock refusal of an ordinary ENABLE is safe to defer. A
// missing reply, a pending RESULT or a rejected identity still ends the lifetime.
func (c *Client) retryRebalanceRegistration(ctx context.Context, workers *sync.WaitGroup, err error, fail func(error)) bool {
	if ctx.Err() != nil || !errors.Is(err, errRebalanceEnableBusy) {
		return false
	}
	c.mu.Lock()
	if !c.canExecuteRebalanceLocked() || !c.releaseReady || c.membershipRevision <= 0 || c.releaseFenced.Load() ||
		c.balance.unsupported || c.balance.registered ||
		c.balance.result != "" || c.balance.request.ID != "" || c.balance.reporting != nil {
		c.mu.Unlock()
		return false
	}
	// Share the reporting guard with cluster pushes and CLAIM. This worker
	// belongs to the acknowledged subscription and is joined before replacement.
	reporting := make(chan struct{})
	c.balance.reporting = reporting
	c.mu.Unlock()
	workers.Go(func() {
		defer func() {
			c.mu.Lock()
			c.balance.reporting = nil
			c.mu.Unlock()
			close(reporting)
		}()
		for delay := time.Second; ctx.Err() == nil; delay = min(2*delay, 30*time.Second) {
			wait := delay/2 + rand.N(delay/2)
			log.Warnf("Home rebalance registration waiting for lock: retry_in=%s", wait)
			sleepWithContext(ctx, wait)
			if ctx.Err() != nil {
				return
			}
			errRetry := c.syncClusterBalance(ctx)
			if errRetry == nil || ctx.Err() != nil {
				return
			}
			if !errors.Is(errRetry, errRebalanceEnableBusy) {
				fail(errRetry)
				return
			}
		}
	})
	return true
}

func (c *Client) reportCompletedRebalance(ctx context.Context) {
	start := time.Now()
	c.mu.Lock()
	plan, result := c.balance.request.ID, c.balance.result
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		c.balance.reporting = nil
		c.mu.Unlock()
	}()
	for delay := time.Second; ctx.Err() == nil; delay = min(2*delay, 30*time.Second) {
		errSync := c.syncClusterBalance(ctx)
		c.mu.Lock()
		done := c.balance.result == ""
		enabled := !c.balance.unsupported && c.canExecuteRebalanceLocked()
		c.mu.Unlock()
		if done {
			log.Infof("Home rebalance result acknowledged: plan=%q result=%s elapsed=%s", plan, result, time.Since(start))
			return
		}
		if !enabled || ctx.Err() != nil {
			return
		}
		if errSync == nil {
			errSync = errors.New("Home did not acknowledge rebalance")
		}
		log.Warnf("Home rebalance report pending: plan=%q retry_in=%s error=%v", plan, delay, errSync)
		sleepWithContext(ctx, delay)
	}
}

func (c *Client) failClusterRebalance() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.balance.moving {
		return
	}
	c.balance.moving = false
	c.balance.returning = true
	c.balance.result = "failed"
	c.rollbackSelected = c.switchToNodeLocked(c.balance.origin)
}

// chooseClusterNodeLocked only chooses bootstrap/fault-recovery targets, never active migrations.
func (c *Client) chooseClusterNodeLocked(nodes []clusterNode, excluded map[string]bool, draw float64) (clusterNode, bool) {
	var choices []clusterNode
	for _, node := range nodes {
		if node.IP == "" || node.Port <= 0 || node.Port > 65535 {
			continue
		}
		if excluded != nil && excluded[clusterNodeAddress(node)] {
			continue
		}
		if len(choices) == 0 || node.ClientCount < choices[0].ClientCount {
			choices = []clusterNode{node}
		} else if node.ClientCount == choices[0].ClientCount {
			choices = append(choices, node)
		}
	}
	if len(choices) == 0 {
		return clusterNode{}, false
	}
	return choices[int(draw*float64(len(choices)))], true
}

func clusterNodeAddress(node clusterNode) string {
	return net.JoinHostPort(node.IP, strconv.Itoa(node.Port))
}
