package auth

import (
	"context"
	"net/http"
	"slices"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

type resetProbe interface {
	FetchResetHeaders(context.Context, *Auth) (http.Header, error)
}
type bucketProbe interface {
	FetchRoutingBuckets(context.Context, *Auth) (pluginapi.QuotaFetchResponse, bool, error)
}

type probeSlot struct {
	epoch, version uint64
	next           time.Time
	cancel         context.CancelFunc
}

// One owner for the schedule. Workers only publish through the manager lock.
// A minute tick also discovers additions and live strategy changes.
func (m *Manager) pollResets(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	slots := make(map[string]*probeSlot)
	done := make(chan string)
	for {
		if m.HomeEnabled() || !resetEnabled(m.Selector()) {
			for _, slot := range slots {
				if slot.cancel != nil {
					slot.cancel()
				}
			}
		} else {
			now := time.Now()
			host, _ := m.snapshotPluginSchedulerRef().(bucketProbe)
			active := make(map[string]bool)
			for _, a := range m.List() {
				if a.Disabled || a.RequiresSignIn || a.Status == StatusDisabled {
					continue
				}
				e, ok := m.Executor(executorKeyFromAuth(a))
				if !ok {
					continue
				}
				native, _ := e.(resetProbe)
				if native == nil && host == nil {
					continue
				}
				active[a.ID] = true
				slot := slots[a.ID]
				if slot != nil {
					same := slot.epoch == a.RegistrationEpoch && slot.version == a.CredentialVersion
					if slot.cancel != nil {
						if !same {
							slot.cancel()
						}
						continue
					}
					if same && now.Before(slot.next) {
						continue
					}
				}
				child, cancel := context.WithCancel(ctx)
				slots[a.ID] = &probeSlot{a.RegistrationEpoch, a.CredentialVersion, now.Add(15 * time.Minute), cancel}
				go func() {
					defer cancel()
					m.fetchReset(child, a, native, host, now)
					select {
					case done <- a.ID:
					case <-ctx.Done():
					}
				}()
			}
			for id, slot := range slots {
				if !active[id] {
					if slot.cancel != nil {
						slot.cancel()
					} else {
						delete(slots, id)
					}
				}
			}
		}
	wait:
		for {
			select {
			case id := <-done:
				slots[id].cancel = nil
			case <-ticker.C:
				break wait
			case <-ctx.Done():
				return
			}
		}
	}
}

func (m *Manager) fetchReset(ctx context.Context, a *Auth, native resetProbe, host bucketProbe, started time.Time) {
	ctx = m.WithAuthTransport(ctx, a)
	var windows []resetWindow
	var headers http.Header
	var received time.Time
	if native != nil {
		var err error
		headers, err = native.FetchResetHeaders(ctx, a)
		if err != nil {
			return
		}
		received = time.Now()
		windows = nativeWindows(a.Provider, collectQuotaSignals(a.Provider, headers), received)
	}
	if len(windows) == 0 && host != nil {
		q, ok, err := host.FetchRoutingBuckets(ctx, a)
		if err != nil || !ok {
			return
		}
		received = time.Now()
		headers = nil
		windows = pluginWindows(q)
	}
	if len(windows) == 0 {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	current := m.auths[a.ID]
	if ctx.Err() != nil || current == nil || current.Disabled || current.Status == StatusDisabled || current.RequiresSignIn || current.RegistrationEpoch != a.RegistrationEpoch || current.CredentialVersion != a.CredentialVersion || !resetEnabled(m.selector) || m.HomeEnabled() {
		return
	}
	if !started.After(current.QuotaResetAt) || current.resets != nil && !started.After(current.resets.floor) {
		return
	}
	if cfg := m.runtimeConfigSnapshot(); len(headers) > 0 && cfg != nil && cfg.Codex.ModelLevelCooling {
		// A generic probe cannot identify the model that consumed the main pool.
		windows = slices.DeleteFunc(windows, func(w resetWindow) bool { return w.Pool == "" })
		if len(windows) == 0 {
			return
		}
	}
	// A verification after launch can supersede this poll for one model.
	for i := range windows {
		windows[i].probeStarted = started
	}
	m.recordReset(current, resetSample{at: received, windows: windows})
	if len(headers) > 0 && received.After(current.Quota.ObservedAt) {
		current.Quota.ObserveResponseHeadersForProvider(a.Provider, headers, received)
	}
}
