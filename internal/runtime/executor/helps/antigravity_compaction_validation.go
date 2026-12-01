package helps

import (
	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/antigravity"
)

// AntigravityCompactionToolsSafe verifies the final tool controls without changing the payload.
func AntigravityCompactionToolsSafe(doc *ojson.Doc) bool {
	return doc != nil && compactionToolContainerSafe(doc.Get("@this"), make(map[string]bool), true)
}

// Iterate object members rather than looking up paths, which can hide a second
// key. Flat and wrapped controls share the same namespace for duplicate checks.
func compactionToolContainerSafe(obj ojson.Result, seen map[string]bool, allowRequest bool) bool {
	if !obj.IsObject() {
		return false
	}
	safe := true
	var hasDeclarations, disabled bool
	obj.ForEach(func(key, value ojson.Result) bool {
		name := key.Str
		switch name {
		case "additional_tools":
			name = "additionalTools"
		case "tool_choice":
			name = "toolChoice"
		case "tool_config":
			name = "toolConfig"
		case "request", "tools", "additionalTools", "toolChoice", "toolConfig":
		default:
			return true
		}
		if seen[name] {
			safe = false
			return false
		}
		seen[name] = true
		switch name {
		case "request":
			safe = allowRequest && compactionToolContainerSafe(value, seen, false)
		case "additionalTools", "toolChoice":
			safe = value.Type == ojson.Null
		case "tools":
			if value.Type != ojson.Null {
				safe = compactionDeclarationsOnly(value)
				hasDeclarations = safe && len(value.Array()) != 0
			}
		case "toolConfig":
			if value.Type != ojson.Null {
				disabled, safe = compactionToolConfigSafe(value)
			}
		}
		return safe
	})
	return safe && (!hasDeclarations || disabled)
}

func compactionDeclarationsOnly(tools ojson.Result) bool {
	if !tools.IsArray() {
		return false
	}
	for _, tool := range tools.Array() {
		if !tool.IsObject() {
			return false
		}
		count := 0
		safe := true
		tool.ForEach(func(key, value ojson.Result) bool {
			count++
			safe = count == 1 && (key.Str == "functionDeclarations" || key.Str == "function_declarations") && value.IsArray()
			// Function declaration parameters are data, not tool controls.
			return safe
		})
		if !safe || count != 1 {
			return false
		}
	}
	return true
}

func compactionToolConfigSafe(cfg ojson.Result) (disabled, safe bool) {
	if !cfg.IsObject() {
		return false, false
	}
	safe = true
	seenInvocationOption := false
	cfg.ForEach(func(key, value ojson.Result) bool {
		switch key.Str {
		case "includeServerSideToolInvocations", "include_server_side_tool_invocations":
			safe = !seenInvocationOption && (value.Type == ojson.False || value.Type == ojson.Null)
			seenInvocationOption = true
		case "functionCallingConfig", "function_calling_config":
			safe = !disabled && compactionFunctionCallingDisabled(value)
			disabled = safe
		default:
			safe = false
		}
		return safe
	})
	return disabled, safe
}

func compactionFunctionCallingDisabled(cfg ojson.Result) bool {
	if !cfg.IsObject() {
		return false
	}
	safe := true
	seen := make(map[string]bool)
	cfg.ForEach(func(key, value ojson.Result) bool {
		name := key.Str
		if name == "allowed_function_names" {
			name = "allowedFunctionNames"
		}
		if seen[name] {
			safe = false
			return false
		}
		seen[name] = true
		if name == "mode" {
			number, exact := antigravity.ParseExactJSONInt64(value)
			safe = value.Str == "NONE" || (value.Type == ojson.Number && exact && number == 3)
		}
		return safe
	})
	return safe && seen["mode"]
}
