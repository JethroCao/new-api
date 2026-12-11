package plugins_test

import (
	"slices"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// HappyWan is Bailian's all-in-one video model: text, first/last frame,
// reference media, video editing and extension through one endpoint. It
// reserves the longest output (45s) for a smart duration and the longest
// input plus output (90s) whenever the input video is billed too.
func TestAlibabaHappyWan(t *testing.T) {
	plugin := newAlibabaPlugin(t)
	roundTrip := func(t *testing.T, value any) map[string]any {
		t.Helper()
		encoded, err := common.Marshal(value)
		require.NoError(t, err)
		var decoded map[string]any
		require.NoError(t, common.Unmarshal(encoded, &decoded))
		return decoded
	}
	submit := func(t *testing.T, body map[string]any) (map[string]any, error) {
		t.Helper()
		model, _ := body["model"].(string)
		value, err := plugin.Engine.Call(t.Context(), "buildSubmitRequest", map[string]any{
			"model": model, "upstreamModel": model, "baseUrl": "https://maas.qianwenaiapi.com", "apiKey": "k", "requestBody": body,
		})
		if err != nil {
			return nil, err
		}
		return roundTrip(t, value)["body"].(map[string]any), nil
	}
	parametersOf := func(t *testing.T, body map[string]any) map[string]any {
		t.Helper()
		submitted, err := submit(t, body)
		require.NoError(t, err)
		return submitted["parameters"].(map[string]any)
	}
	factsOf := func(t *testing.T, body map[string]any) map[string]any {
		t.Helper()
		model, _ := body["model"].(string)
		value, err := plugin.Engine.Call(t.Context(), "extractUsage", map[string]any{
			"model": model, "upstreamModel": model, "usagePurpose": "facts", "requestBody": body,
		})
		require.NoError(t, err)
		return roundTrip(t, value)
	}
	media := func(kind string, count int) []any {
		items := make([]any, 0, count)
		for i := 0; i < count; i++ {
			items = append(items, map[string]any{"type": kind, "url": "https://cdn.example/" + kind + ".mp4"})
		}
		return items
	}
	video := []any{map[string]any{"type": "reference_video", "url": "https://cdn.example/in.mp4"}}

	t.Run("defaults to smart duration, adaptive ratio and 1080P", func(t *testing.T) {
		parameters := parametersOf(t, map[string]any{"model": "happywan", "prompt": "a cat"})
		assert.Equal(t, float64(-1), parameters["duration"])
		assert.Equal(t, "adaptive", parameters["ratio"])
		assert.Equal(t, "1080P", parameters["resolution"])
		assert.NotContains(t, parameters, "prompt_extend")
		assert.NotContains(t, parameters, "seed")

		assert.Equal(t, float64(45), factsOf(t, map[string]any{"model": "happywan", "prompt": "a cat"})["seconds"])
	})

	t.Run("explicit duration and resolution reach upstream and bill as asked", func(t *testing.T) {
		body := map[string]any{"model": "happywan-prime", "prompt": "a cat", "duration": 30, "resolution": "720P"}
		parameters := parametersOf(t, body)
		assert.Equal(t, float64(30), parameters["duration"])
		assert.Equal(t, "720P", parameters["resolution"])
		assert.Equal(t, float64(30), factsOf(t, body)["seconds"])

		_, err := submit(t, map[string]any{"model": "happywan", "prompt": "a cat", "duration": 46})
		require.ErrorContains(t, err, "between 2 and 45")
	})

	t.Run("seed is rejected because HappyWan has none", func(t *testing.T) {
		_, err := submit(t, map[string]any{"model": "happywan", "prompt": "a cat", "seed": 7})
		require.ErrorContains(t, err, "does not support seed")
	})

	t.Run("reference media limits follow the vendor table", func(t *testing.T) {
		_, err := submit(t, map[string]any{"model": "happywan", "prompt": "a cat", "media": media("reference_image", 50)})
		require.NoError(t, err)
		_, err = submit(t, map[string]any{"model": "happywan", "prompt": "a cat", "media": media("reference_image", 51)})
		require.ErrorContains(t, err, "too many input.media entries for reference_image")

		_, err = submit(t, map[string]any{"model": "happywan", "prompt": "a cat", "media": media("reference_video", 10)})
		require.NoError(t, err)
		_, err = submit(t, map[string]any{"model": "happywan", "prompt": "a cat", "media": media("reference_video", 11)})
		require.ErrorContains(t, err, "too many input.media entries for reference_video")
	})

	t.Run("editing and extension keep their protocol constraints", func(t *testing.T) {
		_, err := submit(t, map[string]any{"model": "happywan", "prompt": "make it clay", "media": video, "reference_task_type": "edit", "ratio": "16:9"})
		require.ErrorContains(t, err, "edit requires")
		_, err = submit(t, map[string]any{"model": "happywan", "prompt": "make it clay", "media": video, "reference_task_type": "edit", "duration": 5})
		require.ErrorContains(t, err, "edit requires")

		parameters := parametersOf(t, map[string]any{"model": "happywan", "prompt": "make it clay", "media": video, "reference_task_type": "edit"})
		assert.Equal(t, float64(-1), parameters["duration"])
		assert.Equal(t, "adaptive", parameters["ratio"])

		_, err = submit(t, map[string]any{"model": "happywan", "prompt": "extend it", "media": media("reference_image", 1), "reference_task_type": "extend"})
		require.ErrorContains(t, err, "extend requires a reference_video")
		mixed := append([]any{map[string]any{"type": "reference_image", "url": "https://cdn.example/ref.png"}}, video...)
		_, err = submit(t, map[string]any{"model": "happywan", "prompt": "extend it", "media": mixed, "reference_task_type": "extend"})
		require.ErrorContains(t, err, "extend accepts only reference_video")
		_, err = submit(t, map[string]any{"model": "happywan", "prompt": "extend it", "media": video, "reference_task_type": "extend", "ratio": "16:9"})
		require.ErrorContains(t, err, "extend requires ratio adaptive")
		_, err = submit(t, map[string]any{"model": "happywan", "prompt": "extend it", "media": video, "reference_task_type": "extend"})
		require.NoError(t, err)

		_, err = submit(t, map[string]any{"model": "happywan", "prompt": "make it clay", "reference_task_type": "edit"})
		require.ErrorContains(t, err, "edit requires a reference_video")
	})

	t.Run("other models neither accept nor forward the HappyWan options", func(t *testing.T) {
		parameters := parametersOf(t, map[string]any{"model": "wan3.0-video", "prompt": "a cat", "reference_task_type": "edit", "output_format": "mov"})
		assert.NotContains(t, parameters, "reference_task_type")
		assert.NotContains(t, parameters, "output_format")
	})

	t.Run("a smart duration reserves the longest output", func(t *testing.T) {
		assert.Equal(t, float64(45), factsOf(t, map[string]any{"model": "happywan", "prompt": "make it clay", "media": video, "reference_task_type": "edit"})["seconds"])
		assert.Equal(t, float64(45), factsOf(t, map[string]any{"model": "happywan", "prompt": "extend it", "media": video, "reference_task_type": "extend"})["seconds"])
		assert.Equal(t, float64(45), factsOf(t, map[string]any{"model": "happywan", "prompt": "a story", "media": video})["seconds"])
		// An explicit duration is the reservation.
		assert.Equal(t, float64(12), factsOf(t, map[string]any{"model": "happywan", "prompt": "a story", "media": video, "reference_task_type": "reference", "duration": 12})["seconds"])
	})

	t.Run("completion facts add the input and output seconds", func(t *testing.T) {
		value, err := plugin.Engine.Call(t.Context(), "extractUsageOnComplete", map[string]any{"model": "happywan", "upstreamModel": "happywan"}, map[string]any{}, map[string]any{
			"output": map[string]any{"task_status": "SUCCEEDED", "video_url": "https://upstream.example/v.mp4"},
			"usage":  map[string]any{"video_count": 1, "duration": 15, "input_video_duration": 10, "output_video_duration": 5, "SR": 720},
		})
		require.NoError(t, err)
		assert.Equal(t, map[string]any{"seconds": float64(15), "input_seconds": float64(10), "output_seconds": float64(5), "resolution": "720P"}, roundTrip(t, value))

		// Partial statistics keep the reservation rather than billing a guess.
		value, err = plugin.Engine.Call(t.Context(), "extractUsageOnComplete", map[string]any{"model": "happywan", "upstreamModel": "happywan"}, map[string]any{}, map[string]any{
			"output": map[string]any{"task_status": "SUCCEEDED"},
			"usage":  map[string]any{"input_video_duration": 10},
		})
		require.NoError(t, err)
		assert.Equal(t, map[string]any{}, roundTrip(t, value))
	})

	t.Run("every documented parameter reaches upstream", func(t *testing.T) {
		body := map[string]any{
			"model": "happywan", "prompt": "a story", "resolution": "720P", "ratio": "16:9",
			"duration": 20, "audio": false, "watermark": true, "return_last_frame": true, "output_format": "mov",
			"reference_task_type": "reference",
			"media": []any{
				map[string]any{"type": "reference_image", "url": "https://cdn.example/a.png"},
				map[string]any{"type": "reference_video", "url": "https://cdn.example/b.mp4"},
				map[string]any{"type": "reference_audio", "url": "https://cdn.example/c.mp3"},
			},
		}
		submitted, err := submit(t, body)
		require.NoError(t, err)
		assert.Equal(t, map[string]any{
			"resolution": "720P", "ratio": "16:9", "duration": float64(20), "audio": false,
			"watermark": true, "return_last_frame": true, "output_format": "mov", "reference_task_type": "reference",
		}, submitted["parameters"])
		input := submitted["input"].(map[string]any)
		assert.Equal(t, "a story", input["prompt"])
		assert.Len(t, input["media"], 3)
	})

	t.Run("Wan-only input members are dropped", func(t *testing.T) {
		parameters := parametersOf(t, map[string]any{"model": "happywan", "prompt": "a story", "negative_prompt": "blur", "shot_type": "multi"})
		assert.NotContains(t, parameters, "shot_type")
	})

	t.Run("openai_video clients inherit the smart duration", func(t *testing.T) {
		value, err := plugin.Engine.CallPath(t.Context(), "protocols", []string{"openai_video", "decodeRequest"}, map[string]any{
			"model": "happywan",
			"body":  map[string]any{"kind": "json", "value": map[string]any{"model": "happywan", "prompt": "a cat"}},
		})
		require.NoError(t, err)
		requestBody := roundTrip(t, value)["requestBody"].(map[string]any)
		assert.NotContains(t, requestBody, "duration")
		assert.Equal(t, float64(45), factsOf(t, requestBody)["seconds"])
	})

	// HappyWan and wan3.0 share the openai_video renderer, so this covers both.
	t.Run("the video object carries the upstream result URL", func(t *testing.T) {
		render := func(t *testing.T, status string, data map[string]any) map[string]any {
			t.Helper()
			value, err := plugin.Engine.CallPath(t.Context(), "protocols", []string{"openai_video", "render"}, map[string]any{}, map[string]any{
				"task_id":    "task_public",
				"status":     status,
				"progress":   "100%",
				"created_at": 10,
				"updated_at": 20,
				"properties": map[string]any{"origin_model_name": "happywan"},
				"data":       data,
			})
			require.NoError(t, err)
			return roundTrip(t, value)
		}
		completed := render(t, "SUCCESS", map[string]any{"output": map[string]any{"task_status": "SUCCEEDED", "video_url": "https://upstream.example/v.mp4"}})
		assert.Equal(t, "https://upstream.example/v.mp4", completed["video_url"])
		// The legacy results wrapper is read too.
		legacy := render(t, "SUCCESS", map[string]any{"output": map[string]any{"task_status": "SUCCEEDED", "results": map[string]any{"video_url": "https://upstream.example/legacy.mp4"}}})
		assert.Equal(t, "https://upstream.example/legacy.mp4", legacy["video_url"])
		// A task without a finished video must not invent one.
		running := render(t, "IN_PROGRESS", map[string]any{"output": map[string]any{"task_status": "RUNNING"}})
		assert.NotContains(t, running, "video_url")
	})

	t.Run("pricing metadata declares the models and their usage fields", func(t *testing.T) {
		assert.Contains(t, plugin.Meta.Models, "happywan")
		assert.Contains(t, plugin.Meta.Models, "happywan-prime")
		profiled := false
		for _, profile := range plugin.Meta.UsageProfiles {
			if !slices.Contains(profile.Models, "happywan") {
				continue
			}
			profiled = true
			_, hasSeconds := profile.Schema["seconds"]
			_, hasInput := profile.Schema["input_seconds"]
			_, hasOutput := profile.Schema["output_seconds"]
			_, hasResolution := profile.Schema["resolution"]
			assert.True(t, hasSeconds)
			assert.True(t, hasInput)
			assert.True(t, hasOutput)
			assert.True(t, hasResolution)
		}
		assert.True(t, profiled)
		// Other models keep their single billable-seconds field.
		for _, profile := range plugin.Meta.UsageProfiles {
			if !slices.Contains(profile.Models, "wan3.0-video") {
				continue
			}
			_, hasInput := profile.Schema["input_seconds"]
			assert.False(t, hasInput)
		}
	})
}
