package registry

import (
	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
)

// forkModelIDs lists models this fork adds to the embedded catalogs before
// the upstream remote catalogs carry them. Remote refreshes keep these
// embedded entries until the remote ships its own; drop an ID once it does.
var forkModelIDs = map[string]bool{"gpt-6.3-astra": true}

// addForkModels appends embedded fork models missing from a fetched catalog.
func addForkModels(c *staticModelsJSON) error {
	var e staticModelsJSON
	if err := json.Unmarshal(embeddedModelsJSON, &e); err != nil {
		return err
	}
	sections := []struct {
		dst *[]*ModelInfo
		src []*ModelInfo
	}{
		{&c.Claude, e.Claude}, {&c.Gemini, e.Gemini}, {&c.Vertex, e.Vertex},
		{&c.AIStudio, e.AIStudio}, {&c.CodexFree, e.CodexFree},
		{&c.CodexTeam, e.CodexTeam}, {&c.CodexPlus, e.CodexPlus},
		{&c.CodexPro, e.CodexPro}, {&c.Kimi, e.Kimi},
		{&c.Antigravity, e.Antigravity}, {&c.XAI, e.XAI},
		{&c.Devin, e.Devin}, {&c.Meta, e.Meta},
	}
	for _, s := range sections {
		have := make(map[string]bool, len(*s.dst))
		for _, m := range *s.dst {
			have[m.ID] = true
		}
		for _, m := range s.src {
			if forkModelIDs[m.ID] && !have[m.ID] {
				*s.dst = append(*s.dst, m)
			}
		}
	}
	return nil
}

// addForkClientModels appends embedded fork models missing from a fetched
// Codex client catalog.
func addForkClientModels(data []byte) ([]byte, error) {
	doc := ojson.NewDoc(data)
	have := make(map[string]bool)
	for _, m := range doc.Get("models").Array() {
		have[m.Get("slug").String()] = true
	}
	embedded := ojson.GetBytes(embeddedCodexClientModelsJSON, "models").Array()
	for _, m := range embedded {
		slug := m.Get("slug").String()
		if !forkModelIDs[slug] || have[slug] {
			continue
		}
		if err := doc.SetRaw("models.-1", m.Raw); err != nil {
			return nil, err
		}
	}
	return doc.Bytes(), nil
}
