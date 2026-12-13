package helps

import (
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

func TestApplyGeminiRequestImageConfigNanoBanana3(t *testing.T) {
	detail := usage.Detail{ImageCount: usage.Int64Ptr(1)}
	ApplyGeminiRequestImageConfig(&detail, []byte(`{
		"generationConfig": {
			"imageConfig": {
				"imageSize": "8K",
				"background": "TRANSPARENT",
				"imageOutputOptions": {
					"mimeType": "image/png"
				}
			}
		}
	}`))

	if detail.RequestedImageDetails == nil {
		t.Fatal("RequestedImageDetails = nil")
	}
	if detail.RequestedImageDetails.ImageSize != "8K" {
		t.Fatalf("ImageSize = %q, want 8K", detail.RequestedImageDetails.ImageSize)
	}
	if detail.RequestedImageDetails.Background != "TRANSPARENT" {
		t.Fatalf("Background = %q, want TRANSPARENT", detail.RequestedImageDetails.Background)
	}
	if detail.RequestedImageDetails.MimeType != "image/png" {
		t.Fatalf("MimeType = %q, want image/png", detail.RequestedImageDetails.MimeType)
	}
}
