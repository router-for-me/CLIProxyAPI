package openai

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestIsCodexResponsesClientRequestRecognizesOrcaDesktop(t *testing.T) {
	gin.SetMode(gin.TestMode)

	tests := []struct {
		name    string
		headers map[string]string
		want    bool
	}{
		{
			name: "Orca desktop UA",
			headers: map[string]string{
				"User-Agent": "orca_desktop/0.177.3 (Mac OS 26.3.1; arm64) unknown (orca_desktop; 0.0.0)",
				"Originator": "orca_desktop",
			},
			want: true,
		},
		{
			name: "Orca desktop originator with custom UA",
			headers: map[string]string{
				"User-Agent": "custom-client/1.0",
				"Originator": "orca_desktop",
			},
			want: true,
		},
		{
			name: "Orca desktop originator prefix with custom UA",
			headers: map[string]string{
				"User-Agent": "custom-client/1.0",
				"Originator": "Orca_Desktop/0.177.3",
			},
			want: true,
		},
		{
			name: "unrelated client",
			headers: map[string]string{
				"User-Agent": "curl/8.7.1",
				"Originator": "curl",
			},
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
			for key, value := range tt.headers {
				c.Request.Header.Set(key, value)
			}
			if got := isCodexResponsesClientRequest(c); got != tt.want {
				t.Fatalf("isCodexResponsesClientRequest() = %v, want %v", got, tt.want)
			}
		})
	}
}
