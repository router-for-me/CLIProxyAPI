package auth

import "testing"

type nativeActionSupportExecutor struct {
	*replaceAwareExecutor
	supported bool
}

func (e *nativeActionSupportExecutor) SupportsGeminiNativeAction() bool { return e.supported }

func TestGeminiNativeActionManagerAllCandidates(t *testing.T) {
	m := NewManager(nil, nil, nil)
	m.RegisterExecutor(&nativeActionSupportExecutor{&replaceAwareExecutor{id: "gemini"}, true})
	m.RegisterExecutor(&nativeActionSupportExecutor{&replaceAwareExecutor{id: "denied"}, false})
	m.RegisterExecutor(&replaceAwareExecutor{id: "plain"})
	for _, tc := range []struct {
		providers []string
		want      bool
	}{
		{nil, false}, {[]string{"unknown"}, false}, {[]string{"plain"}, false},
		{[]string{"gemini"}, true}, {[]string{"gemini", "gemini"}, true},
		{[]string{"gemini", "denied"}, false}, {[]string{"gemini", "plain"}, false},
	} {
		if got := m.SupportsGeminiNativeActionForProviders(tc.providers); got != tc.want {
			t.Errorf("providers %v: got %v, want %v", tc.providers, got, tc.want)
		}
	}
	var absent *Manager
	if absent.SupportsGeminiNativeActionForProviders([]string{"gemini"}) {
		t.Fatal("nil manager has capability")
	}
}
