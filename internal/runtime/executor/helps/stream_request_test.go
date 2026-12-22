package helps

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestStreamRequestClientReplaysRedirect(t *testing.T) {
	const payload = "original upload"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil || string(body) != payload || r.Method != http.MethodPost {
			t.Errorf("redirect upload %s %q: %v", r.Method, body, err)
		}
		if r.URL.Path == "/" {
			http.Redirect(w, r, "/stream", http.StatusTemporaryRedirect)
		}
	}))
	defer server.Close()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL, strings.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	resp, errDo := (StreamRequestClient{server.Client()}).Do(req)
	if errDo != nil {
		t.Fatal(errDo)
	}
	if errClose := resp.Body.Close(); errClose != nil {
		t.Fatal(errClose)
	}
	if resp.Request.URL.Path != "/stream" {
		t.Fatal("redirect not followed")
	}
}

func TestStreamRequestClientUploadEOF(t *testing.T) {
	for _, method := range []string{"Read", "WriteTo"} {
		t.Run(method, func(t *testing.T) {
			b := newStreamUpload(io.NopCloser(strings.NewReader("upload")))
			var buf strings.Builder
			var err error
			if method == "Read" {
				_, err = io.Copy(&buf, struct{ io.Reader }{b})
			} else {
				_, err = b.WriteTo(&buf)
			}
			if err != nil || buf.String() != "upload" || b.body.Load() != &exhaustedUpload {
				t.Fatalf("upload not consumed: %q, err=%v", buf.String(), err)
			}
			if n, errRead := b.Read(make([]byte, 1)); n != 0 || errRead != io.EOF {
				t.Fatalf("repeat read = %d, %v", n, errRead)
			}
			if errClose := b.Close(); errClose != nil {
				t.Fatal(errClose)
			}
		})
	}
}

func TestStreamRequestClientDoesNotTruncateEarlyResponseUpload(t *testing.T) {
	const payload = "still uploading"
	client := StreamRequestClient{&http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody, Request: req}, nil
	})}}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://example.invalid", strings.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	resp, errDo := client.Do(req)
	if errDo != nil {
		t.Fatal(errDo)
	}
	if errClose := resp.Body.Close(); errClose != nil {
		t.Fatal(errClose)
	}
	data, errRead := io.ReadAll(req.Body)
	if errClose := req.Body.Close(); errClose != nil {
		t.Fatal(errClose)
	}
	if string(data) != payload || errRead != nil {
		t.Fatalf("remaining upload %q: %v", data, errRead)
	}
}
