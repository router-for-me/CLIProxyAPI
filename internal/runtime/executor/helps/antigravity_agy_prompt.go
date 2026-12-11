package helps

import (
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"strings"

	"github.com/MoeForge/moego/ojson"
)

// The frozen AGY CLI 1.5.25 custom-agent system prompt template; the 1.5.28
// capture is byte-identical for this template. Only the
// <System Prompt> body and the <mcp_servers> list are dynamic; everything else
// is copied verbatim from the isolated capture. <user_information> is omitted
// on purpose (see docs/plans/2026-12-09-agy-content-profile.md).
//
//go:embed fixtures/antigravity_agy_prompt_1_5_25.tmpl
var antigravityAGYPromptTemplate string

// The same template rendered with the capture's system prompt body and the
// docs/read MCP server; the renderer test compares against it byte for byte.
//
//go:embed fixtures/antigravity_agy_prompt_1_5_25_capture.txt
var antigravityAGYCapturePrompt string

const (
	// AntigravityAGYPromptTemplateSHA256 pins the frozen template bytes.
	AntigravityAGYPromptTemplateSHA256 = "6e35cc0312ef9faa4a1f2c0faa31b34eb05c044cc2bcbe3e50eac10d24201c07"
	// AntigravityAGYPromptVersion is the agy release the template came from.
	AntigravityAGYPromptVersion = "1.5.25"
)

const (
	antigravityAGYSystemPromptPlaceholder = "{{SYSTEM_PROMPT}}"
	antigravityAGYMCPServersPlaceholder   = "{{MCP_SERVERS}}"
)

// AntigravityAGYMCPServer is one generated MCP server block.
type AntigravityAGYMCPServer struct {
	Name string
	// Tools are Eager in the generated prompt: the compact catalog in the
	// system prompt already describes their arguments, so the model must not
	// be told to read schema files. Lazy is used only by the capture golden
	// test.
	Tools []string
	Lazy  bool
}

// RenderAntigravityAGYSystemPrompt renders the frozen template with the
// caller's system prompt and the generated MCP server list. The output is
// deterministic for the same inputs.
func RenderAntigravityAGYSystemPrompt(systemPrompt string, servers []AntigravityAGYMCPServer) string {
	var serverList strings.Builder
	for _, server := range servers {
		name := strings.TrimSpace(server.Name)
		if name == "" {
			continue
		}
		serverList.WriteString("# ")
		serverList.WriteString(name)
		if server.Lazy {
			serverList.WriteString("\nLazy:\n")
		} else {
			serverList.WriteString("\nEager:\n")
		}
		for _, tool := range server.Tools {
			tool = strings.TrimSpace(tool)
			if tool == "" {
				continue
			}
			serverList.WriteString(tool)
			serverList.WriteString("\n")
		}
	}

	rendered := strings.ReplaceAll(antigravityAGYPromptTemplate, antigravityAGYSystemPromptPlaceholder, systemPrompt)
	return strings.ReplaceAll(rendered, antigravityAGYMCPServersPlaceholder, strings.TrimSuffix(serverList.String(), "\n"))
}

// AntigravityAGYPromptTemplateDigest returns the SHA-256 of the embedded
// template, for the version-pin test and upgrade tooling.
func AntigravityAGYPromptTemplateDigest() string {
	sum := sha256.Sum256([]byte(antigravityAGYPromptTemplate))
	return hex.EncodeToString(sum[:])
}

// AntigravityAGYCapturePromptText exposes the capture-rendered prompt for the
// golden test without duplicating the fixture.
func AntigravityAGYCapturePromptText() string { return antigravityAGYCapturePrompt }

// AntigravitySystemPromptTextDoc returns the current system prompt text from
// either the canonical request.systemInstruction or a top-level alias,
// concatenating all text parts. Empty means no system prompt was sent.
// antigravitySystemInstructionPaths lists the accepted spellings of the system
// instruction in precedence order: the nested request form before the flat
// top-level form, and within each the camelCase key before its snake_case
// alias, which the request path also preserves.
var antigravitySystemInstructionPaths = []string{
	"request.systemInstruction",
	"request.system_instruction",
	"systemInstruction",
	"system_instruction",
}

// AntigravitySystemPromptTextDoc returns the caller's system text joined with
// newlines, reading the first instruction spelling that carries text.
func AntigravitySystemPromptTextDoc(doc *ojson.Doc) string {
	if doc == nil {
		return ""
	}
	texts := make([]string, 0, 2)
	for _, path := range antigravitySystemInstructionPaths {
		instruction := doc.Get(path)
		if !instruction.Exists() {
			continue
		}
		before := len(texts)
		instruction.Get("parts").ForEach(func(_, part ojson.Result) bool {
			if text := part.Get("text"); text.Type == ojson.String {
				texts = append(texts, text.String())
			}
			return true
		})
		if len(texts) > before {
			break
		}
	}
	return strings.Join(texts, "\n")
}

// ApplyAntigravityAGYSystemPromptDoc replaces the request system instruction
// with the AGY custom-agent template. It returns false when the profile is not
// active or the replacement did not change the document.
func ApplyAntigravityAGYSystemPromptDoc(doc *ojson.Doc, servers []AntigravityAGYMCPServer) bool {
	return ApplyAntigravityAGYSystemPromptDocWithSuffix(doc, servers, "")
}

// ApplyAntigravityAGYSystemPromptDocWithSuffix is ApplyAntigravityAGYSystemPromptDoc
// with extra text appended inside <System Prompt> (the MCP catalog/guardrails).
func ApplyAntigravityAGYSystemPromptDocWithSuffix(doc *ojson.Doc, servers []AntigravityAGYMCPServer, suffix string) bool {
	if doc == nil {
		return false
	}
	systemPrompt := AntigravitySystemPromptTextDoc(doc)
	// Keep the transform idempotent when an already-rendered prompt is passed
	// through again (retry/continuation paths): unwrap the captured body and
	// render once.
	const systemOpen = "<System Prompt>\n"
	if strings.HasPrefix(systemPrompt, systemOpen) {
		if end := strings.Index(systemPrompt, "\n</System Prompt>"); end > len(systemOpen) {
			systemPrompt = systemPrompt[len(systemOpen):end]
		}
	}
	if suffix != "" && strings.HasSuffix(systemPrompt, suffix) {
		suffix = ""
	}
	rendered := RenderAntigravityAGYSystemPrompt(systemPrompt+suffix, servers)
	if rendered == "" {
		return false
	}
	currentRole := doc.Get("request.systemInstruction.role").String()
	currentParts := doc.Get("request.systemInstruction.parts")
	supersededLeft := false
	for _, path := range antigravitySystemInstructionPaths[1:] {
		if doc.Get(path).Exists() {
			supersededLeft = true
			break
		}
	}
	alreadyRendered := currentRole == "user" && currentParts.IsArray() &&
		len(currentParts.Array()) == 1 &&
		doc.Get("request.systemInstruction.parts.0.text").String() == rendered &&
		!supersededLeft
	if alreadyRendered {
		return false
	}
	_ = doc.Set("request.systemInstruction.role", "user")
	_ = doc.Set("request.systemInstruction.parts", []any{map[string]any{"text": rendered}})
	// The rendered instruction is the only one left: a second spelling of
	// the same field would conflict with it on the wire.
	for _, path := range antigravitySystemInstructionPaths[1:] {
		if doc.Get(path).Exists() {
			_ = doc.Delete(path)
		}
	}
	return true
}
