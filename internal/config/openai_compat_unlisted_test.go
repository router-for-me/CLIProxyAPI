package config

import (
	"testing"

	"github.com/MoeForge/moego/json"
	"gopkg.in/yaml.v3"
)

const unlistedCompatYAML = `openai-compatibility:
  - name: siliconflow
    base-url: https://example.invalid/v1
    models:
      - name: "BAAI/bge-m3"
        alias: "bge-m3-free"
        unlisted: true
      - name: "plain-upstream"
        alias: "plain"
      - name: "img-upstream"
        alias: "img-unlisted"
        image: true
        unlisted: true
      - name: "img-listed-upstream"
        alias: "img-listed"
        image: true
`

// The strict v8 layout nests compat providers under api-keys.openai-compatibility.
const unlistedCompatV8YAML = `config-version: 8
api-keys:
  openai-compatibility:
    - name: siliconflow
      base-url: https://example.invalid/v1
      models:
        - name: "BAAI/bge-m3"
          alias: "bge-m3-free"
          unlisted: true
        - name: "plain-upstream"
          alias: "plain"
        - name: "img-upstream"
          alias: "img-unlisted"
          image: true
          unlisted: true
        - name: "img-listed-upstream"
          alias: "img-listed"
          image: true
      keys:
        - api-key: sk-test
`

func TestValidateV8ConfigAcceptsUnlistedAndParses(t *testing.T) {
	if errValidate := ValidateV8Config([]byte(unlistedCompatV8YAML)); errValidate != nil {
		t.Fatalf("ValidateV8Config rejected unlisted: %v", errValidate)
	}
	cfg, errParse := ParseConfigBytes([]byte(unlistedCompatV8YAML))
	if errParse != nil {
		t.Fatalf("parse: %v", errParse)
	}
	models := cfg.OpenAICompatibility[0].Models
	if len(models) != 4 || !models[0].Unlisted || models[1].Unlisted || !models[2].Unlisted || models[3].Unlisted {
		t.Fatalf("v8 layout did not preserve unlisted flags: %+v", models)
	}
}

func TestOpenAICompatibilityModelUnlistedParses(t *testing.T) {
	cfg, errParse := ParseConfigBytes([]byte(unlistedCompatYAML))
	if errParse != nil {
		t.Fatalf("parse: %v", errParse)
	}
	models := cfg.OpenAICompatibility[0].Models
	if len(models) != 4 {
		t.Fatalf("model count = %d, want 4", len(models))
	}
	if !models[0].Unlisted {
		t.Fatal("unlisted: true did not parse")
	}
	if models[1].Unlisted {
		t.Fatal("absent unlisted should default to false")
	}
}

func TestOpenAICompatibilityModelUnlistedIndependentOfImage(t *testing.T) {
	cfg, errParse := ParseConfigBytes([]byte(unlistedCompatYAML))
	if errParse != nil {
		t.Fatalf("parse: %v", errParse)
	}
	models := cfg.OpenAICompatibility[0].Models
	if models[0].Image || !models[0].Unlisted {
		t.Fatalf("unlisted-only model: image=%t unlisted=%t, want false/true", models[0].Image, models[0].Unlisted)
	}
	if !models[2].Image || !models[2].Unlisted {
		t.Fatalf("image+unlisted model: image=%t unlisted=%t, want true/true", models[2].Image, models[2].Unlisted)
	}
	if !models[3].Image || models[3].Unlisted {
		t.Fatalf("image-only model: image=%t unlisted=%t, want true/false", models[3].Image, models[3].Unlisted)
	}
}

func TestOpenAICompatibilityModelUnlistedRoundTrip(t *testing.T) {
	cfg, errParse := ParseConfigBytes([]byte(unlistedCompatYAML))
	if errParse != nil {
		t.Fatalf("parse: %v", errParse)
	}
	out, errMarshal := yaml.Marshal(cfg.OpenAICompatibility)
	if errMarshal != nil {
		t.Fatalf("marshal yaml: %v", errMarshal)
	}
	var back []OpenAICompatibility
	if errUnmarshal := yaml.Unmarshal(out, &back); errUnmarshal != nil {
		t.Fatalf("unmarshal yaml: %v", errUnmarshal)
	}
	if !back[0].Models[0].Unlisted || back[0].Models[1].Unlisted {
		t.Fatalf("yaml round-trip lost unlisted: %+v", back[0].Models)
	}

	raw, errJSON := json.Marshal(cfg.OpenAICompatibility)
	if errJSON != nil {
		t.Fatalf("marshal json: %v", errJSON)
	}
	var backJSON []OpenAICompatibility
	if errUnmarshal := json.Unmarshal(raw, &backJSON); errUnmarshal != nil {
		t.Fatalf("unmarshal json: %v", errUnmarshal)
	}
	if !backJSON[0].Models[0].Unlisted || backJSON[0].Models[1].Unlisted {
		t.Fatalf("json round-trip lost unlisted: %+v", backJSON[0].Models)
	}
}
