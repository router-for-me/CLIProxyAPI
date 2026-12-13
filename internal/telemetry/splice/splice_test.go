package splice

import (
	"bytes"
	"strings"
	"testing"

	"github.com/MoeForge/moego/base64"
)

func TestDocumentRoundTripEncodings(t *testing.T) {
	data := bytes.Repeat([]byte{0xfb, 0xef, 0xff, 0x00}, 60)
	encs := []struct {
		name string
		enc  *base64.Encoding
		kind Encoding
	}{
		{"std", base64.StdEncoding, EncodingStd},
		{"std_raw", base64.RawStdEncoding, EncodingStdRaw},
		{"url", base64.URLEncoding, EncodingURL},
		{"url_raw", base64.RawURLEncoding, EncodingURLRaw},
	}
	for _, tc := range encs {
		t.Run(tc.name, func(t *testing.T) {
			candidate := data
			if tc.kind == EncodingStdRaw || tc.kind == EncodingURLRaw {
				candidate = append([]byte(nil), data[:239]...)
			}
			text := tc.enc.EncodeToString(candidate)
			raw := []byte(`{"value":"` + text + `"}`)
			got := EncodeDocument(raw)
			if len(got.Blobs) != 1 || got.Blobs[0].Encoding != tc.kind {
				t.Fatalf("blobs=%+v", got.Blobs)
			}
			decoded, err := Decode(got.Body, got.IDs, got.Offsets, Resolver{Blob: func(id string) ([]byte, error) { return Text(got.Blobs[0].Encoding, got.Blobs[0].Data), nil }})
			if err != nil || !bytes.Equal(decoded, raw) {
				t.Fatalf("round trip: %v", err)
			}
		})
	}
}

func TestBoundariesAndDataURL(t *testing.T) {
	for _, tc := range []struct {
		n   int
		enc *base64.Encoding
	}{{191, base64.RawStdEncoding}, {192, base64.StdEncoding}} {
		text := tc.enc.EncodeToString(bytes.Repeat([]byte{'x'}, tc.n))
		raw := []byte(`{"value":"` + text + `"}`)
		got := EncodeDocument(raw)
		if tc.n == 191 && len(got.Blobs) != 0 || tc.n == 192 && len(got.Blobs) != 1 {
			t.Fatalf("length %d: text=%d blobs=%d", tc.n, len(text), len(got.Blobs))
		}
	}
	text := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{'z'}, 192))
	raw := []byte(`{"value":"data:image/png;base64,` + text + `"}`)
	got := EncodeDocument(raw)
	if len(got.Blobs) != 1 || !bytes.Contains(got.Body, []byte("data:image/png;base64,")) {
		t.Fatalf("data URL was not spliced")
	}
}

func TestRejectsNonCanonicalAndUserPlaceholders(t *testing.T) {
	canonical := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{'a'}, 193))
	last := len(canonical) - 3
	mutated := []byte(canonical)
	mutated[last] = 'B'
	if got := EncodeDocument([]byte(`{"value":"` + string(mutated) + `"}`)); len(got.Blobs) != 0 {
		t.Fatal("non-canonical base64 was extracted")
	}
	text := strings.Repeat("plain text ", 30) + BlobPrefix + strings.Repeat("a", 32) + ` and ` + ToolsPrefix + strings.Repeat("b", 32) + ToolsSuffix
	jsonText := strings.ReplaceAll(text, `"`, `\"`)
	if got := EncodeDocument([]byte(`{"message":"` + jsonText + `"}`)); len(got.IDs) != 0 {
		t.Fatal("literal placeholders in user text were extracted")
	}
}

func TestResponseSSEAndValidation(t *testing.T) {
	item := bytes.Repeat([]byte{'q'}, 192)
	text := base64.StdEncoding.EncodeToString(item)
	tools := []byte(`["` + text + `"]`)
	data := []byte(`data: {"response":{"tools":` + string(tools) + `,"encrypted_content":"` + text + `","signature":"` + text + `"}}data: {"response":{"tools":` + string(tools) + `}}data: {"response":{"tools":` + string(tools) + `}}`)
	got := EncodeResponse(data)
	if len(got.Tools) != 1 || len(got.IDs) != 5 {
		t.Fatalf("tools=%d refs=%d", len(got.Tools), len(got.IDs))
	}
	resolver := Resolver{Blob: func(id string) ([]byte, error) { return Text(got.Blobs[0].Encoding, got.Blobs[0].Data), nil }, Tools: func(id string) ([]byte, error) { return got.Tools[0].Raw, nil }}
	if decoded, err := Decode(got.Body, got.IDs, got.Offsets, resolver); err != nil || !bytes.Equal(decoded, data) {
		t.Fatalf("decode: %v", err)
	}
	bad := append([]byte(nil), got.Body...)
	bad[got.Offsets[0]] = 'x'
	if _, err := Decode(bad, got.IDs, got.Offsets, resolver); err == nil {
		t.Fatal("tampered placeholder accepted")
	}
}

func TestDerive(t *testing.T) {
	client := bytes.Repeat([]byte("client\n"), 900)
	attempt := append([]byte(nil), client...)
	attempt = append(attempt, []byte("tail")...)
	d, ok := Derive(attempt, client)
	if !ok {
		t.Fatal("identical request did not derive")
	}
	got, err := d.Apply(client)
	if err != nil || !bytes.Equal(got, attempt) {
		t.Fatalf("apply: %v", err)
	}
	if _, err := (Derived{Base: BaseRequest, Prefix: 99, Suffix: 99}).Apply([]byte("short")); err == nil {
		t.Fatal("out of bounds apply accepted")
	}
}

func FuzzEncodeDocument(f *testing.F) {
	f.Add([]byte(`{"x":"hello"}`))
	f.Fuzz(func(t *testing.T, b []byte) {
		got := EncodeDocument(b)
		if _, err := Decode(got.Body, got.IDs, got.Offsets, Resolver{Blob: func(id string) ([]byte, error) {
			for _, x := range got.Blobs {
				if x.ID == id {
					return Text(x.Encoding, x.Data), nil
				}
			}
			return nil, nil
		}, Tools: func(id string) ([]byte, error) {
			for _, x := range got.Tools {
				if x.ID == id {
					return x.Raw, nil
				}
			}
			return nil, nil
		}}); err != nil {
			t.Fatal(err)
		}
	})
}

func FuzzEncodeResponse(f *testing.F) {
	f.Add([]byte(`data: {"x":1}`))
	f.Fuzz(func(t *testing.T, b []byte) { _ = EncodeResponse(b) })
}

func FuzzDerive(f *testing.F) {
	f.Add([]byte("attempt"), []byte("client"))
	f.Fuzz(func(t *testing.T, attempt, client []byte) {
		d, ok := Derive(attempt, client)
		if ok {
			got, err := d.Apply(client)
			if err != nil || !bytes.Equal(got, attempt) {
				t.Fatalf("derived mismatch: %v", err)
			}
		}
	})
}
