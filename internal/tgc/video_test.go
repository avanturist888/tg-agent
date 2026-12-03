package tgc

import (
	"math"
	"testing"
)

func TestParseVideoAttribute(t *testing.T) {
	t.Run("h264 with audio", func(t *testing.T) {
		raw := []byte(`{
			"streams": [
				{"codec_type": "video", "codec_name": "h264", "width": 1920, "height": 1080},
				{"codec_type": "audio", "codec_name": "aac"}
			],
			"format": {"duration": "123.45"}
		}`)
		a, err := parseVideoAttribute(raw)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !a.SupportsStreaming {
			t.Fatal("SupportsStreaming = false, want true")
		}
		if a.Nosound {
			t.Fatal("Nosound = true, want false")
		}
		if a.W != 1920 || a.H != 1080 {
			t.Fatalf("W×H = %dx%d, want 1920x1080", a.W, a.H)
		}
		if math.Abs(a.Duration-123.45) > 0.001 {
			t.Fatalf("Duration = %v, want 123.45", a.Duration)
		}
		if codec, ok := a.GetVideoCodec(); !ok || codec != "h264" {
			t.Fatalf("VideoCodec = (%q, %v), want (h264, true)", codec, ok)
		}
	})

	t.Run("rotated vertical hevc without audio", func(t *testing.T) {
		raw := []byte(`{
			"streams": [
				{
					"codec_type": "video",
					"codec_name": "hevc",
					"width": 1920,
					"height": 1080,
					"side_data_list": [{"rotation": -90}]
				}
			],
			"format": {"duration": "15.0"}
		}`)
		a, err := parseVideoAttribute(raw)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if a.W != 1080 || a.H != 1920 {
			t.Fatalf("W×H = %dx%d, want 1080x1920 after -90 rotation", a.W, a.H)
		}
		if !a.Nosound {
			t.Fatal("Nosound = false, want true")
		}
		if codec, ok := a.GetVideoCodec(); !ok || codec != "h265" {
			t.Fatalf("VideoCodec = (%q, %v), want (h265, true)", codec, ok)
		}
	})

	t.Run("skips attached cover art stream", func(t *testing.T) {
		raw := []byte(`{
			"streams": [
				{"codec_type": "video", "codec_name": "mjpeg", "width": 600, "height": 600, "disposition": {"attached_pic": 1}},
				{"codec_type": "video", "codec_name": "h264", "width": 1280, "height": 720, "disposition": {"attached_pic": 0}},
				{"codec_type": "audio", "codec_name": "aac"}
			],
			"format": {"duration": "42.5"}
		}`)
		a, err := parseVideoAttribute(raw)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if a.W != 1280 || a.H != 720 {
			t.Fatalf("W×H = %dx%d, want 1280x720 (skipping attached_pic)", a.W, a.H)
		}
		if codec, ok := a.GetVideoCodec(); !ok || codec != "h264" {
			t.Fatalf("VideoCodec = (%q, %v), want (h264, true)", codec, ok)
		}
	})

	t.Run("rejects audio-only or invalid metadata", func(t *testing.T) {
		for _, raw := range []string{
			`{"streams":[{"codec_type":"audio"}],"format":{"duration":"10"}}`,
			`{"streams":[{"codec_type":"video","width":600,"height":600,"disposition":{"attached_pic":1}},{"codec_type":"audio"}],"format":{"duration":"10"}}`,
			`{"streams":[{"codec_type":"video","width":1920,"height":1080}],"format":{"duration":"0"}}`,
			`{"streams":[{"codec_type":"video","width":0,"height":1080}],"format":{"duration":"10"}}`,
			`not-json`,
		} {
			if _, err := parseVideoAttribute([]byte(raw)); err == nil {
				t.Fatalf("parseVideoAttribute(%s) expected error", raw)
			}
		}
	})
}
