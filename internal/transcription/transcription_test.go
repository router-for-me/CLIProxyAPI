package transcription

import "testing"

func TestAudioFormat(t *testing.T) {
	for _, tc := range []struct{ name, contentType, want string }{
		{"clip.WAV", "", "wav"},
		{"clip.mp3", "", "mp3"},
		{"clip.mp4", "", "mp4"},
		{"clip.mpeg", "", "mp3"},
		{"clip.mpga", "", "mp3"},
		{"clip.m4a", "audio/mp4", "m4a"},
		{"clip.webm", "", "webm"},
		{"clip.ogg", "", "ogg"},
		{"clip.flac", "", "flac"},
		{"blob", "audio/webm; codecs=opus", "webm"},
		{"unsupported.txt", "text/plain", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := AudioFormat(tc.name, tc.contentType); got != tc.want {
				t.Fatalf("AudioFormat = %q, want %q", got, tc.want)
			}
		})
	}
}
