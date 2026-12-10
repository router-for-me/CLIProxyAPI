package helps

import (
	"bytes"
	"strconv"
	"strings"

	"github.com/MoeForge/moego/ojson"
)

var antigravityAGYBuiltinToolNames = map[string]struct{}{
	"call_mcp_tool":  {},
	"send_message":   {},
	"list_resources": {},
	"read_resource":  {},
	"manage_task":    {},
}

// RewriteAntigravityAGYToolResponse unwraps upstream call_mcp_tool function
// calls into the downstream tool name/arguments. It accepts a JSON body or an
// SSE payload and preserves ids, thought signatures and unrelated bytes.
func RewriteAntigravityAGYToolResponse(payload []byte) []byte {
	if len(payload) == 0 {
		return payload
	}
	trimmed := bytes.TrimSpace(payload)
	if len(trimmed) > 0 && (trimmed[0] == '{' || trimmed[0] == '[') {
		if rewritten, changed := rewriteAntigravityAGYResponseJSON(trimmed); changed {
			return rewritten
		}
		return payload
	}
	for _, line := range bytes.Split(payload, []byte("\n")) {
		if bytes.HasPrefix(bytes.TrimSpace(line), []byte("data:")) {
			return rewriteAntigravityAGYSSE(payload)
		}
	}
	return payload
}

func rewriteAntigravityAGYSSE(payload []byte) []byte {
	lines := bytes.Split(payload, []byte("\n"))
	changed := false
	for i, line := range lines {
		trimmed := bytes.TrimSpace(line)
		if !bytes.HasPrefix(trimmed, []byte("data:")) {
			continue
		}
		rest := bytes.TrimSpace(bytes.TrimPrefix(trimmed, []byte("data:")))
		if len(rest) == 0 || rest[0] != '{' {
			continue
		}
		rewritten, didChange := rewriteAntigravityAGYResponseJSON(rest)
		if !didChange {
			continue
		}
		lines[i] = append([]byte("data: "), rewritten...)
		changed = true
	}
	if !changed {
		return payload
	}
	return bytes.Join(lines, []byte("\n"))
}

// AntigravityAGYReplayProjection is the strict, replay-only subset of the
// caller projection. Omitted Arguments means an empty object; malformed or
// fragmented argument values do not establish an exact replay match.
func AntigravityAGYReplayProjection(call ojson.Result) (name, arguments string, ok bool) {
	args := call.Get("args")
	if !args.IsObject() || args.Get("ToolName").Type != ojson.String {
		return "", "", false
	}
	if value := args.Get("Arguments"); value.Exists() && !value.IsObject() {
		return "", "", false
	}
	return antigravityAGYProjectedToolCall(call)
}

func antigravityAGYProjectedToolCall(call ojson.Result) (name, arguments string, ok bool) {
	if call.Get("name").String() != "call_mcp_tool" {
		return "", "", false
	}
	args := call.Get("args")
	name = strings.TrimSpace(args.Get("ToolName").String())
	if name == "" {
		return "", "", false
	}
	arguments = "{}"
	if value := args.Get("Arguments"); value.Exists() {
		arguments = value.Raw
	}
	return name, arguments, true
}

func rewriteAntigravityAGYResponseJSON(payload []byte) ([]byte, bool) {
	doc := ojson.NewDoc(payload)
	changed := false
	for _, path := range []string{"response.candidates", "candidates"} {
		candidates := doc.Get(path)
		if !candidates.IsArray() {
			continue
		}
		for i := range candidates.Array() {
			partsPath := path + "." + strconv.Itoa(i) + ".content.parts"
			parts := doc.Get(partsPath)
			if !parts.IsArray() {
				continue
			}
			for j := range parts.Array() {
				callPath := partsPath + "." + strconv.Itoa(j) + ".functionCall"
				toolName, argsRaw, ok := antigravityAGYProjectedToolCall(doc.Get(callPath))
				if !ok {
					continue
				}
				_ = doc.Set(callPath+".name", toolName)
				if errSet := doc.SetRawBytes(callPath+".args", []byte(argsRaw)); errSet != nil {
					continue
				}
				changed = true
			}
		}
	}
	if !changed {
		return payload, false
	}
	return doc.Bytes(), true
}

// ApplyAntigravityAGYHistoryDoc rewrites past downstream tool calls/results in
// request.contents into the AGY call_mcp_tool shape. Role/grouping changes are
// a later phase; this only changes names/arguments/results.
func ApplyAntigravityAGYHistoryDoc(doc *ojson.Doc, serverName string, downstreamTools []string) bool {
	if doc == nil {
		return false
	}
	serverName = strings.TrimSpace(serverName)
	if serverName == "" {
		serverName = "tools"
	}
	downstream := make(map[string]struct{}, len(downstreamTools))
	for _, name := range downstreamTools {
		downstream[name] = struct{}{}
	}
	changed := false
	for _, contentsPath := range []string{"request.contents", "contents"} {
		contents := doc.Get(contentsPath)
		if !contents.IsArray() {
			continue
		}
		for i := range contents.Array() {
			partsPath := contentsPath + "." + strconv.Itoa(i) + ".parts"
			parts := doc.Get(partsPath)
			if !parts.IsArray() {
				continue
			}
			for j := range parts.Array() {
				partPath := partsPath + "." + strconv.Itoa(j)
				for _, field := range []string{"functionCall", "function_call"} {
					if antigravityAGYWrapHistoryCall(doc, partPath, field, serverName, downstream) {
						changed = true
					}
				}
				for _, field := range []string{"functionResponse", "function_response"} {
					if antigravityAGYWrapHistoryResult(doc, partPath, field, downstream) {
						changed = true
					}
				}
			}
		}
	}
	return changed
}

func antigravityAGYShouldWrapHistoryName(name string, downstream map[string]struct{}) bool {
	if _, ok := downstream[name]; ok {
		return true
	}
	_, builtin := antigravityAGYBuiltinToolNames[name]
	return !builtin
}

func antigravityAGYWrapHistoryCall(doc *ojson.Doc, partPath, field, serverName string, downstream map[string]struct{}) bool {
	callPath := partPath + "." + field
	call := doc.Get(callPath)
	if !call.Exists() {
		return false
	}
	name := strings.TrimSpace(call.Get("name").String())
	if name == "" {
		return false
	}
	if !antigravityAGYShouldWrapHistoryName(name, downstream) {
		return false
	}
	args := call.Get("args")
	argsRaw := "{}"
	if args.Exists() {
		argsRaw = args.Raw
	}
	wrapped := ojson.NewDocString(`{}`)
	_ = wrapped.SetRawBytes("Arguments", []byte(argsRaw))
	_ = wrapped.Set("ServerName", serverName)
	_ = wrapped.Set("ToolName", name)
	_ = doc.Set(callPath+".name", "call_mcp_tool")
	return doc.SetRawBytes(callPath+".args", wrapped.Bytes()) == nil
}

func antigravityAGYWrapHistoryResult(doc *ojson.Doc, partPath, field string, downstream map[string]struct{}) bool {
	responsePath := partPath + "." + field
	responsePart := doc.Get(responsePath)
	if !responsePart.Exists() {
		return false
	}
	name := strings.TrimSpace(responsePart.Get("name").String())
	if name == "" {
		return false
	}
	if !antigravityAGYShouldWrapHistoryName(name, downstream) {
		return false
	}
	response := responsePart.Get("response")
	output := antigravityAGYResponseOutput(response)
	wrapped := ojson.NewDocString(`{}`)
	if response.IsObject() {
		wrapped = ojson.NewDocString(response.Raw)
	}
	_ = wrapped.Set("output", output)
	if wrapped.Get("result").Exists() {
		_ = wrapped.Delete("result")
	}
	_ = doc.Set(responsePath+".name", "call_mcp_tool")
	return doc.SetRawBytes(responsePath+".response", wrapped.Bytes()) == nil
}

func antigravityAGYResponseOutput(response ojson.Result) string {
	if !response.Exists() {
		return ""
	}
	if output := response.Get("output"); output.Type == ojson.String {
		return output.String()
	}
	if result := response.Get("result"); result.Exists() {
		if result.Type == ojson.String {
			return result.String()
		}
		return result.Raw
	}
	if errValue := response.Get("error"); errValue.Exists() {
		if errValue.Type == ojson.String {
			return "Error: " + errValue.String()
		}
		return "Error: " + errValue.Raw
	}
	return response.Raw
}
