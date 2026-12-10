package helps

import "github.com/MoeForge/moego/ojson"

// RestoreAntigravityAGYReplayPairDoc updates only the authenticated caller's
// already-matched call and result. Stage the two small parts, not the history.
// An unsigned sibling gets only its correlation ID, never a signature.
func RestoreAntigravityAGYReplayPairDoc(doc *ojson.Doc, callPath, resultPath, id, signature string) (changed bool, ok bool) {
	call, result := doc.Get(callPath), doc.Get(resultPath)
	if !call.Get("functionCall").IsObject() || !result.Get("functionResponse").IsObject() {
		return false, false
	}
	nextCall, nextResult := ojson.NewDocString(call.Raw), ojson.NewDocString(result.Raw)
	if nextCall.Set("functionCall.id", id) != nil || nextResult.Set("functionResponse.id", id) != nil ||
		(signature != "" && nextCall.Set("thoughtSignature", signature) != nil) {
		return false, false
	}
	nextCallRaw, nextResultRaw := nextCall.Bytes(), nextResult.Bytes()
	if string(nextCallRaw) == call.Raw && string(nextResultRaw) == result.Raw {
		return false, true
	}
	if doc.SetRawBytes(callPath, nextCallRaw) != nil {
		return false, false
	}
	if doc.SetRawBytes(resultPath, nextResultRaw) != nil {
		_ = doc.SetRaw(callPath, call.Raw)
		return false, false
	}
	return true, true
}
