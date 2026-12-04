package helps

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

func TestCompressClaudeRequestGates(t *testing.T) {
	for _, name := range []string{"enabled", "disabled", "custom-url", "below-min", "already-encoded"} {
		t.Run(name, func(t *testing.T) {
			cfg := &config.Config{Claude: config.ClaudeConfig{UpstreamRequestCompression: true}}
			target, body := "https://api.anthropic.com/v1/messages?beta=true", []byte(`{"messages":"`+strings.Repeat("compressible input ", 400)+`"}`)
			switch name {
			case "disabled":
				cfg.Claude.UpstreamRequestCompression = false
			case "custom-url":
				target = "https://api.kimi.com/coding/v1/messages"
			case "below-min":
				body = body[:claudeGzipMinBytes-1]
			}
			req, errNewRequest := http.NewRequestWithContext(t.Context(), http.MethodPost, target, bytes.NewReader(body))
			if errNewRequest != nil {
				t.Fatal(errNewRequest)
			}
			if name == "already-encoded" {
				req.Header.Set("Content-Encoding", "identity")
			}
			compressed := CompressClaudeRequest(req, body, cfg)
			if name != "enabled" {
				if compressed != nil {
					t.Fatalf("gate %s must keep the plaintext request", name)
				}
				return
			}
			if compressed == nil || compressed.Header.Get("Content-Encoding") != "gzip" || req.Header.Get("Content-Encoding") != "" {
				t.Fatal("eligible request must get a gzip copy without touching the original")
			}
			wire, errRead := io.ReadAll(compressed.Body)
			if errRead != nil {
				t.Fatal(errRead)
			}
			reader, errReader := gzip.NewReader(bytes.NewReader(wire))
			if errReader != nil {
				t.Fatal(errReader)
			}
			plain, errRead := io.ReadAll(reader)
			if errRead != nil || compressed.ContentLength != int64(len(wire)) || !bytes.Equal(plain, body) {
				t.Fatal("gzip copy has a wrong length or does not round-trip")
			}
		})
	}
}
