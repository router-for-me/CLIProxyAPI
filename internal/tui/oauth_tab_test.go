package tui

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/charmbracelet/bubbles/textinput"
	"github.com/charmbracelet/bubbles/viewport"
	tea "github.com/charmbracelet/bubbletea"
)

func TestShouldAcceptOAuthPollFiltersStaleMessages(t *testing.T) {
	msg := oauthPollMsg{state: "state-a", generation: 1, done: true, message: "ok"}

	if shouldAcceptOAuthPoll(msg, "state-a", 2, oauthRemote) {
		t.Fatal("accepted poll with stale generation")
	}
	if shouldAcceptOAuthPoll(msg, "state-b", 1, oauthRemote) {
		t.Fatal("accepted poll with mismatched state")
	}
	if shouldAcceptOAuthPoll(msg, "state-a", 1, oauthIdle) {
		t.Fatal("accepted poll while not in remote state")
	}
	if !shouldAcceptOAuthPoll(msg, "state-a", 1, oauthRemote) {
		t.Fatal("rejected valid poll message")
	}
}

func TestShouldAcceptOAuthStartFiltersStaleMessages(t *testing.T) {
	msg := oauthStartMsg{state: "state-a", generation: 1, url: "https://example.com"}
	if shouldAcceptOAuthStart(msg, 2) {
		t.Fatal("accepted start with stale generation")
	}
	if !shouldAcceptOAuthStart(msg, 1) {
		t.Fatal("rejected valid start message")
	}
}

func TestShouldFailOAuthStatusPoll(t *testing.T) {
	if shouldFailOAuthStatusPoll(4, 5) {
		t.Fatal("failed too early on transient errors")
	}
	if !shouldFailOAuthStatusPoll(5, 5) {
		t.Fatal("did not fail after max consecutive errors")
	}
	if !shouldFailOAuthStatusPoll(1, 0) {
		t.Fatal("maxErrors<=0 should fail on first error")
	}
}

func TestOAuthTabUpdateIgnoresStalePollMsg(t *testing.T) {
	m := newOAuthTabModel(nil)
	m.state = oauthRemote
	m.authState = "state-current"
	m.pollGeneration = 2
	m.ready = true
	m.viewport = viewport.New(80, 24)
	m.viewport.SetContent(m.renderContent())

	updated, cmd := m.Update(oauthPollMsg{
		state:      "state-old",
		generation: 1,
		done:       true,
		message:    "should be ignored",
	})
	if cmd != nil {
		t.Fatal("expected no command for stale poll")
	}
	if updated.state != oauthRemote {
		t.Fatalf("state = %v, want oauthRemote", updated.state)
	}
	if updated.message != "" {
		t.Fatalf("message changed by stale poll: %q", updated.message)
	}
}

func TestOAuthTabUpdateAcceptsCurrentPollMsg(t *testing.T) {
	m := newOAuthTabModel(nil)
	m.state = oauthRemote
	m.authState = "state-current"
	m.pollGeneration = 3
	m.ready = true
	m.viewport = viewport.New(80, 24)
	m.viewport.SetContent(m.renderContent())

	updated, _ := m.Update(oauthPollMsg{
		state:      "state-current",
		generation: 3,
		done:       true,
		message:    "Authentication successful",
	})
	if updated.state != oauthSuccess {
		t.Fatalf("state = %v, want oauthSuccess", updated.state)
	}
}

func TestOAuthTabEscRemoteIncrementsGenerationAndClearsState(t *testing.T) {
	m := newOAuthTabModel(nil)
	m.state = oauthRemote
	m.authState = "state-to-cancel"
	m.authURL = "https://example.com"
	m.deviceFlow = true
	m.pollGeneration = 4
	m.ready = true
	m.viewport = viewport.New(80, 24)
	m.viewport.SetContent(m.renderContent())

	updated, cmd := m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	if updated.state != oauthIdle {
		t.Fatalf("state = %v, want oauthIdle", updated.state)
	}
	if updated.pollGeneration != 5 {
		t.Fatalf("pollGeneration = %d, want 5", updated.pollGeneration)
	}
	if updated.authState != "" || updated.authURL != "" || updated.deviceFlow {
		t.Fatalf("remote fields not cleared: state=%q url=%q device=%v", updated.authState, updated.authURL, updated.deviceFlow)
	}
	// client is nil, so cancel command should be nil
	if cmd != nil {
		t.Fatal("expected nil cancel command when client is nil")
	}
}

func TestOAuthTabEscWithActiveCallbackInputCancelsRemoteSession(t *testing.T) {
	m := newOAuthTabModel(nil)
	m.state = oauthRemote
	m.authState = "state-to-cancel"
	m.authURL = "https://example.com"
	m.deviceFlow = false
	m.inputActive = true
	m.callbackInput.Focus()
	m.callbackInput.SetValue("https://callback.example/?code=abc&state=state-to-cancel")
	m.pollGeneration = 7
	m.ready = true
	m.viewport = viewport.New(80, 24)
	m.viewport.SetContent(m.renderContent())

	updated, cmd := m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	if updated.state != oauthIdle {
		t.Fatalf("state = %v, want oauthIdle", updated.state)
	}
	if updated.pollGeneration != 8 {
		t.Fatalf("pollGeneration = %d, want 8", updated.pollGeneration)
	}
	if updated.inputActive {
		t.Fatal("inputActive still true after esc cancel")
	}
	if updated.callbackInput.Value() != "" {
		t.Fatalf("callback input not cleared: %q", updated.callbackInput.Value())
	}
	if updated.authState != "" || updated.authURL != "" {
		t.Fatalf("remote fields not cleared: state=%q url=%q", updated.authState, updated.authURL)
	}
	// client is nil, so cancel command should be nil
	if cmd != nil {
		t.Fatal("expected nil cancel command when client is nil")
	}
}

func TestOAuthTabStaleStartIsIgnored(t *testing.T) {
	m := newOAuthTabModel(nil)
	m.state = oauthIdle
	m.pollGeneration = 2
	m.ready = true
	m.viewport = viewport.New(80, 24)
	m.viewport.SetContent(m.renderContent())

	updated, cmd := m.Update(oauthStartMsg{
		url:        "https://example.com",
		state:      "stale-state",
		generation: 1,
	})
	if updated.state != oauthIdle {
		t.Fatalf("state = %v, want oauthIdle after stale start", updated.state)
	}
	// client is nil in this unit test; cancel is skipped but state remains idle.
	if cmd != nil {
		t.Fatal("expected nil cancel command when client is nil")
	}
	if updated.authState != "" {
		t.Fatalf("stale start should not set authState, got %q", updated.authState)
	}
}

// enterpriseProviderIndex returns the position of the enterprise login entry.
func enterpriseProviderIndex(t *testing.T) int {
	t.Helper()
	for i, p := range oauthProviders {
		if p.enterprise {
			return i
		}
	}
	t.Fatal("no enterprise provider in the OAuth list")
	return -1
}

func newEnterpriseOAuthTab(t *testing.T) oauthTabModel {
	t.Helper()
	m := newOAuthTabModel(nil)
	m.ready = true
	m.viewport = viewport.New(80, 24)
	m.cursor = enterpriseProviderIndex(t)
	m.viewport.SetContent(m.renderContent())
	return m
}

func typeRunes(m oauthTabModel, text string) oauthTabModel {
	for _, r := range text {
		m, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
	}
	return m
}

func TestOAuthTabEnterpriseAsksForProjectBeforeStarting(t *testing.T) {
	m := newEnterpriseOAuthTab(t)
	generation := m.pollGeneration

	m, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if m.state != oauthProjectInput {
		t.Fatalf("state = %v, want the project prompt", m.state)
	}
	if !m.capturesText() {
		t.Fatal("project prompt should capture typed text")
	}
	if m.pollGeneration != generation {
		t.Fatal("login started before a project was entered")
	}

	// An empty project is rejected and keeps the prompt open.
	m, cmd := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if m.state != oauthProjectInput || cmd != nil {
		t.Fatalf("empty project: state = %v, cmd set = %v", m.state, cmd != nil)
	}
	if !strings.Contains(m.message, T("oauth_project_empty")) {
		t.Fatalf("message = %q, want the missing project error", m.message)
	}

	m = typeRunes(m, " acme-gemini-prod ")
	m, cmd = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if m.state != oauthPending {
		t.Fatalf("state = %v, want pending", m.state)
	}
	if cmd == nil {
		t.Fatal("expected a start command")
	}
	if m.enterpriseProject != "acme-gemini-prod" {
		t.Fatalf("enterpriseProject = %q", m.enterpriseProject)
	}
	if m.pollGeneration != generation+1 {
		t.Fatalf("pollGeneration = %d, want %d", m.pollGeneration, generation+1)
	}
	if m.capturesText() {
		t.Fatal("pending login should not capture typed text")
	}
}

func TestOAuthTabEnterpriseProjectPromptEscReturnsToList(t *testing.T) {
	m := newEnterpriseOAuthTab(t)
	m, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = typeRunes(m, "acme")

	m, cmd := m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	if m.state != oauthIdle || cmd != nil {
		t.Fatalf("state = %v, cmd set = %v, want idle with no command", m.state, cmd != nil)
	}
	if m.enterpriseProject != "" {
		t.Fatalf("enterpriseProject = %q, want empty", m.enterpriseProject)
	}

	// Reopening the prompt starts from an empty field.
	m, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if got := m.projectInput.Value(); got != "" {
		t.Fatalf("project input = %q, want empty", got)
	}
}

// Ctrl+V makes the text input read the clipboard in a command and deliver the
// text as a later message that is not a key press. Such messages must reach the
// input being typed into. textinput.Blink is one the focused input visibly
// answers: it returns the next blink command, while the viewport returns none.
func TestOAuthTabRoutesNonKeyMessagesToTheFocusedInput(t *testing.T) {
	t.Run("enterprise project prompt", func(t *testing.T) {
		m := newEnterpriseOAuthTab(t)
		m.state = oauthProjectInput
		m.projectInput.Focus()
		if _, cmd := m.Update(textinput.Blink()); cmd == nil {
			t.Fatal("a non-key message did not reach the project input")
		}
	})
	t.Run("callback URL input", func(t *testing.T) {
		m := newEnterpriseOAuthTab(t)
		m.state = oauthRemote
		m.inputActive = true
		m.callbackInput.Focus()
		if _, cmd := m.Update(textinput.Blink()); cmd == nil {
			t.Fatal("a non-key message did not reach the callback input")
		}
	})
	t.Run("no input open", func(t *testing.T) {
		m := newEnterpriseOAuthTab(t)
		if _, cmd := m.Update(textinput.Blink()); cmd != nil {
			t.Fatal("a non-key message was handled as input with no prompt open")
		}
	})
}

func TestOAuthTabConsumerAntigravityStartsWithoutProjectPrompt(t *testing.T) {
	m := newEnterpriseOAuthTab(t)
	m.enterpriseProject = "left-over"
	m.cursor = enterpriseProviderIndex(t) - 1
	if oauthProviders[m.cursor].enterprise || oauthProviders[m.cursor].apiPath != "antigravity-auth-url" {
		t.Fatalf("provider before the enterprise entry = %+v, want consumer Antigravity", oauthProviders[m.cursor])
	}

	m, cmd := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if m.state != oauthPending || cmd == nil {
		t.Fatalf("state = %v, cmd set = %v, want pending with a start command", m.state, cmd != nil)
	}
	if m.enterpriseProject != "" {
		t.Fatalf("enterpriseProject = %q, want cleared for a consumer login", m.enterpriseProject)
	}
}

func TestOAuthTabEnterpriseStartSendsProjectAndShowsIt(t *testing.T) {
	var gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotBody = readBody(t, r)
		writeJSON(t, w, map[string]any{"url": "https://accounts.example/auth", "state": "state-ent", "auth_mode": "business_licensed_enterprise"})
	}))
	defer srv.Close()

	m := newOAuthTabModel(NewClientWithBaseURL(srv.URL, "secret"))
	m.ready = true
	m.viewport = viewport.New(120, 40)
	m.cursor = enterpriseProviderIndex(t)
	m, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = typeRunes(m, "acme-gemini-prod")
	m, cmd := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if cmd == nil {
		t.Fatal("expected a start command")
	}

	start, ok := cmd().(oauthStartMsg)
	if !ok {
		t.Fatalf("start command returned %T, want oauthStartMsg", start)
	}
	if start.err != nil {
		t.Fatalf("start error: %v", start.err)
	}
	if !strings.Contains(gotBody, `"project_id":"acme-gemini-prod"`) ||
		!strings.Contains(gotBody, `"auth_mode":"business_licensed_enterprise"`) {
		t.Fatalf("request body = %s", gotBody)
	}
	if start.providerKey != "antigravity" {
		t.Fatalf("providerKey = %q, want antigravity", start.providerKey)
	}

	m, _ = m.Update(start)
	if m.state != oauthRemote {
		t.Fatalf("state = %v, want remote", m.state)
	}
	if !strings.Contains(m.renderContent(), "acme-gemini-prod") {
		t.Fatal("sign-in screen does not show the enterprise project")
	}
}

func TestAppDoesNotQuitWhileOAuthProjectPromptIsOpen(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()

	app := NewAppWithBaseURL(srv.URL, "", nil)
	app.authenticated = true
	app.activeTab = tabOAuth
	app.oauth.cursor = enterpriseProviderIndex(t)
	app.oauth.state = oauthProjectInput
	app.oauth.projectInput.Focus()

	next, _ := app.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'q'}})
	nextApp, ok := next.(App)
	if !ok {
		t.Fatalf("Update returned %T, want App", next)
	}
	if got := nextApp.oauth.projectInput.Value(); got != "q" {
		t.Fatalf("project input = %q, want the typed q", got)
	}

	// Ctrl+C still quits from the prompt.
	_, cmd := nextApp.Update(tea.KeyMsg{Type: tea.KeyCtrlC})
	if cmd == nil {
		t.Fatal("ctrl+c returned no command")
	}
	if _, isQuit := cmd().(tea.QuitMsg); !isQuit {
		t.Fatal("ctrl+c did not quit")
	}
}
