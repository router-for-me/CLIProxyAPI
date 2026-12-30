package sound

import (
	"errors"
	"math"
	"net/http"
	"net/url"
	"strings"
	"unicode/utf8"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/MoeForge/moego/regexp"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/codexapps"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

const (
	generateTool = "sound.generate_audio"
	resultTool   = "sound.get_audio_result"
	maxWAVBytes  = 116_000_000
)

var (
	taskPattern    = regexp.MustCompile(`\b(?:ag|audiogen)_[a-f0-9]{32}\b`)
	storageHost    = regexp.MustCompile(`^sdmnt[a-z0-9]+\.oaiusercontent\.com$`)
	errBadResult   = errors.New("invalid Sound result")
	errBlocked     = errors.New("Sound blocked this request")
	errInvalidArgs = errors.New("invalid Sound tool arguments")
)

// Construct only the supported Sound fields. The client cannot supply a tool
// name, task ID, continuation, retry token or other MCP parameters.
func generationArgs(body []byte) (string, *ojson.Doc, error) {
	if !utf8.Valid(body) || !ojson.ValidBytes(body) {
		return "", nil, errInvalidArgs
	}
	input := ojson.ParseBytes(body)
	if !input.IsObject() {
		return "", nil, errInvalidArgs
	}
	seen := make(map[string]bool)
	valid := true
	input.ForEach(func(k, v ojson.Result) bool {
		key := k.String()
		switch key {
		case "model", "prompt", "seconds", "seed":
			valid = !seen[key]
			seen[key] = true
		default:
			valid = false
		}
		return valid
	})
	model := input.Get("model").String()
	if !valid || input.Get("model").Type != ojson.String || len(model) > 256 || (model != auth.CodexSoundModel && !strings.HasSuffix(model, "/"+auth.CodexSoundModel)) {
		return "", nil, errInvalidArgs
	}
	prompt, seconds := input.Get("prompt"), input.Get("seconds")
	if prompt.Type != ojson.String || seconds.Type != ojson.Number {
		return "", nil, errInvalidArgs
	}
	args := ojson.NewDocString(`{}`)
	if err := args.Set("caption.description", prompt.String()); err != nil {
		return "", nil, err
	}
	if err := args.Set("seconds", seconds.Float()); err != nil {
		return "", nil, err
	}
	if seed := input.Get("seed"); seed.Exists() {
		if seed.Type != ojson.Number {
			return "", nil, errInvalidArgs
		}
		if err := args.Set("seed", seed.Float()); err != nil {
			return "", nil, err
		}
	}
	if !validGeneration(args) {
		return "", nil, errInvalidArgs
	}
	return model, args, nil
}

func validGeneration(args *ojson.Doc) bool {
	prompt, seconds, seed := args.Get("caption.description"), args.Get("seconds"), args.Get("seed")
	if prompt.Type != ojson.String || strings.TrimSpace(prompt.String()) == "" || utf8.RuneCountInString(prompt.String()) > 4000 {
		return false
	}
	n := seconds.Float()
	if seconds.Type != ojson.Number || n < 0.1 || n > 180 || math.Trunc(n*10) != n*10 {
		return false
	}
	return !seed.Exists() || (seed.Type == ojson.Number && seed.Float() >= 0 && seed.Float() <= 9007199254740991 && math.Trunc(seed.Float()) == seed.Float())
}

type result struct {
	taskID string
	wavURL string
	size   int64
}

func validDownload(raw string) bool {
	if len(raw) > 16384 {
		return false
	}
	u, err := url.Parse(raw)
	return err == nil && u.Scheme == "https" && u.User == nil && u.Fragment == "" && u.Path != "" && storageHost.MatchString(strings.ToLower(u.Host))
}

// A completed call can include a private continuation file as well as a WAV.
// Ignore all other resources and never include upstream diagnostics in errors.
func parseResult(raw []byte, expectedTask string) (result, error) {
	var reply struct {
		IsError    bool `json:"isError"`
		Structured struct {
			TaskID    string `json:"task_id"`
			Status    string `json:"status"`
			ErrorCode string `json:"error_code"`
		} `json:"structuredContent"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
			Name string `json:"name"`
			Size int64  `json:"size"`
			Meta struct {
				URL string `json:"openai/downloadUrl"`
			} `json:"_meta"`
		} `json:"content"`
	}
	if err := json.Unmarshal(raw, &reply); err != nil {
		return result{}, errBadResult
	}
	var output result
	output.taskID = reply.Structured.TaskID
	if output.taskID != "" && taskPattern.FindString(output.taskID) != output.taskID {
		return result{}, errBadResult
	}
	var text strings.Builder
	for _, block := range reply.Content {
		switch block.Type {
		case "text":
			text.WriteString(block.Text)
			text.WriteByte('\n')
		case "resource_link":
			if !strings.HasSuffix(strings.ToLower(block.Name), ".wav") {
				continue
			}
			if output.wavURL != "" || !validDownload(block.Meta.URL) || block.Size < 44 || block.Size > maxWAVBytes {
				return result{}, errBadResult
			}
			output.wavURL, output.size = block.Meta.URL, block.Size
		}
	}
	state := strings.ToLower(reply.Structured.Status)
	if reply.IsError || reply.Structured.ErrorCode != "" || state == "failed" || state == "blocked" || state == "cancelled" || state == "canceled" || state == "error" {
		reason := strings.ToLower(reply.Structured.ErrorCode + " " + state + " " + text.String())
		switch {
		case strings.Contains(reason, "moderation_blocked"), strings.Contains(reason, "content_policy_violation"), state == "blocked":
			return result{}, errBlocked
		case strings.Contains(reason, "resource_exhausted"), strings.Contains(reason, "rate_limit"):
			return result{}, codexapps.StatusError(http.StatusTooManyRequests)
		case strings.Contains(reason, "not_found"):
			return result{}, codexapps.StatusError(http.StatusNotFound)
		default:
			return result{}, errBadResult
		}
	}
	// Some versions report the task only in the accompanying text. Reject
	// conflicting identifiers instead of binding a caller to an arbitrary task.
	for _, id := range taskPattern.FindAllString(text.String(), -1) {
		if output.taskID != "" && output.taskID != id {
			return result{}, errBadResult
		}
		output.taskID = strings.Clone(id)
	}
	if expectedTask != "" && output.taskID != "" && output.taskID != expectedTask {
		return result{}, errBadResult
	}
	if output.wavURL == "" {
		switch state {
		case "pending", "in_progress", "queued", "running", "processing":
			if output.taskID == "" {
				output.taskID = expectedTask
			}
		case "":
			// A text-only pending response must identify the task.
		default:
			return result{}, errBadResult
		}
		if output.taskID == "" {
			return result{}, errBadResult
		}
	}
	if expectedTask != "" {
		output.taskID = expectedTask
	}
	return output, nil
}
