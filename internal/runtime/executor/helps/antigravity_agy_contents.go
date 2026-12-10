package helps

import (
	"strconv"
	"strings"

	"github.com/MoeForge/moego/ojson"
)

const antigravityAGYUserRequestOpen = "<USER_REQUEST>\n"
const antigravityAGYUserRequestClose = "\n</USER_REQUEST>"

// ApplyAntigravityAGYContentsDoc wraps user text in <USER_REQUEST> and turns
// tool-result contents into separate model-role contents, matching the AGY
// custom-agent contents shape. No timestamp or settings-change metadata is
// added. The transform is idempotent.
func ApplyAntigravityAGYContentsDoc(doc *ojson.Doc) bool {
	if doc == nil {
		return false
	}
	contents := doc.Get("request.contents")
	if !contents.IsArray() {
		return false
	}
	out := ojson.NewDocString(`{"contents":[]}`)
	index := 0
	appendContent := func(raw []byte) {
		if errSet := out.SetRawBytes("contents."+strconv.Itoa(index), raw); errSet == nil {
			index++
		}
	}
	changed := false
	contents.ForEach(func(_, content ojson.Result) bool {
		if !content.IsObject() {
			appendContent([]byte(content.Raw))
			return true
		}
		role := strings.ToLower(strings.TrimSpace(content.Get("role").String()))
		parts := content.Get("parts")
		if !parts.IsArray() {
			appendContent([]byte(content.Raw))
			return true
		}
		if role != "user" {
			appendContent([]byte(content.Raw))
			return true
		}
		responseParts := make([]string, 0)
		otherParts := make([]string, 0)
		contentChanged := false
		parts.ForEach(func(_, part ojson.Result) bool {
			if part.Get("functionResponse").Exists() || part.Get("function_response").Exists() {
				responseParts = append(responseParts, part.Raw)
				return true
			}
			wrapped := antigravityAGYWrappedUserPartRaw(part)
			if wrapped != part.Raw {
				contentChanged = true
			}
			otherParts = append(otherParts, wrapped)
			return true
		})
		if len(responseParts) > 0 {
			contentChanged = true
			modelContent := ojson.NewDocString(`{"role":"model","parts":[]}`)
			for i, raw := range responseParts {
				if errSet := modelContent.SetRawBytes("parts."+strconv.Itoa(i), []byte(raw)); errSet != nil {
					return true
				}
			}
			appendContent(modelContent.Bytes())
			changed = true
		}
		if len(otherParts) > 0 {
			userContent := ojson.NewDocString(`{"role":"user","parts":[]}`)
			for i, raw := range otherParts {
				if errSet := userContent.SetRawBytes("parts."+strconv.Itoa(i), []byte(raw)); errSet != nil {
					return true
				}
			}
			appendContent(userContent.Bytes())
		}
		if contentChanged {
			changed = true
		}
		return true
	})
	if !changed {
		return false
	}
	return doc.SetRawBytes("request.contents", []byte(out.Get("contents").Raw)) == nil
}

func antigravityAGYWrappedUserPartRaw(part ojson.Result) string {
	text := part.Get("text")
	if text.Type != ojson.String {
		return part.Raw
	}
	value := text.String()
	if strings.HasPrefix(value, antigravityAGYUserRequestOpen) {
		return part.Raw
	}
	partDoc := ojson.NewDocString(part.Raw)
	_ = partDoc.Set("text", antigravityAGYUserRequestOpen+value+antigravityAGYUserRequestClose)
	return string(partDoc.Bytes())
}
