package config

import (
	"bytes"
	"testing"

	"github.com/MoeForge/moego/json"
)

func TestOpenAICompatibilityNativeResponses(t *testing.T) {
	cfg, errParse := ParseConfigBytes([]byte(`api-keys:
  openai-compatibility:
    - name: example
      base-url: https://example.com/v1
      keys:
        - api-key: test-key
      models:
        - name: native
          native-responses: true
          use-max-completion-tokens: true
        - name: chat
          native-responses: false
        - name: legacy
`))
	if errParse != nil {
		t.Fatal(errParse)
	}
	if len(cfg.OpenAICompatibility) != 1 || len(cfg.OpenAICompatibility[0].Models) != 3 {
		t.Fatal("expected a single provider with three models")
	}
	models := cfg.OpenAICompatibility[0].Models
	if !models[0].GetNativeResponses() || !models[0].UseMaxCompletionTokens || models[1].NativeResponses || models[2].NativeResponses {
		t.Fatalf("unexpected model flags: %+v", models)
	}

	raw, errMarshal := json.Marshal(models)
	if errMarshal != nil {
		t.Fatal(errMarshal)
	}
	if bytes.Count(raw, []byte(`"native-responses"`)) != 1 {
		t.Fatalf("expected native-responses only on the opted-in model: %s", raw)
	}
	var decoded []OpenAICompatibilityModel
	if errDecode := json.Unmarshal(raw, &decoded); errDecode != nil {
		t.Fatal(errDecode)
	}
	if len(decoded) != 3 || !decoded[0].NativeResponses || decoded[1].NativeResponses || decoded[2].NativeResponses {
		t.Fatalf("unexpected JSON round trip: %+v", decoded)
	}
}
