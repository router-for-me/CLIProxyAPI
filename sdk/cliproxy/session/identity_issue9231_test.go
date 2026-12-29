package session

import (
	"crypto/sha256"
	"encoding/hex"
	"runtime"
	"strings"
	"testing"

	"github.com/MoeForge/moego/json"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

type referenceCanonicalRoot struct {
	Version      string          `json:"version"`
	Format       string          `json:"format"`
	CallerScope  string          `json:"caller_scope"`
	Instructions []string        `json:"instructions,omitempty"`
	User         []canonicalPart `json:"user,omitempty"`
	Resource     string          `json:"resource,omitempty"`
}

func buildSyntheticMultimodalResponsesPayload(imageCount, imageBytes int, textFirst bool) []byte {
	var b strings.Builder
	b.Grow(imageCount*(imageBytes+64) + 512)
	b.WriteString(`{"model":"gpt-5.4","stream":true,"store":false,"parallel_tool_calls":true,"include":["reasoning.encrypted_content"],"input":[`)
	if textFirst {
		b.WriteString(`{"role":"user","content":[{"type":"input_text","text":"short first prompt"}]},{"role":"assistant","content":[{"type":"output_text","text":"short reply"}]},`)
	}
	b.WriteString(`{"role":"user","content":[`)
	blob := strings.Repeat("A", imageBytes)
	for i := 0; i < imageCount; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(`{"type":"input_image","image_url":"data:image/jpeg;base64,`)
		b.WriteString(blob)
		b.WriteString(`"}`)
	}
	b.WriteString(`]}]}`)
	return []byte(b.String())
}

func buildSyntheticMultimodalGeminiPayload(imageCount, imageBytes int, textFirst bool) []byte {
	var b strings.Builder
	b.Grow(imageCount*(imageBytes+80) + 512)
	b.WriteString(`{"cachedContent":"cachedContents/demo","contents":[`)
	if textFirst {
		b.WriteString(`{"role":"user","parts":[{"text":"short first prompt"}]},{"role":"model","parts":[{"text":"short reply"}]},`)
	}
	b.WriteString(`{"role":"user","parts":[`)
	blob := strings.Repeat("B", imageBytes)
	for i := 0; i < imageCount; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(`{"inlineData":{"mimeType":"image/jpeg","data":"`)
		b.WriteString(blob)
		b.WriteString(`"}}`)
	}
	b.WriteString(`]}]}`)
	return []byte(b.String())
}

func expectedResponsesImagesFirstID(imageCount, imageBytes int, callerScope string) string {
	urlValue := "data:image/jpeg;base64," + strings.Repeat("A", imageBytes)
	parts := make([]canonicalPart, imageCount)
	for i := range parts {
		parts[i] = canonicalPart{Kind: "image", Value: urlValue}
	}
	root := referenceCanonicalRoot{
		Version:     identityVersion,
		Format:      sdktranslator.FormatOpenAIResponse.String(),
		CallerScope: strings.TrimSpace(callerScope),
		User:        parts,
	}
	encoded, errMarshal := json.Marshal(root)
	if errMarshal != nil {
		panic(errMarshal)
	}
	sum := sha256.Sum256(encoded)
	return identityPrefix + hex.EncodeToString(sum[:])
}

func expectedGeminiImagesFirstID(imageCount, imageBytes int, callerScope string) string {
	dataValue := strings.Repeat("B", imageBytes)
	parts := make([]canonicalPart, imageCount)
	for i := range parts {
		parts[i] = canonicalPart{Kind: "inline_data", MIME: "image/jpeg", Value: dataValue}
	}
	root := referenceCanonicalRoot{
		Version:     identityVersion,
		Format:      sdktranslator.FormatGemini.String(),
		CallerScope: strings.TrimSpace(callerScope),
		User:        parts,
		Resource:    "cachedContents/demo",
	}
	encoded, errMarshal := json.Marshal(root)
	if errMarshal != nil {
		panic(errMarshal)
	}
	sum := sha256.Sum256(encoded)
	return identityPrefix + hex.EncodeToString(sum[:])
}

func measureMinTotalAllocBytes(fn func()) uint64 {
	// Warm up once before measuring, then take the minimum of two calls to
	// avoid one-time runtime/package initialization noise.
	fn()
	var minAlloc uint64 = ^uint64(0)
	for i := 0; i < 2; i++ {
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		fn()
		runtime.ReadMemStats(&after)
		delta := after.TotalAlloc - before.TotalAlloc
		if delta < minAlloc {
			minAlloc = delta
		}
	}
	return minAlloc
}

func TestDeriveIDAndEnrichAvoidRequestSizedAllocations_Issue9231(t *testing.T) {
	const (
		imageCount     = 16
		imageBytes     = 1 << 20 // 1 MiB per image -> 16 MiB total encoded image data
		maxAllowedHeap = 1 << 20 // Must stay far below the 16 MiB payload size
	)

	t.Run("images in first user message via Enrich", func(t *testing.T) {
		payload := buildSyntheticMultimodalResponsesPayload(imageCount, imageBytes, false)
		wantID := expectedResponsesImagesFirstID(imageCount, imageBytes, "caller-a")

		var gotID string
		allocBytes := measureMinTotalAllocBytes(func() {
			req := cliproxyexecutor.Request{
				Model:   "gpt-5.4",
				Payload: payload,
			}
			opts := cliproxyexecutor.Options{
				SourceFormat: sdktranslator.FormatOpenAIResponse,
				Metadata: map[string]any{
					cliproxyexecutor.CallerScopeMetadataKey: "caller-a",
				},
			}
			_, enrichedOpts := Enrich(req, opts)
			gotID = DerivedID(enrichedOpts.Metadata)
		})
		t.Logf("images-first Enrich/DeriveID alloc=%d bytes for payload=%d bytes", allocBytes, len(payload))

		if gotID != wantID {
			t.Fatalf("derived ID mismatch: got %q, want %q", gotID, wantID)
		}
		if allocBytes > maxAllowedHeap {
			t.Fatalf("Enrich/DeriveID allocated %d bytes for %d-byte payload (images first); want <= %d bytes", allocBytes, len(payload), maxAllowedHeap)
		}
	})

	t.Run("text first and large images in later message via Enrich", func(t *testing.T) {
		payload := buildSyntheticMultimodalResponsesPayload(imageCount, imageBytes, true)
		shortOnly := []byte(`{"model":"gpt-5.4","input":[{"role":"user","content":[{"type":"input_text","text":"short first prompt"}]}]}`)
		wantID := DeriveID(sdktranslator.FormatOpenAIResponse, shortOnly, "caller-a")
		if wantID == "" {
			t.Fatal("expected non-empty derived ID for short baseline payload")
		}

		var gotID string
		allocBytes := measureMinTotalAllocBytes(func() {
			req := cliproxyexecutor.Request{
				Model:   "gpt-5.4",
				Payload: payload,
			}
			opts := cliproxyexecutor.Options{
				SourceFormat: sdktranslator.FormatOpenAIResponse,
				Metadata: map[string]any{
					cliproxyexecutor.CallerScopeMetadataKey: "caller-a",
				},
			}
			_, enrichedOpts := Enrich(req, opts)
			gotID = DerivedID(enrichedOpts.Metadata)
		})
		t.Logf("images-later Enrich/DeriveID alloc=%d bytes for payload=%d bytes", allocBytes, len(payload))

		if gotID != wantID {
			t.Fatalf("derived ID mismatch: got %q, want %q", gotID, wantID)
		}
		if allocBytes > maxAllowedHeap {
			t.Fatalf("Enrich/DeriveID allocated %d bytes for %d-byte payload (images later); want <= %d bytes", allocBytes, len(payload), maxAllowedHeap)
		}
	})

	t.Run("gemini inlineData images in first user turn via DeriveID", func(t *testing.T) {
		payload := buildSyntheticMultimodalGeminiPayload(imageCount, imageBytes, false)
		wantID := expectedGeminiImagesFirstID(imageCount, imageBytes, "caller-a")

		var gotID string
		allocBytes := measureMinTotalAllocBytes(func() {
			gotID = DeriveID(sdktranslator.FormatGemini, payload, "caller-a")
		})
		t.Logf("gemini images-first DeriveID alloc=%d bytes for payload=%d bytes", allocBytes, len(payload))

		if gotID != wantID {
			t.Fatalf("derived ID mismatch: got %q, want %q", gotID, wantID)
		}
		if allocBytes > maxAllowedHeap {
			t.Fatalf("DeriveID allocated %d bytes for %d-byte Gemini payload; want <= %d bytes", allocBytes, len(payload), maxAllowedHeap)
		}
	})

	t.Run("escaped slash media images in first user message via Enrich", func(t *testing.T) {
		var b strings.Builder
		b.Grow(imageCount*(imageBytes+64) + 256)
		b.WriteString(`{"model":"gpt-5.4","input":[{"role":"user","content":[`)
		blob := strings.Repeat("A", imageBytes)
		for i := 0; i < imageCount; i++ {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString(`{"type":"input_image","image_url":"data:image\/jpeg;base64,`)
			b.WriteString(blob)
			b.WriteString(`"}`)
		}
		b.WriteString(`]}]}`)
		payload := []byte(b.String())
		wantID := expectedResponsesImagesFirstID(imageCount, imageBytes, "caller-a")

		var gotID string
		allocBytes := measureMinTotalAllocBytes(func() {
			req := cliproxyexecutor.Request{
				Model:   "gpt-5.4",
				Payload: payload,
			}
			opts := cliproxyexecutor.Options{
				SourceFormat: sdktranslator.FormatOpenAIResponse,
				Metadata: map[string]any{
					cliproxyexecutor.CallerScopeMetadataKey: "caller-a",
				},
			}
			_, enrichedOpts := Enrich(req, opts)
			gotID = DerivedID(enrichedOpts.Metadata)
		})
		t.Logf("escaped-slash images-first Enrich/DeriveID alloc=%d bytes for payload=%d bytes", allocBytes, len(payload))

		if gotID != wantID {
			t.Fatalf("derived ID mismatch: got %q, want %q", gotID, wantID)
		}
		if allocBytes > maxAllowedHeap {
			t.Fatalf("Enrich/DeriveID allocated %d bytes for %d-byte escaped-image payload; want <= %d bytes", allocBytes, len(payload), maxAllowedHeap)
		}
	})

	t.Run("deeply nested content avoids quadratic rescan", func(t *testing.T) {
		const (
			depth      = 256
			payloadLen = 4 << 20 // 4 MiB leaf payload
		)
		buildNested := func(levels int) []byte {
			var b strings.Builder
			b.Grow(payloadLen + levels*16 + 128)
			b.WriteString(`{"input":[{"role":"user","content":`)
			for i := 0; i < levels; i++ {
				b.WriteString(`{"content":`)
			}
			b.WriteString(`{"type":"input_image","image_url":"data:image/jpeg;base64,`)
			b.WriteString(strings.Repeat("C", payloadLen))
			b.WriteString(`"}`)
			for i := 0; i < levels; i++ {
				b.WriteByte('}')
			}
			b.WriteString(`}]}`)
			return []byte(b.String())
		}

		shallow := buildNested(1)
		deep := buildNested(depth)
		wantID, shallowScanned := deriveIDWithMetrics(sdktranslator.FormatOpenAIResponse, shallow, "caller-a")

		var (
			gotDeep     string
			deepScanned int64
		)
		allocBytes := measureMinTotalAllocBytes(func() {
			gotDeep, deepScanned = deriveIDWithMetrics(sdktranslator.FormatOpenAIResponse, deep, "caller-a")
		})

		t.Logf("nested 4MiB payload: depth=1 scanned=%d bytes, depth=%d scanned=%d bytes, alloc=%d bytes", shallowScanned, depth, deepScanned, allocBytes)
		if gotDeep != wantID {
			t.Fatalf("nested derived ID mismatch: got %q, want %q", gotDeep, wantID)
		}
		// Memoized container boundaries must keep scanning strictly linear O(N), not O(depth * N).
		maxScanned := int64(len(deep)) * 2
		if deepScanned > maxScanned {
			t.Fatalf("deeply nested DeriveID rescanned subtree: scanned=%d bytes for %d-byte payload (limit %d)", deepScanned, len(deep), maxScanned)
		}
		if allocBytes > maxAllowedHeap {
			t.Fatalf("deeply nested DeriveID allocated %d bytes for %d-byte payload; want <= %d bytes", allocBytes, len(deep), maxAllowedHeap)
		}

		var arrBuilder strings.Builder
		arrBuilder.Grow(payloadLen + depth*2 + 128)
		arrBuilder.WriteString(`{"input":[{"role":"user","content":`)
		for i := 0; i < depth; i++ {
			arrBuilder.WriteByte('[')
		}
		arrBuilder.WriteString(`{"type":"input_image","image_url":"data:image/jpeg;base64,`)
		arrBuilder.WriteString(strings.Repeat("C", payloadLen))
		arrBuilder.WriteString(`"}`)
		for i := 0; i < depth; i++ {
			arrBuilder.WriteByte(']')
		}
		arrBuilder.WriteString(`}]}`)
		deepArr := []byte(arrBuilder.String())
		gotDeepArr, deepArrScanned := deriveIDWithMetrics(sdktranslator.FormatOpenAIResponse, deepArr, "caller-a")
		t.Logf("nested array 4MiB payload: depth=%d scanned=%d bytes", depth, deepArrScanned)
		if gotDeepArr != wantID {
			t.Fatalf("nested array derived ID mismatch: got %q, want %q", gotDeepArr, wantID)
		}
		if deepArrScanned > int64(len(deepArr))*2 {
			t.Fatalf("deeply nested array DeriveID rescanned subtree: scanned=%d bytes for %d-byte payload", deepArrScanned, len(deepArr))
		}
	})
}

// legacyDeriveID reproduces the previous full-unmarshal + json.Marshal reference
// implementation to verify byte-identical derived IDs across all formats and edge cases.
func legacyDeriveID(format sdktranslator.Format, payload []byte, callerScope string) string {
	if len(payload) == 0 {
		return ""
	}
	var body map[string]any
	if errUnmarshal := json.Unmarshal(payload, &body); errUnmarshal != nil {
		return ""
	}
	root := referenceCanonicalRoot{
		Version:     identityVersion,
		Format:      format.String(),
		CallerScope: strings.TrimSpace(callerScope),
	}
	if sourceFormatEqual(format, sdktranslator.FormatGemini) || sourceFormatEqual(format, sdktranslator.FormatAntigravity) {
		reqBody := body
		if req, ok := body["request"].(map[string]any); ok {
			reqBody = req
		}
		root.Resource = legacyStringField(reqBody, "cachedContent", "cached_content")
	}
	switch {
	case sourceFormatEqual(format, sdktranslator.FormatGemini), sourceFormatEqual(format, sdktranslator.FormatAntigravity):
		root.Instructions, root.User = legacyGeminiRoot(body)
	case sourceFormatEqual(format, sdktranslator.FormatInteractions):
		root.Instructions, root.User = legacyInteractionsRoot(body)
	case sourceFormatEqual(format, sdktranslator.FormatOpenAIResponse), sourceFormatEqual(format, sdktranslator.FormatCodex):
		root.Instructions, root.User = legacyResponsesRoot(body)
	case sourceFormatEqual(format, sdktranslator.FormatClaude):
		root.Instructions, root.User = legacyMessagesRoot(body, true)
	default:
		root.Instructions, root.User = legacyMessagesRoot(body, false)
	}
	if len(root.User) == 0 {
		return ""
	}
	encoded, errMarshal := json.Marshal(root)
	if errMarshal != nil {
		return ""
	}
	sum := sha256.Sum256(encoded)
	return identityPrefix + hex.EncodeToString(sum[:])
}

func legacyMessagesRoot(body map[string]any, includeTopLevelSystem bool) ([]string, []canonicalPart) {
	instructions := make([]string, 0)
	if includeTopLevelSystem {
		if system, ok := body["system"]; ok {
			instructions = legacyAppendInstruction(instructions, system)
		}
	}
	messages, _ := body["messages"].([]any)
	for _, rawMessage := range messages {
		message, ok := rawMessage.(map[string]any)
		if !ok {
			continue
		}
		switch normalizedString(message["role"]) {
		case "system", "developer":
			instructions = legacyAppendInstruction(instructions, message["content"])
		case "user":
			parts := legacyCanonicalParts(message["content"])
			if len(parts) > 0 {
				return instructions, parts
			}
		}
	}
	return instructions, nil
}

func legacyResponsesRoot(body map[string]any) ([]string, []canonicalPart) {
	instructions := make([]string, 0)
	if value, ok := body["instructions"]; ok {
		instructions = legacyAppendInstruction(instructions, value)
	}
	input, ok := body["input"]
	if !ok {
		return instructions, nil
	}
	if inputString, okString := input.(string); okString {
		return instructions, legacyCanonicalParts(inputString)
	}
	items, _ := input.([]any)
	for _, rawItem := range items {
		item, okItem := rawItem.(map[string]any)
		if !okItem {
			continue
		}
		switch normalizedString(item["role"]) {
		case "system", "developer":
			instructions = legacyAppendInstruction(instructions, item["content"])
		case "user":
			parts := legacyCanonicalParts(item["content"])
			if len(parts) > 0 {
				return instructions, parts
			}
		}
	}
	return instructions, nil
}

func legacyGeminiRoot(body map[string]any) ([]string, []canonicalPart) {
	if req, ok := body["request"].(map[string]any); ok {
		body = req
	}
	instructions := make([]string, 0)
	if value, ok := legacyFirstField(body, "systemInstruction", "system_instruction"); ok {
		instructions = legacyAppendInstruction(instructions, legacyContentValue(value))
	}
	contents, _ := body["contents"].([]any)
	for _, rawContent := range contents {
		content, okContent := rawContent.(map[string]any)
		if !okContent || !legacyIsGeminiUserRole(content) {
			continue
		}
		parts := legacyCanonicalParts(legacyContentValue(content))
		if len(parts) > 0 {
			return instructions, parts
		}
	}
	return instructions, nil
}

func legacyIsGeminiUserRole(content map[string]any) bool {
	rawRole, exists := content["role"]
	if !exists || rawRole == nil {
		return true
	}
	role, ok := rawRole.(string)
	if !ok {
		return false
	}
	trimmed := strings.ToLower(strings.TrimSpace(role))
	return trimmed == "" || trimmed == "user"
}

func legacyInteractionsRoot(body map[string]any) ([]string, []canonicalPart) {
	instructions := make([]string, 0)
	if value, ok := legacyFirstField(body, "system_instruction", "systemInstruction"); ok {
		instructions = legacyAppendInstruction(instructions, legacyContentValue(value))
	}
	input, ok := body["input"]
	if !ok {
		return instructions, nil
	}
	if inputString, okString := input.(string); okString {
		return instructions, legacyCanonicalParts(inputString)
	}
	for _, entry := range legacyFlattenInteractionEntries(input) {
		if text, okString := entry.(string); okString {
			return instructions, legacyCanonicalParts(text)
		}
		step, okStep := entry.(map[string]any)
		if !okStep {
			continue
		}
		role := normalizedString(step["role"])
		stepType := normalizedString(step["type"])
		if role == "system" || role == "developer" || stepType == "system_instruction" || stepType == "developer_instruction" {
			instructions = legacyAppendInstruction(instructions, legacyContentValue(step))
			continue
		}
		if role == "user" || stepType == "user_input" || ((stepType == "message" || stepType == "") && role == "") {
			return instructions, legacyCanonicalParts(legacyContentValue(step))
		}
	}
	return instructions, nil
}

func legacyFlattenInteractionEntries(value any) []any {
	entries := make([]any, 0)
	var appendValue func(any, string)
	appendValue = func(current any, inheritedRole string) {
		switch typed := current.(type) {
		case []any:
			for _, child := range typed {
				appendValue(child, inheritedRole)
			}
		case map[string]any:
			role := normalizedString(typed["role"])
			if role == "" {
				role = inheritedRole
			}
			if steps, ok := typed["steps"].([]any); ok {
				for _, child := range steps {
					appendValue(child, role)
				}
				return
			}
			if role != "" && normalizedString(typed["role"]) == "" {
				cloned := make(map[string]any, len(typed)+1)
				for key, child := range typed {
					cloned[key] = child
				}
				cloned["role"] = role
				typed = cloned
			}
			entries = append(entries, typed)
		default:
			entries = append(entries, typed)
		}
	}
	appendValue(value, "")
	return entries
}

func legacyAppendInstruction(instructions []string, value any) []string {
	parts := legacyCanonicalParts(value)
	var builder strings.Builder
	for _, part := range parts {
		if part.Kind != "text" || part.Value == "" {
			continue
		}
		if builder.Len() > 0 {
			builder.WriteByte('\n')
		}
		builder.WriteString(part.Value)
	}
	if builder.Len() == 0 {
		return instructions
	}
	runes := []rune(builder.String())
	if len(runes) > instructionRuneLimit {
		return append(instructions, string(runes[:instructionRuneLimit]))
	}
	return append(instructions, builder.String())
}

func legacyCanonicalParts(value any) []canonicalPart {
	parts := make([]canonicalPart, 0)
	legacyAppendCanonicalParts(&parts, value)
	return parts
}

func legacyAppendCanonicalParts(parts *[]canonicalPart, value any) {
	switch typed := value.(type) {
	case nil:
		return
	case string:
		if typed != "" {
			*parts = append(*parts, canonicalPart{Kind: "text", Value: typed})
		}
	case []any:
		for _, child := range typed {
			legacyAppendCanonicalParts(parts, child)
		}
	case map[string]any:
		if text, ok := typed["text"].(string); ok {
			legacyAppendCanonicalParts(parts, text)
			return
		}
		if nested, ok := typed["content"]; ok && nested != nil {
			legacyAppendCanonicalParts(parts, nested)
			return
		}
		if nested, ok := typed["parts"]; ok && nested != nil {
			legacyAppendCanonicalParts(parts, nested)
			return
		}
		if imageURL, ok := typed["image_url"]; ok && imageURL != nil {
			legacyAppendMediaPart(parts, "image", imageURL, "")
			return
		}
		if inlineData, ok := legacyFirstField(typed, "inlineData", "inline_data"); ok {
			legacyAppendMediaPart(parts, "inline_data", inlineData, "")
			return
		}
		if fileData, ok := legacyFirstField(typed, "fileData", "file_data"); ok {
			legacyAppendMediaPart(parts, "file", fileData, "")
			return
		}
		if source, ok := typed["source"]; ok && source != nil {
			legacyAppendMediaPart(parts, normalizedString(typed["type"]), source, normalizedString(typed["media_type"]))
			return
		}
		for _, key := range []string{"content", "parts", "image_url", "inlineData", "inline_data", "fileData", "file_data", "source"} {
			if _, ok := typed[key]; ok {
				return
			}
		}
		normalized := normalizeJSONValue(typed)
		encoded, errMarshal := json.Marshal(normalized)
		if errMarshal == nil && len(encoded) > 0 {
			*parts = append(*parts, canonicalPart{Kind: "json", Value: string(encoded)})
		}
	default:
		encoded, errMarshal := json.Marshal(typed)
		if errMarshal == nil && len(encoded) > 0 {
			*parts = append(*parts, canonicalPart{Kind: "json", Value: string(encoded)})
		}
	}
}

func legacyAppendMediaPart(parts *[]canonicalPart, kind string, value any, fallbackMIME string) {
	kind = strings.TrimSpace(kind)
	if kind == "" {
		kind = "media"
	}
	switch typed := value.(type) {
	case string:
		if typed != "" {
			*parts = append(*parts, canonicalPart{Kind: kind, MIME: fallbackMIME, Value: typed})
		}
	case map[string]any:
		mime := legacyStringField(typed, "mimeType", "mime_type", "media_type")
		if mime == "" {
			mime = fallbackMIME
		}
		mediaValue := legacyStringField(typed, "url", "uri", "fileUri", "file_uri", "data")
		if mediaValue != "" {
			*parts = append(*parts, canonicalPart{Kind: kind, MIME: mime, Value: mediaValue})
		}
	default:
		legacyAppendCanonicalParts(parts, typed)
	}
}

func legacyContentValue(value any) any {
	object, ok := value.(map[string]any)
	if !ok {
		return value
	}
	if content, exists := object["content"]; exists && content != nil {
		return content
	}
	if parts, exists := object["parts"]; exists && parts != nil {
		return parts
	}
	if text, exists := object["text"]; exists && text != nil {
		return text
	}
	if _, hasContent := object["content"]; hasContent {
		return nil
	}
	if _, hasParts := object["parts"]; hasParts {
		return nil
	}
	if _, hasText := object["text"]; hasText {
		return nil
	}
	return object
}

func legacyFirstField(object map[string]any, keys ...string) (any, bool) {
	for _, key := range keys {
		if value, ok := object[key]; ok && value != nil {
			return value, true
		}
	}
	return nil, false
}

func legacyStringField(object map[string]any, keys ...string) string {
	value, ok := legacyFirstField(object, keys...)
	if !ok {
		return ""
	}
	text, _ := value.(string)
	return strings.TrimSpace(text)
}

func TestDeriveIDMatchesLegacyMarshalHashAcrossFormatsAndEdgeCases_Issue9231(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name        string
		format      sdktranslator.Format
		callerScope string
		payload     []byte
	}{
		{
			name:        "responses html control unicode escapes and emoji",
			format:      sdktranslator.FormatOpenAIResponse,
			callerScope: "caller<>&\x00\"\\",
			payload:     []byte(`{"instructions":["<script>&\"\\\n\t\r\b\f\u0000\u001f\u2028\u2029",{"text":"` + strings.Repeat("界", 49) + `"},{"text":"after-newline"}],"input":[{"role":"developer","content":"dev <1> & 2"},{"role":"user","content":[{"type":"input_text","text":"hello \u003cworld\u003e & \uD83D\uDE00 \uD800 \u2028\u2029 \/ line\nnext"},{"type":"input_image","image_url":"data:image\/jpeg;base64,QUJD"}]}]}`),
		},
		{
			name:        "responses raw invalid UTF-8 byte in string and caller scope",
			format:      sdktranslator.FormatOpenAIResponse,
			callerScope: "caller\xffscope",
			payload:     []byte("{\"input\":\"prefix\xffsuffix\"}"),
		},
		{
			name:        "responses duplicate keys last-wins",
			format:      sdktranslator.FormatCodex,
			callerScope: "caller-dup",
			payload:     []byte(`{"instructions":"old","instructions":"new","input":[{"role":"assistant","role":"user","content":"old-msg","content":[{"text":"first-win-no","text":null,"image_url":{"url":"https://old","url":null,"data":"https://new"}}]}]}`),
		},
		{
			name:        "openai generic json fallback cache_control stripping and primitives",
			format:      sdktranslator.FormatOpenAI,
			callerScope: "caller-json",
			payload:     []byte(`{"messages":[{"role":"user","content":[{"text":null,"cache_control":{"type":"ephemeral"}," CACHE_CONTROL ":1,"nested":[{"cache_control":"x","n":1.0,"e":1e2,"b":true,"f":false}]},1.0,true,false,{"type":"custom","k":"v"}]}]}`),
		},
		{
			name:        "openai text empty string short-circuits media fields",
			format:      sdktranslator.FormatOpenAI,
			callerScope: "caller-empty-text",
			payload:     []byte(`{"messages":[{"role":"user","content":[{"text":"","image_url":"https://ignored.example/1.png"}]},{"role":"user","content":"second-turn"}]}`),
		},
		{
			name:        "claude top-level system and source media with fallback mime",
			format:      sdktranslator.FormatClaude,
			callerScope: "caller-claude",
			payload:     []byte(`{"system":[{"type":"text","text":"` + strings.Repeat("x", 49) + `"},{"type":"text","text":"overflow"}],"messages":[{"role":"user","content":[{"type":"image","media_type":"image/webp","source":{"type":"base64","data":"QUJD"}},{"type":"document","source":{"media_type":"application/pdf","data":"UERGAQ=="}},{"type":"image","source":["nested-text"]}]}]}`),
		},
		{
			name:        "claude media non-string url does not fall through to data",
			format:      sdktranslator.FormatClaude,
			callerScope: "caller-media-shadow",
			payload:     []byte(`{"messages":[{"role":"user","content":[{"image_url":{"url":123,"data":"should-not-use"}},{"text":"fallback-ok"}]}]}`),
		},
		{
			name:        "gemini nested request cachedContent and fileData aliases",
			format:      sdktranslator.FormatAntigravity,
			callerScope: "caller-gem",
			payload:     []byte(`{"request":{"cachedContent":null,"cached_content":"cachedContents/xyz","systemInstruction":{"parts":[{"text":"sys"}]},"contents":[{"role":"model","parts":[{"text":"ignore"}]},{"parts":[{"fileData":{"mimeType":"image/png","fileUri":"gs://bucket/a.png"}},{"file_data":{"mime_type":"image/jpeg","file_uri":"gs://bucket/b.jpg"}}]}]}}`),
		},
		{
			name:        "gemini duplicate request null falls back to outer body",
			format:      sdktranslator.FormatGemini,
			callerScope: "caller-gem-dup",
			payload:     []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"inner"}]}]},"request":null,"contents":[{"role":"user","parts":[{"text":"outer"}]}]}`),
		},
		{
			name:        "interactions nested steps inherited role into fallback json",
			format:      sdktranslator.FormatInteractions,
			callerScope: "caller-inter-1",
			payload:     []byte(`{"system_instruction":{"text":"inst"},"input":[{"role":"system","steps":[{"text":"sub-inst"}]},{"role":"user","steps":[{"role":"   ","foo":"bar","cache_control":"drop"}]}]}`),
		},
		{
			name:        "interactions empty string entry stops immediately",
			format:      sdktranslator.FormatInteractions,
			callerScope: "caller-inter-2",
			payload:     []byte(`{"input":["",{"role":"user","content":"later"}]}`),
		},
		{
			name:        "interactions empty user step stops immediately",
			format:      sdktranslator.FormatInteractions,
			callerScope: "caller-inter-3",
			payload:     []byte(`{"input":[{"role":"user","content":null},{"role":"user","content":"later"}]}`),
		},
		{
			name:        "escaped json object keys",
			format:      sdktranslator.FormatOpenAIResponse,
			callerScope: "caller-esc-key",
			payload:     []byte(`{"in\u0070ut":[{"\u0072ole":"user","con\u0074ent":[{"\u0074ext":"escaped-key-ok"}]}]}`),
		},
		{
			name:        "invalid json after valid first turn returns empty",
			format:      sdktranslator.FormatOpenAIResponse,
			callerScope: "caller-bad",
			payload:     []byte(`{"input":[{"role":"user","content":"hi"}], broken}`),
		},
		{
			name:        "non-object top-level json returns empty",
			format:      sdktranslator.FormatOpenAIResponse,
			callerScope: "caller-arr",
			payload:     []byte(`[{"role":"user","content":"hi"}]`),
		},
		{
			name:        "null top-level json returns empty",
			format:      sdktranslator.FormatOpenAIResponse,
			callerScope: "caller-null",
			payload:     []byte(`null`),
		},
		{
			name:        "whitespace padded json object",
			format:      sdktranslator.FormatOpenAIResponse,
			callerScope: "caller-ws",
			payload:     []byte("  \n\t {\"input\":\"trimmed\"} \r\n "),
		},
		{
			name:        "unpaired high surrogate followed by unicode escape A",
			format:      sdktranslator.FormatOpenAIResponse,
			callerScope: "caller-surrogate",
			payload:     []byte(`{"input":"\uD800\u0041"}`),
		},
		{
			name:        "unpaired high surrogate followed by unicode escape B",
			format:      sdktranslator.FormatOpenAIResponse,
			callerScope: "caller-surrogate",
			payload:     []byte(`{"input":"\uD800\u0042"}`),
		},
		{
			name:        "unpaired high surrogate followed by another high surrogate and low surrogate",
			format:      sdktranslator.FormatOpenAIResponse,
			callerScope: "caller-surrogate-chain",
			payload:     []byte(`{"input":"\uD800\uD83D\uDE00"}`),
		},
		{
			name:        "overflow number in unselected top-level field returns empty",
			format:      sdktranslator.FormatOpenAIResponse,
			callerScope: "caller-overflow-top",
			payload:     []byte(`{"input":"hello","other":1e400}`),
		},
		{
			name:        "negative overflow number in later message returns empty",
			format:      sdktranslator.FormatOpenAIResponse,
			callerScope: "caller-overflow-later",
			payload:     []byte(`{"input":[{"role":"user","content":"hello"},{"role":"assistant","content":"ok","score":-1e400}]}`),
		},
		{
			name:        "underflow tiny number matches legacy behavior",
			format:      sdktranslator.FormatOpenAIResponse,
			callerScope: "caller-underflow",
			payload:     []byte(`{"input":"hello","tiny":1e-400}`),
		},
		{
			name:        "zero with huge exponent remains valid",
			format:      sdktranslator.FormatOpenAIResponse,
			callerScope: "caller-zero-exp",
			payload:     []byte(`{"input":"hello","zero":0e400}`),
		},
		{
			name:        "max float64 remains valid",
			format:      sdktranslator.FormatOpenAIResponse,
			callerScope: "caller-max-f64",
			payload:     []byte(`{"input":"hello","max":1.7976931348623157e+308}`),
		},
		{
			name:        "just above max float64 returns empty",
			format:      sdktranslator.FormatOpenAIResponse,
			callerScope: "caller-above-max-f64",
			payload:     []byte(`{"input":"hello","over":1.7976931348623159e+308}`),
		},
		{
			name:        "escaped whitespace around object media url trimmed identically",
			format:      sdktranslator.FormatOpenAIResponse,
			callerScope: "caller-trim-media",
			payload:     []byte(`{"input":[{"role":"user","content":[{"image_url":{"url":" \u0020\tdata:image\/jpeg;base64,QUJD\u00a0\n "}}]}]}`),
		},
		{
			name:        "escaped whitespace only object media url ignored identically",
			format:      sdktranslator.FormatOpenAIResponse,
			callerScope: "caller-trim-empty",
			payload:     []byte(`{"input":[{"role":"user","content":[{"image_url":{"url":" \u0020\t\u00a0\n "}}]},{"role":"user","content":"second"}]}`),
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			want := legacyDeriveID(tc.format, tc.payload, tc.callerScope)
			got := DeriveID(tc.format, tc.payload, tc.callerScope)
			if got != want {
				t.Fatalf("DeriveID() = %q, want legacy %q", got, want)
			}
		})
	}

	t.Run("unpaired surrogate session isolation", func(t *testing.T) {
		t.Parallel()
		idA := DeriveID(sdktranslator.FormatOpenAIResponse, []byte(`{"input":"\uD800\u0041"}`), "caller-surrogate")
		idB := DeriveID(sdktranslator.FormatOpenAIResponse, []byte(`{"input":"\uD800\u0042"}`), "caller-surrogate")
		if idA == "" || idB == "" || idA == idB {
			t.Fatalf("unpaired surrogate payloads collided or returned empty: idA=%q idB=%q", idA, idB)
		}
	})
}
