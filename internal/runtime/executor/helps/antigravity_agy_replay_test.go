package helps

import (
	"testing"

	"github.com/MoeForge/moego/ojson"
)

func TestRestoreAntigravityAGYReplayPairDocReportsNoOp(t *testing.T) {
	doc := ojson.NewDocString(`{"request":{"contents":[{"role":"model","parts":[{"functionCall":{"id":"native","name":"note","args":{"priority":1}},"thoughtSignature":"sig"}]},{"role":"user","parts":[{"functionResponse":{"id":"native","name":"note","response":{"result":"ok"}}}]}]}}`)
	changed, ok := RestoreAntigravityAGYReplayPairDoc(doc, "request.contents.0.parts.0", "request.contents.1.parts.0", "native", "sig", "")
	if changed || !ok {
		t.Fatalf("no-op restore = changed %t ok %t, want false/true", changed, ok)
	}
	changed, ok = RestoreAntigravityAGYReplayPairDoc(doc, "request.contents.0.parts.0", "request.contents.1.parts.0", "other", "sig", "")
	if !changed || !ok {
		t.Fatalf("real restore = changed %t ok %t, want true/true", changed, ok)
	}
	changed, ok = RestoreAntigravityAGYReplayPairDoc(doc, "request.contents.0.parts.0", "missing", "other", "sig", "")
	if changed || ok {
		t.Fatalf("missing result = changed %t ok %t, want false/false", changed, ok)
	}
}

// An empty argument value leaves the caller's arguments untouched; a given
// value replaces them. Whether they need replacing is the caller's decision.
func TestRestoreAntigravityAGYReplayPairDocRestoresWrapperArguments(t *testing.T) {
	for _, tc := range []struct{ name, before, restore, want string }{
		{name: "no restore value", before: `{}`, restore: ``, want: `{}`},
		{name: "given value replaces", before: `{}`, restore: `{"reason":"call the tool"}`, want: `{"reason":"call the tool"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc := ojson.NewDocString(`{"request":{"contents":[{"role":"model","parts":[{"functionCall":{"id":"c1","name":"read","args":` + tc.before + `}}]},{"role":"user","parts":[{"functionResponse":{"id":"c1","name":"read","response":{"ok":true}}}]}]}}`)
			_, ok := RestoreAntigravityAGYReplayPairDoc(doc, "request.contents.0.parts.0", "request.contents.1.parts.0", "native-1", "sig", tc.restore)
			if !ok {
				t.Fatal("restore reported a failure")
			}
			if got := doc.Get("request.contents.0.parts.0.functionCall.args").Raw; got != tc.want {
				t.Fatalf("arguments = %s, want %s", got, tc.want)
			}
		})
	}
}
