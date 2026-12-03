package helps

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestAntigravityGzipTransport(t *testing.T) {
	data := bytes.Repeat([]byte("abcd"), 1024)
	for _, tc := range []struct {
		path  string
		min   int
		data  []byte
		enc   string
		retry bool
	}{
		{":generateContent", 0, data, "gzip", true}, {":streamGenerateContent", len(data), data, "gzip", false}, {":countTokens", 0, data, "", false}, {":generateContent", 0, []byte("{}"), "", false}, {":generateContent", len(data) + 1, data, "", false}, {":generateContent", -1, data, "", false},
	} {
		t.Run(tc.path, func(t *testing.T) {
			var encodings []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				enc := r.Header.Get("Content-Encoding")
				encodings = append(encodings, enc)
				var body io.Reader = r.Body
				if enc == "gzip" {
					gz, err := gzip.NewReader(r.Body)
					if err != nil {
						t.Error(err)
						return
					}
					body = gz
				}
				got, err := io.ReadAll(body)
				if err != nil || !bytes.Equal(got, tc.data) {
					t.Errorf("wrong body: %v", err)
				}
				if tc.retry && len(encodings) == 1 {
					w.WriteHeader(415)
				}
			}))
			defer srv.Close()
			client := srv.Client()
			client.Transport = AntigravityGzipTransport{Base: client.Transport, MinBytes: tc.min}
			res, err := client.Post(srv.URL+"/v1internal"+tc.path, "application/json", bytes.NewReader(tc.data))
			if err != nil {
				t.Fatal(err)
			}
			if errClose := res.Body.Close(); errClose != nil {
				t.Fatal(errClose)
			}
			if res.StatusCode != 200 || len(encodings) == 0 || encodings[0] != tc.enc || (tc.retry && (len(encodings) != 2 || encodings[1] != "")) || (!tc.retry && len(encodings) != 1) {
				t.Fatalf("unexpected requests %v, status %d", encodings, res.StatusCode)
			}
		})
	}
}
