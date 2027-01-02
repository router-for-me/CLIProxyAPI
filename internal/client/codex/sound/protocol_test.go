package sound

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestGenerationArguments(t *testing.T) {
	for _, seconds := range []string{"0.1", "1.2", "180"} {
		body := []byte(`{"model":"team/codex-sound","prompt":"静かな雨","seconds":` + seconds + `,"seed":0}`)
		model, args, err := generationArgs(body)
		if err != nil || model != "team/codex-sound" || args.Get("caption.description").String() != "静かな雨" || args.Get("seed").Raw != "0" {
			t.Fatalf("invalid translation for %s: %v", seconds, err)
		}
	}
	for _, input := range []string{
		`{}`, `null`, `{"model":"codex-sound","seconds":1}`,
		`{"model":"codex-sound","prompt":" ","seconds":1}`,
		`{"model":"codex-sound","prompt":"rain","seconds":"1"}`,
		`{"model":"codex-sound","prompt":"rain","seconds":0.19}`,
		`{"model":"codex-sound","prompt":"rain","seconds":180.1}`,
		`{"model":"codex-sound","prompt":"rain","seconds":1,"seed":-1}`,
		`{"model":"codex-sound","prompt":"rain","seconds":1,"seed":0.5}`,
		`{"model":"codex-sound","prompt":"rain","seconds":1,"seed":9007199254740992}`,
		`{"model":"codex-sound","prompt":"rain","seconds":1,"task_id":"external"}`,
		`{"model":"codex-sound","prompt":"rain","seconds":1,"model":"other"}`,
		`{"model":"codex-sound","prompt":"rain","seconds":1}{}`,
		`{"model":"codex-sound","prompt":"` + strings.Repeat("x", 4001) + `","seconds":1}`,
	} {
		if _, _, err := generationArgs([]byte(input)); err == nil {
			t.Errorf("accepted %.100s", input)
		}
	}
}

func TestSoundResults(t *testing.T) {
	const task = "audiogen_0123456789abcdef0123456789abcdef"
	for _, test := range []struct {
		name, raw, expected string
		ok                  bool
	}{
		{"structured pending", `{"structuredContent":{"task_id":"` + task + `","status":"pending"}}`, "", true},
		{"text pending", `{"content":[{"type":"text","text":"Generating ` + task + `."}]}`, "", true},
		{"lookup pending", `{"structuredContent":{"status":"in_progress"}}`, task, true},
		{"unknown task", `{"structuredContent":{"status":"pending"}}`, "", false},
		{"missing WAV", `{"structuredContent":{"status":"completed","task_id":"` + task + `"}}`, task, false},
		{"failed", `{"structuredContent":{"status":"failed","task_id":"` + task + `"}}`, task, false},
		{"task mismatch", `{"structuredContent":{"task_id":"ag_0123456789abcdef0123456789abcdef"}}`, task, false},
		{"invalid task", `{"structuredContent":{"task_id":"unknown"}}`, "", false},
		{"only private data", `{"content":[{"type":"resource_link","name":"private.dat"}]}`, "", false},
		{"oversize", `{"content":[{"type":"resource_link","name":"file.wav","size":116000001,"_meta":{"openai/downloadUrl":"https://sdmnttest.oaiusercontent.com/file"}}]}`, "", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			r, err := parseResult([]byte(test.raw), test.expected)
			if (err == nil) != test.ok || (test.ok && r.taskID != task) {
				t.Fatalf("unexpected result %+v, %v", r, err)
			}
		})
	}
}

func TestStorageHostValidation(t *testing.T) {
	for _, raw := range []string{
		"http://sdmnttest.oaiusercontent.com/file",
		"https://sdmnttest.oaiusercontent.com:8080/file",
		"https://sdmnttest.oaiusercontent.com.evil.example/file",
		"https://sdmnttest.oaiusercontent.com@127.0.0.1/file",
		"https://user@sdmnttest.oaiusercontent.com/file",
		"https://sdmnttest.other.oaiusercontent.com/file",
		"https://localhost/file",
		"https://sdmnttest.oaiusercontent.com/file#fragment",
	} {
		if validDownload(raw) {
			t.Errorf("unsafe URL accepted: %s", raw)
		}
	}
}

func TestJobReservationsAndExpiry(t *testing.T) {
	now := time.Unix(100, 0)
	s := jobStore{entries: map[string]job{}, now: func() time.Time { return now }}
	for i := range maxCallerJobs {
		if !s.reserve(fmt.Sprint(i), "caller") {
			t.Fatalf("reservation %d failed", i)
		}
	}
	if s.reserve("overflow", "caller") || !s.reserve("other", "someone") {
		t.Fatal("missing quota isolation")
	}
	s.releaseReservation("0")
	if !s.reserve("ok", "caller") {
		t.Fatal("failed generation leaked its reservation")
	}
	if _, ok := s.lookup("ok", "caller"); ok {
		t.Fatal("unfinished reservation exposed")
	}
	s.save("ok", job{owner: "caller", result: result{taskID: "pending"}})
	s.releaseReservation("ok")
	pending, ok := s.lookup("ok", "caller")
	if !ok {
		t.Fatal("missing job")
	}
	if _, ok := s.lookup("ok", "someone"); ok {
		t.Fatal("job escaped owner")
	}
	now = now.Add(jobLifetime / 2)
	done := pending
	done.wavURL = "finished"
	s.save("ok", done)
	s.save("ok", pending)
	if current, ok := s.lookup("ok", "caller"); !ok || current.wavURL == "" {
		t.Fatal("late pending poll overwrote completed status")
	}
	now = now.Add(jobLifetime / 2)
	if _, ok := s.lookup("ok", "caller"); ok {
		t.Fatal("poll extended job lifetime")
	}
	s.save("ok", done)
	if _, ok := s.lookup("ok", "caller"); ok {
		t.Fatal("late poll restored expired job")
	}
}
