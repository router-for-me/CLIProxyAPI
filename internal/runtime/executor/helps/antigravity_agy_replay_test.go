package helps

import (
	"testing"

	"github.com/MoeForge/moego/ojson"
)

func TestRestoreAntigravityAGYReplayPairDocReportsNoOp(t *testing.T) {
	doc := ojson.NewDocString(`{"request":{"contents":[{"role":"model","parts":[{"functionCall":{"id":"native","name":"note","args":{"priority":1}},"thoughtSignature":"sig"}]},{"role":"user","parts":[{"functionResponse":{"id":"native","name":"note","response":{"result":"ok"}}}]}]}}`)
	changed, ok := RestoreAntigravityAGYReplayPairDoc(doc, "request.contents.0.parts.0", "request.contents.1.parts.0", "native", "sig")
	if changed || !ok {
		t.Fatalf("no-op restore = changed %t ok %t, want false/true", changed, ok)
	}
	changed, ok = RestoreAntigravityAGYReplayPairDoc(doc, "request.contents.0.parts.0", "request.contents.1.parts.0", "other", "sig")
	if !changed || !ok {
		t.Fatalf("real restore = changed %t ok %t, want true/true", changed, ok)
	}
	changed, ok = RestoreAntigravityAGYReplayPairDoc(doc, "request.contents.0.parts.0", "missing", "other", "sig")
	if changed || ok {
		t.Fatalf("missing result = changed %t ok %t, want false/false", changed, ok)
	}
}
