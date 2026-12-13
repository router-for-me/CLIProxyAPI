package codemodepolicy_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/codemodepolicy"
)

const (
	profilePath = "/api/oauth/profile"
	policyPath  = "/api/claude_code/policy_limits"
	evalPath    = "/api/eval/sdk-zAZezfDKGoZuXXKe"
	profile     = `{"account":{"uuid":"account-a"},"organization":{"uuid":"org-a"}}`
	policy      = `{"restrictions":{"allow_remote": {"allowed":false}}, "compliance_taints":[], "defaults":{"allow_brief":true}}`
	allow       = `{"features":{"tengu_rustling_blossom":{"value":true,"source":"force","experiment":null,"experimentResult":null,"ruleId":"fixture"}}}`
	testToken   = "fixture-token-never-logged"
)

type transportFn func(*http.Request) (*http.Response, error)

func (f transportFn) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func credential(expiry time.Time) codemodepolicy.Credential {
	return codemodepolicy.Credential{AccessToken: testToken, Account: "account-a", Organization: "org-a", ExpiresAt: expiry}
}

func response(code int, body string) *http.Response {
	return &http.Response{StatusCode: code, Header: http.Header{
		"Content-Type": {"application/json; charset=utf-8"}, "Request-Id": {"test-request"},
	}, Body: io.NopCloser(strings.NewReader(body))}
}

func TestVerifyPinnedNativeContract(t *testing.T) {
	var partitions []string
	calls := 0
	verifier := codemodepolicy.NewVerifier(transportFn(func(req *http.Request) (*http.Response, error) {
		if req.URL.Scheme != "https" || req.URL.Host != "api.anthropic.com" || req.URL.RawQuery != "" ||
			req.Header.Get("Authorization") != "Bearer "+testToken || req.Header.Get("Anthropic-Beta") != "oauth-2025-04-20" {
			t.Fatal("request not made directly to the pinned Anthropic endpoint with the supplied credential")
		}
		if deadline, ok := req.Context().Deadline(); !ok || time.Until(deadline) > 8*time.Second {
			t.Fatal("unbounded request")
		}
		path := []string{profilePath, policyPath, evalPath}[calls%3]
		calls++
		if req.URL.Path != path {
			t.Fatalf("got path %s, want %s", req.URL.Path, path)
		}
		if path != evalPath {
			if req.Method != http.MethodGet || req.Header.Get("Cache-Control") != "no-cache" || req.Body != nil {
				t.Fatal("invalid authenticated GET")
			}
			if path == profilePath {
				return response(200, profile), nil
			}
			return response(200, policy), nil
		}
		if req.Method != http.MethodPost || req.Header.Get("Content-Type") != "application/json" {
			t.Fatal("invalid feature POST")
		}
		defer req.Body.Close()
		var payload map[string]json.RawMessage
		if err := json.NewDecoder(req.Body).Decode(&payload); err != nil {
			t.Fatal(err)
		}
		if len(payload) != 4 || string(payload["forcedVariations"]) != `{}` || string(payload["forcedFeatures"]) != `[]` || string(payload["url"]) != `""` {
			t.Fatal("eval request included caller overrides or omitted native fields")
		}
		var attributes map[string]string
		if err := json.Unmarshal(payload["attributes"], &attributes); err != nil {
			t.Fatal(err)
		}
		if len(attributes) != 7 || attributes["id"] != "account-a" || attributes["accountUUID"] != "account-a" ||
			attributes["organizationUUID"] != "org-a" || attributes["platform"] != "darwin" ||
			attributes["userType"] != "external" || attributes["appVersion"] != "2.1.326" {
			t.Fatal("eval used unexpected native attributes")
		}
		partition, ok := strings.CutPrefix(attributes["sdkCachePartition"], "served-to-bearer:")
		if nonce, err := uuid.Parse(partition); !ok || err != nil || nonce.Version() != 4 {
			t.Fatal("eval did not use a fresh UUID cache partition")
		}
		partitions = append(partitions, partition)
		r := response(200, allow)
		r.Header.Del("Request-Id") // The eval contract does not require this header.
		return r, nil
	}))

	exp := time.Now().Add(45 * time.Second)
	for _, credExpiry := range []time.Time{exp, time.Now().Add(time.Hour)} {
		start := time.Now()
		proof, err := verifier.Verify(context.Background(), credential(credExpiry))
		if err != nil {
			t.Fatal(err)
		}
		if string(proof.Policy) != `{"restrictions":{"allow_remote":{"allowed":false}},"compliance_taints":[],"monitoring_notice":null,"defaults":{"allow_brief":true}}` {
			t.Fatalf("wrong verified policy: %s", proof.Policy)
		}
		if credExpiry == exp && !proof.ExpiresAt.Equal(exp.Add(-30*time.Second)) {
			t.Fatal("did not cap proof by credential lifetime")
		}
		if credExpiry != exp && (proof.ExpiresAt.Before(start.Add(time.Minute)) || proof.ExpiresAt.After(time.Now().Add(time.Minute))) {
			t.Fatal("did not cap proof by live policy freshness")
		}
	}
	if len(partitions) != 2 || partitions[0] == partitions[1] {
		t.Fatal("eval reused a cache partition")
	}
}

func TestVerifyRefusesAndStopsAtFailedBoundary(t *testing.T) {
	for _, tc := range []struct{ name, path, body string }{
		{"account mismatch", profilePath, strings.Replace(profile, "account-a", "other", 1)},
		{"org mismatch", profilePath, strings.Replace(profile, "org-a", "other", 1)},
		{"wrong field case", profilePath, strings.Replace(profile, "uuid", "UUID", 1)},
		{"duplicate identity", profilePath, `{"account":{"uuid":"wrong","\u0075uid":"account-a"},"organization":{"uuid":"org-a"}}`},
		{"unknown policy field", policyPath, strings.Replace(policy, `"defaults":`, `"core_skills":[],"defaults":`, 1)},
		{"missing compliance verdict", policyPath, strings.Replace(policy, `"compliance_taints":[],`, "", 1)},
		{"null compliance verdict", policyPath, strings.Replace(policy, `[]`, `null`, 1)},
		{"compliance taint", policyPath, strings.Replace(policy, `[]`, `["hipaa"]`, 1)},
		{"monitoring notice", policyPath, strings.Replace(policy, `"defaults":`, `"monitoring_notice":{"text":"notice"},"defaults":`, 1)},
		{"non-boolean restriction", policyPath, strings.Replace(policy, `false`, `null`, 1)},
		{"non-boolean default", policyPath, strings.Replace(policy, `true`, `"true"`, 1)},
		{"prototype mutation key", policyPath, strings.Replace(policy, `allow_remote`, `__proto__`, 1)},
		{"unserved flag", evalPath, `{"features":{}}`},
		{"bare flag", evalPath, `{"features":{"tengu_rustling_blossom":true}}`},
		{"default only", evalPath, strings.Replace(allow, `"value"`, `"defaultValue"`, 1)},
		{"local override", evalPath, strings.Replace(allow, `"force"`, `"override"`, 1)},
		{"nonboolean feature", evalPath, strings.Replace(allow, `true`, `"true"`, 1)},
		{"null feature", evalPath, strings.Replace(allow, `true`, `null`, 1)},
		{"explicit denial", evalPath, strings.Replace(allow, `true`, `false,"defaultValue":true`, 1)},
		{"ambiguous feature", evalPath, strings.Replace(allow, `"value":true`, `"value":false,"value":true`, 1)},
		{"contradictory result", evalPath, strings.Replace(allow, `"value":true`, `"value":true,"off":true`, 1)},
		{"malformed default", evalPath, strings.Replace(allow, `"value":true`, `"value":true,"defaultValue":{}`, 1)},
		{"trailing JSON", evalPath, allow + ` {}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			failed := false
			verifier := codemodepolicy.NewVerifier(transportFn(func(req *http.Request) (*http.Response, error) {
				if failed {
					t.Fatal("verifier made another request after a failed boundary")
				}
				if req.URL.Path == tc.path {
					failed = true
					return response(200, tc.body), nil
				}
				return response(200, map[string]string{profilePath: profile, policyPath: policy, evalPath: allow}[req.URL.Path]), nil
			}))
			proof, err := verifier.Verify(context.Background(), credential(time.Now().Add(time.Hour)))
			if !failed || err == nil || proof.Policy != nil || !proof.ExpiresAt.IsZero() {
				t.Fatal("expected refusal and no proof")
			}
		})
	}
}

func TestVerifyFailsClosedWithoutLeaking(t *testing.T) {
	for _, tc := range []struct {
		name    string
		respond func() (*http.Response, error)
	}{
		{"redirect", func() (*http.Response, error) {
			r := response(302, testToken)
			r.Header.Set("Location", "https://untrusted.invalid/"+testToken)
			return r, nil
		}},
		{"transport error", func() (*http.Response, error) { return nil, errors.New(testToken) }},
		{"upstream error", func() (*http.Response, error) { return response(403, testToken), nil }},
		{"oversized profile", func() (*http.Response, error) { return response(200, profile+strings.Repeat(" ", 256<<10)), nil }},
		{"not JSON", func() (*http.Response, error) {
			r := response(200, profile)
			r.Header.Set("Content-Type", "text/html")
			return r, nil
		}},
		{"missing request ID", func() (*http.Response, error) {
			r := response(200, profile)
			r.Header.Del("Request-Id")
			return r, nil
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			verifier := codemodepolicy.NewVerifier(transportFn(func(*http.Request) (*http.Response, error) {
				calls++
				return tc.respond()
			}))
			proof, err := verifier.Verify(context.Background(), credential(time.Now().Add(time.Hour)))
			if calls != 1 || err == nil || strings.Contains(err.Error(), testToken) || proof.Policy != nil {
				t.Fatal("expected a safe refusal without redirecting or continuing")
			}
		})
	}
}

func TestVerifyRejectsImminentExpiryBeforeNetwork(t *testing.T) {
	verifier := codemodepolicy.NewVerifier(transportFn(func(*http.Request) (*http.Response, error) {
		t.Fatal("sent a request with an imminently expiring bearer")
		return nil, nil
	}))
	if _, err := verifier.Verify(context.Background(), credential(time.Now().Add(10*time.Second))); err == nil {
		t.Fatal("accepted an imminently expiring bearer")
	}
}
