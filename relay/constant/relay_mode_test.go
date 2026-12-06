package constant

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestPath2RelayMode(t *testing.T) {
	tests := []struct {
		path string
		want int
	}{
		{path: "/v1/alpha/search", want: RelayModeAlphaSearch},
		{path: "/v1/alpha/search?foo=1", want: RelayModeAlphaSearch},
		{path: "/v1/tools/search", want: RelayModeToolsSearch},
		{path: "/v1/tools/fetch", want: RelayModeToolsFetch},
		{path: "/volcengine/v1/text-to-speech/doubao-seed-tts-3.0/voice/streaming", want: RelayModeAudioSpeechNative},
		{path: "/volcengine/v1/tts/doubao-seed-tts-3.0/voice-clone", want: RelayModeVolcTT3VoiceClone},
		{path: "/volcengine/v1/tts/doubao-seed-tts-3.0/voice-query", want: RelayModeVolcTT3VoiceQuery},
		{path: "/volcengine/v1/tts/doubao-seed-tts-3.0/voice-design", want: RelayModeVolcTT3VoiceDesign},
	}
	for _, tt := range tests {
		t.Run(tt.path, func(t *testing.T) {
			assert.Equal(t, tt.want, Path2RelayMode(tt.path))
		})
	}
}
