package session

import (
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
)

const officialAntigravityTripletMaxLineSpan = 20

// AntigravitySystemInstructionSessionID extracts the canonical lowercase UUID
// from an official Antigravity CLI <user_information> metadata triplet embedded
// in a request payload's system instruction fields.
//
// In direct Gemini API mode (GOOGLE_GEMINI_BASE_URL), official Antigravity CLI
// strips transport session fields (such as sessionId) while preserving the
// verified system instruction triplet:
//
//	App Data Directory: <non-empty path>
//	Conversation ID: <canonical-uuid>
//	Artifact Directory Path: <dir>/brain/<same-uuid>  (or <dir>\brain\<same-uuid>)
func AntigravitySystemInstructionSessionID(payload []byte) string {
	if len(payload) == 0 {
		return ""
	}
	root := newSessionObject(util.ParseGJSONBytesNoCopy(payload))
	if !root.Exists() {
		return ""
	}
	reqRoot := root
	req := root.Get("request")
	hasNestedReq := req.Exists() && !root.Get("contents").Exists()
	if hasNestedReq {
		reqRoot = newSessionObject(req)
	}
	return antigravitySystemInstructionSessionIDFromObjects(root, reqRoot, hasNestedReq)
}

func antigravitySystemInstructionSessionIDFromObjects(root, reqRoot sessionObject, hasNestedReq bool) string {
	if !root.Exists() {
		return ""
	}
	if id := extractAntigravitySystemInstructionID(root); id != "" {
		return id
	}
	if hasNestedReq {
		return extractAntigravitySystemInstructionID(reqRoot)
	}
	return ""
}

func extractAntigravitySystemInstructionID(obj sessionObject) string {
	if len(obj.fields) == 0 {
		return ""
	}
	for _, field := range []string{"systemInstruction", "system_instruction", "instructions", "system"} {
		node, exists := obj.fields[field]
		if !exists || !node.Exists() || node.Type == ojson.Null {
			continue
		}
		if !strings.Contains(node.Raw, "Conversation ID:") && !strings.Contains(node.Raw, "\\u") {
			continue
		}
		parts := collectSystemInstructionTextParts(node)
		if id := extractOfficialAntigravityConversationID(parts); id != "" {
			return id
		}
	}
	return ""
}

func collectSystemInstructionTextParts(node ojson.Result) []string {
	switch {
	case node.Type == ojson.String:
		if s := node.String(); s != "" {
			return []string{s}
		}
		return nil
	case node.IsArray():
		var parts []string
		node.ForEach(func(_, item ojson.Result) bool {
			if item.Type == ojson.String {
				if s := item.String(); s != "" {
					parts = append(parts, s)
				}
				return true
			}
			if item.IsObject() {
				if text := getFirstWinsObjectField(item, "text"); text.Type == ojson.String {
					if s := text.String(); s != "" {
						parts = append(parts, s)
					}
				}
			}
			return true
		})
		return parts
	case node.IsObject():
		if partsNode := getFirstWinsObjectField(node, "parts"); partsNode.IsArray() {
			var parts []string
			partsNode.ForEach(func(_, part ojson.Result) bool {
				if part.Type == ojson.String {
					if s := part.String(); s != "" {
						parts = append(parts, s)
					}
					return true
				}
				if part.IsObject() {
					if text := getFirstWinsObjectField(part, "text"); text.Type == ojson.String {
						if s := text.String(); s != "" {
							parts = append(parts, s)
						}
					}
				}
				return true
			})
			return parts
		}
		if text := getFirstWinsObjectField(node, "text"); text.Type == ojson.String {
			if s := text.String(); s != "" {
				return []string{s}
			}
		}
	}
	return nil
}

// extractOfficialAntigravityConversationID extracts the canonical lowercase UUID
// from an official Antigravity CLI <user_information> metadata triplet across
// system instruction text parts.
//
// All three lines must appear within a compact 20-line window and Artifact
// Directory Path must end in a path-separated "brain/<uuid>" segment whose UUID
// matches Conversation ID. When multiple valid triplets exist (for example,
// quoted examples earlier in a prompt followed by the trailing <user_information>
// block), the last valid match wins.
func extractOfficialAntigravityConversationID(systemParts []string) string {
	if len(systemParts) == 0 {
		return ""
	}
	hasCandidate := false
	for _, part := range systemParts {
		if strings.Contains(part, "Conversation ID:") {
			hasCandidate = true
			break
		}
	}
	if !hasCandidate {
		return ""
	}

	const (
		prefixAppData  = "App Data Directory:"
		prefixConvID   = "Conversation ID:"
		prefixArtifact = "Artifact Directory Path:"
	)

	var (
		appDataVal   string
		appDataLine  = -1
		convIDVal    string
		convIDLine   = -1
		artifactVal  string
		artifactLine = -1
		lineNo       = 0
		matchedUUID  string
	)

	tryRecordMatch := func() {
		if appDataVal == "" || convIDVal == "" || artifactVal == "" {
			return
		}
		minLine := min(appDataLine, min(convIDLine, artifactLine))
		maxLine := max(appDataLine, max(convIDLine, artifactLine))
		if maxLine-minLine > officialAntigravityTripletMaxLineSpan {
			return
		}
		if artifactPathMatchesBrainUUID(artifactVal, convIDVal) {
			matchedUUID = strings.Clone(strings.ToLower(convIDVal))
		}
	}

	for _, part := range systemParts {
		if part == "" {
			continue
		}
		rem := part
		for {
			var line string
			if idx := strings.IndexByte(rem, '\n'); idx >= 0 {
				line = rem[:idx]
				rem = rem[idx+1:]
			} else {
				line = rem
				rem = ""
			}
			lineNo++
			trimmed := strings.TrimSpace(strings.TrimSuffix(line, "\r"))
			if trimmed != "" {
				if val, ok := strings.CutPrefix(trimmed, prefixAppData); ok {
					val = strings.TrimSpace(val)
					if val != "" {
						appDataVal = val
						appDataLine = lineNo
						tryRecordMatch()
					} else {
						appDataVal = ""
						appDataLine = -1
					}
				} else if val, ok := strings.CutPrefix(trimmed, prefixConvID); ok {
					val = strings.TrimSpace(val)
					if isCanonicalAntigravityUUID(val) {
						convIDVal = val
						convIDLine = lineNo
						tryRecordMatch()
					} else {
						convIDVal = ""
						convIDLine = -1
					}
				} else if val, ok := strings.CutPrefix(trimmed, prefixArtifact); ok {
					val = strings.TrimSpace(val)
					if val != "" {
						artifactVal = val
						artifactLine = lineNo
						tryRecordMatch()
					} else {
						artifactVal = ""
						artifactLine = -1
					}
				}
			}
			if rem == "" {
				break
			}
		}
	}
	return matchedUUID
}

// isCanonicalAntigravityUUID reports whether s is a 36-byte canonical UUID (8-4-4-4-12 hex).
func isCanonicalAntigravityUUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i := 0; i < 36; i++ {
		c := s[i]
		if i == 8 || i == 13 || i == 18 || i == 23 {
			if c != '-' {
				return false
			}
			continue
		}
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

// artifactPathMatchesBrainUUID reports whether artifactPath ends with
// "/brain/<convID>" or "\brain\<convID>" (allowing trailing path separators,
// case-insensitive on "brain" and UUID hex, requiring a path separator before "brain").
func artifactPathMatchesBrainUUID(artifactPath, convID string) bool {
	if !isCanonicalAntigravityUUID(convID) {
		return false
	}
	trimmed := strings.TrimRight(strings.TrimSpace(artifactPath), "/\\")
	// Need at least "<sep>brain<sep><36-byte-uuid>" -> 1 + 5 + 1 + 36 = 43 bytes.
	const minLen = 1 + 5 + 1 + 36
	if len(trimmed) < minLen {
		return false
	}
	uuidPart := trimmed[len(trimmed)-36:]
	if !strings.EqualFold(uuidPart, convID) {
		return false
	}
	sepAfterBrain := trimmed[len(trimmed)-37]
	if sepAfterBrain != '/' && sepAfterBrain != '\\' {
		return false
	}
	brainPart := trimmed[len(trimmed)-42 : len(trimmed)-37]
	if !strings.EqualFold(brainPart, "brain") {
		return false
	}
	sepBeforeBrain := trimmed[len(trimmed)-43]
	return sepBeforeBrain == '/' || sepBeforeBrain == '\\'
}
