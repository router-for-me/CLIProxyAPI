package openai

import (
	"net/http"
	"strings"
	"sync"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/interfaces"
)

// ResponsesWebSocketBudgetSnapshot captures a point-in-time view of downstream
// /v1/responses WebSocket resource usage and rejection counters.
type ResponsesWebSocketBudgetSnapshot struct {
	ActiveConnections int
	ActiveSessions    int
	TranscriptBytes   int64
	CapacityRejected  uint64
	BudgetRejected    uint64
}

type responsesWebSocketBudgetErrorPayload struct {
	Type   string                                `json:"type"`
	Status int                                   `json:"status"`
	Error  responsesWebSocketBudgetErrorEnvelope `json:"error"`
}

type responsesWebSocketBudgetErrorEnvelope struct {
	Type    string `json:"type"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

type responsesWebSocketBudgetError struct {
	status  int
	errType string
	code    string
	message string
}

func (e *responsesWebSocketBudgetError) Error() string {
	if e == nil {
		return ""
	}
	return e.message
}

func (e *responsesWebSocketBudgetError) StatusCode() int {
	if e == nil || e.status <= 0 {
		return http.StatusTooManyRequests
	}
	return e.status
}

func (e *responsesWebSocketBudgetError) jsonPayload() ([]byte, error) {
	status := e.StatusCode()
	errType := e.errType
	if errType == "" {
		errType = "rate_limit_error"
	}
	code := e.code
	if code == "" {
		code = "rate_limit"
	}
	return json.Marshal(responsesWebSocketBudgetErrorPayload{
		Type:   wsEventTypeError,
		Status: status,
		Error: responsesWebSocketBudgetErrorEnvelope{
			Type:    errType,
			Code:    code,
			Message: e.message,
		},
	})
}

func newResponsesWebSocketRateLimitError(message string) *responsesWebSocketBudgetError {
	return &responsesWebSocketBudgetError{
		status:  http.StatusTooManyRequests,
		errType: "rate_limit_error",
		code:    "rate_limit",
		message: message,
	}
}

func responsesWebSocketBudgetErrorMessage(err error) *interfaces.ErrorMessage {
	if err == nil {
		return nil
	}
	if budgetErr, ok := err.(*responsesWebSocketBudgetError); ok {
		return &interfaces.ErrorMessage{
			StatusCode: budgetErr.StatusCode(),
			Error:      budgetErr,
		}
	}
	return &interfaces.ErrorMessage{
		StatusCode: http.StatusTooManyRequests,
		Error:      err,
	}
}

// responsesWebSocketBudget enforces opt-in global and per-token limits for
// downstream /v1/responses WebSocket connections, execution sessions, and
// retained transcript memory. Zero-valued limits disable enforcement.
type responsesWebSocketBudget struct {
	mu                  sync.Mutex
	limits              config.ResponsesWebSocketConfig
	activeConnections   int
	perTokenConnections map[string]int
	activeSessions      int
	transcriptBytes     int64
	capacityRejected    uint64
	budgetRejected      uint64
}

var defaultResponsesWebSocketBudget = newResponsesWebSocketBudget(config.ResponsesWebSocketConfig{})

func newResponsesWebSocketBudget(limits config.ResponsesWebSocketConfig) *responsesWebSocketBudget {
	return &responsesWebSocketBudget{limits: limits}
}

func (b *responsesWebSocketBudget) SetLimits(limits config.ResponsesWebSocketConfig) {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.limits = limits
	b.mu.Unlock()
}

func (b *responsesWebSocketBudget) AcquireConnection(tokenScope string) error {
	if b == nil {
		return nil
	}
	scope := strings.TrimSpace(tokenScope)
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.limits.MaxConnections > 0 && b.activeConnections >= b.limits.MaxConnections {
		b.capacityRejected++
		return newResponsesWebSocketRateLimitError("responses websocket max connections reached")
	}
	if scope != "" && b.limits.MaxConnectionsPerToken > 0 && b.perTokenConnections[scope] >= b.limits.MaxConnectionsPerToken {
		b.capacityRejected++
		return newResponsesWebSocketRateLimitError("responses websocket max connections per token reached")
	}
	b.activeConnections++
	if scope != "" && b.limits.MaxConnectionsPerToken > 0 {
		if b.perTokenConnections == nil {
			b.perTokenConnections = make(map[string]int)
		}
		b.perTokenConnections[scope]++
	}
	return nil
}

func (b *responsesWebSocketBudget) ReleaseConnection(tokenScope string) {
	if b == nil {
		return
	}
	scope := strings.TrimSpace(tokenScope)
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.activeConnections > 0 {
		b.activeConnections--
	}
	if scope != "" && len(b.perTokenConnections) > 0 {
		if count, ok := b.perTokenConnections[scope]; ok {
			if count > 1 {
				b.perTokenConnections[scope] = count - 1
			} else {
				delete(b.perTokenConnections, scope)
			}
		}
	}
}

func (b *responsesWebSocketBudget) AcquireSession() error {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.limits.MaxSessions > 0 && b.activeSessions >= b.limits.MaxSessions {
		b.capacityRejected++
		return newResponsesWebSocketRateLimitError("responses websocket max sessions reached")
	}
	b.activeSessions++
	return nil
}

func (b *responsesWebSocketBudget) ReleaseSession() {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.activeSessions > 0 {
		b.activeSessions--
	}
}

func (b *responsesWebSocketBudget) UpdateTranscriptBytes(delta int64) error {
	if b == nil || delta == 0 {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	next := b.transcriptBytes + delta
	if delta > 0 && b.limits.MaxTranscriptBytes > 0 && next > b.limits.MaxTranscriptBytes {
		b.budgetRejected++
		return newResponsesWebSocketRateLimitError("responses websocket max transcript bytes exceeded")
	}
	if next < 0 {
		next = 0
	}
	b.transcriptBytes = next
	return nil
}

func (b *responsesWebSocketBudget) Snapshot() ResponsesWebSocketBudgetSnapshot {
	if b == nil {
		return ResponsesWebSocketBudgetSnapshot{}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return ResponsesWebSocketBudgetSnapshot{
		ActiveConnections: b.activeConnections,
		ActiveSessions:    b.activeSessions,
		TranscriptBytes:   b.transcriptBytes,
		CapacityRejected:  b.capacityRejected,
		BudgetRejected:    b.budgetRejected,
	}
}

func writeResponsesWebsocketBudgetHTTPRejection(c *gin.Context, err error) {
	if c == nil || err == nil {
		return
	}
	budgetErr, ok := err.(*responsesWebSocketBudgetError)
	if !ok {
		budgetErr = newResponsesWebSocketRateLimitError(err.Error())
	}
	payload, errMarshal := budgetErr.jsonPayload()
	if errMarshal != nil {
		c.AbortWithStatusJSON(budgetErr.StatusCode(), gin.H{
			"type":   wsEventTypeError,
			"status": budgetErr.StatusCode(),
			"error": gin.H{
				"type":    "rate_limit_error",
				"code":    "rate_limit",
				"message": budgetErr.Error(),
			},
		})
		return
	}
	c.Data(budgetErr.StatusCode(), "application/json; charset=utf-8", payload)
	c.Abort()
}

// GetResponsesWebSocketBudgetSnapshot returns a snapshot of the process-wide
// downstream /v1/responses WebSocket budget tracker.
func GetResponsesWebSocketBudgetSnapshot() ResponsesWebSocketBudgetSnapshot {
	return defaultResponsesWebSocketBudget.Snapshot()
}
