package modelconfig

import (
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

func TestComputeOpenAICompatModelsHashIncludesUnlistedFlag(t *testing.T) {
	listed := ComputeOpenAICompatModelsHash([]config.OpenAICompatibilityModel{{Name: "BAAI/bge-m3", Alias: "bge-m3-free"}})
	unlisted := ComputeOpenAICompatModelsHash([]config.OpenAICompatibilityModel{{Name: "BAAI/bge-m3", Alias: "bge-m3-free", Unlisted: true}})
	if listed == "" || unlisted == "" {
		t.Fatal("hashes should not be empty")
	}
	if listed == unlisted {
		t.Fatal("hash should change when unlisted flag flips")
	}
}

func TestComputeOpenAICompatModelsHashUnlistedIdenticalConfigsEqual(t *testing.T) {
	build := func() []config.OpenAICompatibilityModel {
		return []config.OpenAICompatibilityModel{{Name: "m", Alias: "a", Unlisted: true}, {Name: "n", Alias: "b"}}
	}
	if ComputeOpenAICompatModelsHash(build()) != ComputeOpenAICompatModelsHash(build()) {
		t.Fatal("identical configs should hash equal")
	}
}

func TestComputeOpenAICompatModelsHashUnlistedIndependentOfImage(t *testing.T) {
	imageOnly := ComputeOpenAICompatModelsHash([]config.OpenAICompatibilityModel{{Name: "m", Alias: "a", Image: true}})
	unlistedOnly := ComputeOpenAICompatModelsHash([]config.OpenAICompatibilityModel{{Name: "m", Alias: "a", Unlisted: true}})
	both := ComputeOpenAICompatModelsHash([]config.OpenAICompatibilityModel{{Name: "m", Alias: "a", Image: true, Unlisted: true}})
	if imageOnly == unlistedOnly || imageOnly == both || unlistedOnly == both {
		t.Fatal("image and unlisted must contribute independently to the hash")
	}
}
