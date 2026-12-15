package media

import (
	"testing"
	"time"
)

func TestMediaNamesAndExtensionsCoverage(t *testing.T) {
	emb := NewOpenAIMediaEmbedder("http://127.0.0.1:1", "clip", "k", true)
	if emb.Name() == "" {
		t.Errorf("expected non-empty OpenAIMediaEmbedder.Name()")
	}
	ff := NewFFmpegFrameSampler(2 * time.Second)
	if ff.Name() == "" {
		t.Errorf("expected non-empty FFmpegFrameSampler.Name()")
	}
	tr := NewOpenAITranscriber("http://127.0.0.1:1", "whisper-1", "k")
	if tr.Name() == "" {
		t.Errorf("expected non-empty OpenAITranscriber.Name()")
	}
	ol := NewOllamaDescriber("http://127.0.0.1:1", "llava")
	if ol.Name() == "" {
		t.Errorf("expected non-empty OllamaDescriber.Name()")
	}
	for _, mime := range []string{
		"audio/mpeg", "audio/wav", "audio/ogg", "audio/mp4",
		"audio/flac", "audio/webm", "application/octet-stream", "",
	} {
		_ = extensionOf(mime)
	}
}
