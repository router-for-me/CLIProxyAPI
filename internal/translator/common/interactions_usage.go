package common

import "github.com/MoeForge/moego/ojson"

func firstInteractionsUsageInt(usage ojson.Result, paths ...string) (int64, bool) {
	for _, path := range paths {
		if value := usage.Get(path); value.Exists() {
			return value.Int(), true
		}
	}
	return 0, false
}

// InteractionsOutputTokens resolves the inclusive output token count (visible output +
// thought/reasoning tokens) from an Interactions usage object.
// Native Google Interactions reports total_output_tokens separately from
// total_thought_tokens, whereas bridged OpenAI/Claude payloads may already include
// reasoning tokens in output_tokens / total_output_tokens.
func InteractionsOutputTokens(usage ojson.Result) (int64, bool) {
	if !usage.Exists() {
		return 0, false
	}
	outputTokens, hasOutput := firstInteractionsUsageInt(usage, "output_tokens", "total_output_tokens")
	thoughtTokens, hasThought := firstInteractionsUsageInt(usage, "reasoning_tokens", "total_thought_tokens")
	if !hasThought || thoughtTokens <= 0 {
		return outputTokens, hasOutput
	}
	if !hasOutput {
		return thoughtTokens, true
	}
	addThought := false
	if totalTokens, hasTotal := firstInteractionsUsageInt(usage, "total_tokens"); hasTotal && totalTokens > 0 {
		// Separate reasoning leaves a gap between (input + output) and total_tokens;
		// inclusive output already satisfies input + output == total_tokens.
		rawInput, hasRawInput := firstInteractionsUsageInt(usage, "total_input_tokens", "input_tokens", "prompt_tokens")
		inNode := usage.Get("input_tokens")
		toolUseTokens, _ := firstInteractionsUsageInt(usage, "total_tool_use_tokens", "tool_use_tokens")
		inclusive := (hasRawInput && (rawInput+outputTokens == totalTokens || rawInput+toolUseTokens+outputTokens == totalTokens)) ||
			(inNode.Exists() && (inNode.Int()+outputTokens == totalTokens || inNode.Int()+toolUseTokens+outputTokens == totalTokens))
		addThought = !inclusive
	} else {
		// Without total_tokens, native Interactions total_output_tokens excludes
		// total_thought_tokens, whereas OpenAI/Claude-style output_tokens already includes reasoning_tokens.
		addThought = !usage.Get("output_tokens").Exists()
	}
	if addThought {
		outputTokens += thoughtTokens
	}
	return outputTokens, true
}

func InteractionsUsage(root ojson.Result) ojson.Result {
	for _, path := range []string{
		"interaction.usage",
		"usage",
		"metadata.total_usage",
		"metadata.usage",
		"interaction.metadata.total_usage",
		"interaction.metadata.usage",
	} {
		if value := root.Get(path); value.Exists() {
			return value
		}
	}
	return ojson.Result{}
}
