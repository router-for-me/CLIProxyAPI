package helps

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// CodexResponseHeaders removes private challenge metadata before diagnostics
// or stream consumers see the headers, even when an SSE failure arrives later.
func CodexResponseHeaders(headers http.Header) http.Header {
	out := headers.Clone()
	for key := range out {
		name := strings.ToLower(strings.ReplaceAll(key, "_", "-"))
		switch {
		case name == "link", name == "refresh", name == "location", name == "content-location", name == "www-authenticate", name == "proxy-authenticate",
			strings.Contains(name, "account-id"), strings.Contains(name, "challenge"),
			strings.Contains(name, "login-url"), strings.Contains(name, "signin-url"), strings.Contains(name, "sign-in-url"), strings.Contains(name, "auth-url"):
			delete(out, key)
		}
	}
	return out
}

type codexProgramSource uint8

const (
	noCodexProgram codexProgramSource = iota
	clientCodexProgram
	automaticDaybreakBlue
)

// FinalizeCodexPayloadDoc distinguishes automatic defaults from client choices
// for the single payload rule pass, including after Chat Completions translation.
// It reports whether the final selection still depends on the account switch.
func FinalizeCodexPayloadDoc(ctx context.Context, doc *ojson.Doc, original []byte, auth *coreauth.Auth, useSIWC bool) bool {
	source := applyCodexDaybreakBlue(doc, original, auth, useSIWC)
	finalizePayloadDoc(ctx, doc, &source)
	return source == automaticDaybreakBlue && doc.Get("access_programs.cyber").String() == "daybreak_blue"
}

func applyCodexDaybreakBlue(doc *ojson.Doc, original []byte, auth *coreauth.Auth, useSIWC bool) codexProgramSource {
	if doc == nil || useSIWC || !auth.CodexOAuthCatalogEnabled() {
		return noCodexProgram
	}
	programs := doc.Get("access_programs")
	if programs.Exists() && (!programs.IsObject() || programs.Get("cyber").Exists()) {
		return clientCodexProgram
	}
	// Some input formats (such as Chat Completions) rebuild the document
	// using known fields only. A client's explicit selection still wins.
	if selected := ojson.GetBytesNoCopy(original, "access_programs.cyber"); selected.Exists() {
		_ = doc.SetRawBytes("access_programs.cyber", []byte(selected.Raw))
		return clientCodexProgram
	}
	if auth.DaybreakBlueForModel(doc.Get("model").String(), time.Now()) && doc.Set("access_programs.cyber", "daybreak_blue") == nil {
		return automaticDaybreakBlue
	}
	return noCodexProgram
}

// Only unconditional overrides have a known destination before the rule pass.
// Leave payload-dependent decisions to the rules and final catalog validation.
func retractIneligibleDaybreakBlue(doc *ojson.Doc, auth *coreauth.Auth, rules config.PayloadConfig, protocol, fromProtocol string, headers http.Header, candidates []string) bool {
	model := doc.Get("model").String()
	for raw, overrides := range [][]config.PayloadRule{rules.Override, rules.OverrideRaw} {
		for _, rule := range overrides {
			value, ok := rule.Params["model"]
			if !ok {
				continue
			}
			for _, selector := range rule.Models {
				if len(selector.Match)+len(selector.NotMatch)+len(selector.Exist)+len(selector.NotExist) != 0 ||
					!payloadModelRuleListMatchesStatic([]config.PayloadModelRule{selector}, protocol, fromProtocol, headers, candidates) {
					continue
				}
				if raw == 1 {
					if data, valid := payloadRawValue(value); valid {
						model = ojson.ParseBytes(data).String()
					}
				} else {
					model, _ = value.(string)
				}
				break
			}
		}
	}
	if auth.DaybreakBlueForModel(model, time.Now()) {
		return false
	}
	_ = doc.Delete("access_programs.cyber")
	if len(doc.Get("access_programs").Map()) == 0 {
		_ = doc.Delete("access_programs")
	}
	return true
}

// NewCodexResponseScanner keeps a bare JSON rejection together when a
// streaming endpoint sends it in place of SSE. Direct image streams retain
// the wire bytes for forwarding, including original line endings.
func NewCodexResponseScanner(ctx context.Context, r io.Reader, limit int, wire *bytes.Buffer) *CodexSSEScanner {
	s := NewCodexSSEScanner(ctx, r, limit)
	s.lines.Split(func(data []byte, eof bool) (int, []byte, error) {
		n, line, err := bufio.ScanLines(data, eof)
		if bytes.HasPrefix(bytes.TrimSpace(line), []byte("{")) && !codexSSEClosed(line) {
			if !eof && !codexSSEClosed(data) {
				return 0, nil, nil
			}
			n, line = len(data), data
		}
		if wire != nil && n > 0 {
			if wire.Len()+n > limit {
				return 0, nil, bufio.ErrTooLong
			}
			wire.Write(data[:n])
		}
		return n, line, err
	})
	return s
}
