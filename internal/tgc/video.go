package tgc

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/gotd/td/telegram/uploader"
	"github.com/gotd/td/tg"
)

const maxVideoThumbBytes = 200 * 1024 // Telegram limit for document thumbnails

// videoAttribute reads width, height, duration, codec, and rotation from a local MP4 snapshot.
// ffprobe is shared with the installation's FFmpeg tools; no shell is used.
func videoAttribute(ctx context.Context, path string) (*tg.DocumentAttributeVideo, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, "ffprobe", "-v", "error", "-protocol_whitelist", "file,pipe",
		"-show_entries", "stream=codec_type,codec_name,width,height:stream_disposition=attached_pic:stream_side_data=rotation:format=duration",
		"-of", "json", path)
	hideAudioProbe(cmd)
	raw, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("не удалось прочитать видео через ffprobe (FFmpeg): %w", err)
	}
	return parseVideoAttribute(raw)
}

func parseVideoAttribute(raw []byte) (*tg.DocumentAttributeVideo, error) {
	var info struct {
		Streams []struct {
			CodecType    string `json:"codec_type"`
			CodecName    string `json:"codec_name"`
			Width        int    `json:"width"`
			Height      int `json:"height"`
			Disposition struct {
				AttachedPic int `json:"attached_pic"`
			} `json:"disposition"`
			SideDataList []struct {
				Rotation float64 `json:"rotation"`
			} `json:"side_data_list"`
		} `json:"streams"`
		Format struct {
			Duration string `json:"duration"`
		} `json:"format"`
	}
	if err := json.Unmarshal(raw, &info); err != nil {
		return nil, fmt.Errorf("не удалось разобрать метаданные видео: %w", err)
	}
	var (
		hasVideo, hasAudio bool
		w, h               int
		codec              string
	)
	for _, st := range info.Streams {
		switch st.CodecType {
		case "video":
			if st.Disposition.AttachedPic != 0 {
				continue
			}
			if !hasVideo && st.Width > 0 && st.Height > 0 {
				hasVideo = true
				w, h = st.Width, st.Height
				for _, sd := range st.SideDataList {
					rot := int(math.Round(sd.Rotation)) % 180
					if rot == 90 || rot == -90 {
						w, h = h, w
						break
					}
				}
				switch strings.ToLower(st.CodecName) {
				case "h264":
					codec = "h264"
				case "hevc", "h265":
					codec = "h265"
				case "av1":
					codec = "av1"
				}
			}
		case "audio":
			hasAudio = true
		}
	}
	seconds, err := strconv.ParseFloat(info.Format.Duration, 64)
	if !hasVideo || err != nil || math.IsNaN(seconds) || math.IsInf(seconds, 0) || seconds <= 0 {
		return nil, fmt.Errorf("в файле нет видеодорожки с известными размерами и длительностью")
	}
	a := &tg.DocumentAttributeVideo{
		SupportsStreaming: true,
		Nosound:           !hasAudio,
		Duration:          seconds,
		W:                 w,
		H:                 h,
	}
	if codec != "" {
		a.SetVideoCodec(codec)
	}
	return a, nil
}

// videoThumb extracts a <=320px JPEG preview frame for Telegram's video player.
// Best-effort: returns nil on any error so video sending still succeeds.
func videoThumb(ctx context.Context, path string) []byte {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	path, err := filepath.Abs(path)
	if err != nil {
		return nil
	}
	cmd := exec.CommandContext(ctx, "ffmpeg", "-v", "error", "-protocol_whitelist", "file,pipe",
		"-i", path, "-map", "0:V:0", "-frames:v", "1",
		"-vf", "scale='min(320,iw)':'min(320,ih)':force_original_aspect_ratio=decrease",
		"-f", "image2pipe", "-vcodec", "mjpeg", "pipe:1")
	hideAudioProbe(cmd)
	data, err := cmd.Output()
	if err != nil || len(data) == 0 || len(data) > maxVideoThumbBytes {
		return nil
	}
	return data
}

func (c *Conn) sendVideo(ctx context.Context, t Target, path string, reply *int64) ([]int, error) {
	attr, err := videoAttribute(ctx, path)
	if err != nil {
		if ctx.Err() != nil {
			return nil, &PreSend{ctx.Err()}
		}
		// audio-only .mp4 или файл без видеодорожки / ffprobe: уходит документом, как раньше
		fmt.Fprintf(os.Stderr, "tgc: mp4 probe failed for %s, falling back to document: %v\n", filepath.Base(path), err)
		return c.sendAlbum(ctx, t, []string{path}, false, reply)
	}
	up := uploader.NewUploader(c.API)
	file, err := up.FromPath(ctx, path)
	if err != nil {
		return nil, &PreSend{err}
	}
	media := &tg.InputMediaUploadedDocument{
		File:     file,
		MimeType: "video/mp4",
		Attributes: []tg.DocumentAttributeClass{
			attr,
			&tg.DocumentAttributeFilename{FileName: filepath.Base(path)},
		},
	}
	if thumbBytes := videoThumb(ctx, path); len(thumbBytes) > 0 {
		if thumbFile, terr := up.FromBytes(ctx, "thumb.jpg", thumbBytes); terr == nil {
			media.SetThumb(thumbFile)
		}
	}
	req := &tg.MessagesSendMediaRequest{
		Peer:     t.Input,
		Media:    media,
		RandomID: randomID(),
	}
	if t.ScheduleIn > 0 {
		req.SetScheduleDate(int(time.Now().Add(t.ScheduleIn).Unix()))
	}
	if r := replyTo(reply, t.Topic); r != nil {
		req.ReplyTo = r
	}
	res, err := c.API.MessagesSendMedia(ctx, req)
	if err != nil {
		return nil, err
	}
	ids, _ := sent(res, []int64{req.RandomID})
	return ids, nil
}
