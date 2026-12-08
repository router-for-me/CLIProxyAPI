package common

import "github.com/MoeForge/moego/ojson"

// SetInlineMediaWarning reports omitted inline media without turning a successful
// Chat Completions response or stream chunk into a terminal error frame.
func SetInlineMediaWarning(doc *ojson.Doc) {
	_ = doc.SetRaw("warnings", `[{"code":"unsupported_inline_media","message":"An upstream inline media part could not be represented."}]`)
}
