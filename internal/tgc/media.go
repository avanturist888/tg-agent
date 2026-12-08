package tgc

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unicode"

	"github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/downloader"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

// Bad — ошибка во входных данных (нет сообщения, нет картинки…).
type Bad struct{ Msg string }

func (e *Bad) Error() string { return e.Msg }

// MaxImageBytes — потолок картинки для модели.
const MaxImageBytes = 5 * 1024 * 1024

var imageFormats = map[string]string{"image/jpeg": "jpeg", "image/png": "png", "image/webp": "webp", "image/gif": "gif"}

// Image — картинка из сообщения, в памяти.
type Image struct {
	Data    []byte
	Format  string
	Kind    string
	Caption string
	HTML    string // у виджета вместо картинки — его HTML
	// SpoilerHidden — в подписи были спойлеры, Caption — с масками
	SpoilerHidden bool
}

// CheckSpoiler — до скачивания: медиа под спойлером без согласия владельца
// (allow) — отказ; иначе — открыты ли текстовые спойлеры.
func CheckSpoiler(msg *tg.Message, allow SpoilerAllow) (hidden bool, err error) {
	if !HasSpoilers(msg) || (allow != nil && allow(msg)) {
		return false, nil
	}
	if MediaHiddenBySpoiler(msg) {
		return true, &SpoilerDenied{ID: msg.ID}
	}
	return true, nil
}

func largestPhotoSize(sizes []tg.PhotoSizeClass) (typ string, inline []byte, size int) {
	for _, s := range sizes {
		switch v := s.(type) {
		case *tg.PhotoSize:
			if v.Size >= size {
				typ, inline, size = v.Type, nil, v.Size
			}
		case *tg.PhotoSizeProgressive:
			n := 0
			for _, x := range v.Sizes {
				n = max(n, x)
			}
			if n >= size {
				typ, inline, size = v.Type, nil, n
			}
		case *tg.PhotoCachedSize:
			if len(v.Bytes) >= size && typ == "" {
				typ, inline, size = v.Type, v.Bytes, len(v.Bytes)
			}
		}
	}
	return typ, inline, size
}

var (
	streamDownload = func(ctx context.Context, api *tg.Client, loc tg.InputFileLocationClass, w io.Writer) error {
		_, err := downloader.NewDownloader().Download(api, loc).Stream(ctx, w)
		return err
	}
	openFreshDC = func(ctx context.Context, client *telegram.Client, dcID int) (telegram.CloseInvoker, error) {
		return client.DC(ctx, dcID, 1)
	}
)

func isMediaConnBroken(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	if strings.Contains(msg, "engine forcibly closed") {
		return true
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if _, ok := tgerr.As(err); ok {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.ECONNABORTED) || errors.Is(err, syscall.EPIPE) {
		return true
	}
	var ne net.Error
	if errors.As(err, &ne) {
		return true
	}
	for _, sub := range []string{"wsasend", "wsarecv", "connection aborted", "connection reset", "broken pipe"} {
		if strings.Contains(msg, sub) {
			return true
		}
	}
	return false
}

func (c *Conn) download(ctx context.Context, loc tg.InputFileLocationClass, dcID int, w io.Writer, reset func() error) error {
	err := streamDownload(ctx, c.API, loc, w)
	if err == nil || !isMediaConnBroken(err) || ctx.Err() != nil || dcID <= 0 || c.Client == nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "tgc: media download retry on fresh DC %d after transport error: %v\n", dcID, err)
	return c.downloadFreshDC(ctx, loc, dcID, w, reset)
}

func (c *Conn) downloadFreshDC(ctx context.Context, loc tg.InputFileLocationClass, dcID int, w io.Writer, reset func() error) error {
	tryDC := func(dc int) error {
		if reset != nil {
			if err := reset(); err != nil {
				return err
			}
		}
		inv, err := openFreshDC(ctx, c.Client, dc)
		if err != nil {
			return err
		}
		defer inv.Close()
		var apiInv tg.Invoker = inv
		if c.Settings != nil {
			apiInv = floodLog(c.Settings).Handle(inv)
		}
		return streamDownload(ctx, tg.NewClient(apiInv), loc, w)
	}

	err := tryDC(dcID)
	if err == nil {
		return nil
	}
	if rpcErr, ok := tgerr.AsType(err, "FILE_MIGRATE"); ok && rpcErr.Argument > 0 && rpcErr.Argument != dcID && ctx.Err() == nil {
		return tryDC(rpcErr.Argument)
	}
	return err
}

func photoLocation(p *tg.Photo) (tg.InputFileLocationClass, []byte) {
	typ, inline, _ := largestPhotoSize(p.Sizes)
	if inline != nil {
		return nil, inline
	}
	return &tg.InputPhotoFileLocation{ID: p.ID, AccessHash: p.AccessHash, FileReference: p.FileReference, ThumbSize: typ}, nil
}

func documentLocation(d *tg.Document, thumb string) *tg.InputDocumentFileLocation {
	return &tg.InputDocumentFileLocation{ID: d.ID, AccessHash: d.AccessHash, FileReference: d.FileReference, ThumbSize: thumb}
}

// FetchImage — изображение из сообщения в память; на диск ничего не пишем.
// Фото и картинки-файлы отдаём целиком, у видео, кружков и гифок — превью-кадр.
// Спойлеры — только если allow вернула true (nil — скрыты): медиа под
// спойлером — SpoilerDenied, подпись — с масками.
func (c *Conn) FetchImage(ctx context.Context, t Target, msgID int, allow SpoilerAllow) (*Image, error) {
	m, _, err := c.Message(ctx, t, msgID)
	if err != nil {
		return nil, err
	}
	msg, ok := m.(*tg.Message)
	if !ok || m == nil {
		return nil, &Bad{fmt.Sprintf("Сообщения %d нет (удалено или id не из этого чата).", msgID)}
	}
	doc := DocumentOf(msg)
	mimeType := ""
	if f := File(msg); f != nil {
		mimeType = f.MIME
	}
	hidden, err := CheckSpoiler(msg, allow)
	if err != nil {
		return nil, err
	}
	img := &Image{Caption: msg.Message}
	if hidden {
		img.Caption, _, _ = MaskTextSpoilers(msg.Message, msg.Entities)
		img.SpoilerHidden = true
	}
	if w := WidgetOf(msg); w != nil {
		src, err := WidgetHTML(w)
		if err != nil {
			return nil, &Bad{fmt.Sprintf("Виджет в сообщении %d: %v.", msgID, err)}
		}
		img.Kind, img.HTML = "widget", src
		return img, nil
	}
	var buf bytes.Buffer
	reset := func() error {
		buf.Reset()
		return nil
	}
	switch {
	case PhotoOf(msg) != nil:
		p := PhotoOf(msg)
		img.Kind, img.Format = "photo", "jpeg"
		if size := photoSize(p); size > MaxImageBytes {
			return nil, &Bad{fmt.Sprintf("Картинка слишком большая: %d КБ, предел %d КБ.", size/1024, MaxImageBytes/1024)}
		}
		loc, inline := photoLocation(p)
		if inline != nil {
			buf.Write(inline)
		} else if err := c.download(ctx, loc, p.DCID, &buf, reset); err != nil {
			return nil, err
		}
	case doc != nil && imageFormats[mimeType] != "":
		img.Kind, img.Format = "image_file", imageFormats[mimeType]
		if isSticker(doc) {
			img.Kind = "sticker"
		}
		if doc.Size > MaxImageBytes {
			return nil, &Bad{fmt.Sprintf("Картинка слишком большая: %d КБ, предел %d КБ.", doc.Size/1024, MaxImageBytes/1024)}
		}
		if err := c.download(ctx, documentLocation(doc, ""), doc.DCID, &buf, reset); err != nil {
			return nil, err
		}
	case doc != nil && (isVideo(doc) || IsVideoNote(msg) || isGIF(doc) || isSticker(doc)):
		img.Kind, img.Format = "preview_frame", "jpeg"
		typ, inline, _ := largestPhotoSize(doc.Thumbs)
		switch {
		case inline != nil:
			buf.Write(inline)
		case typ != "":
			if err := c.download(ctx, documentLocation(doc, typ), doc.DCID, &buf, reset); err != nil {
				return nil, err
			}
		}
	default:
		label := MediaLabel(msg)
		if label == "" {
			label = "None"
		}
		return nil, &Bad{fmt.Sprintf("В сообщении %d нет изображения (media: %s).", msgID, label)}
	}
	if buf.Len() == 0 {
		return nil, &Bad{fmt.Sprintf("У сообщения %d нет превью, показать нечего.", msgID)}
	}
	img.Data = buf.Bytes()
	return img, nil
}

func safeName(name string) string {
	var b strings.Builder
	for _, ch := range name {
		if unicode.IsLetter(ch) || unicode.IsDigit(ch) || strings.ContainsRune(" ._-()[]", ch) {
			b.WriteRune(ch)
		} else {
			b.WriteByte('_')
		}
	}
	keep := strings.Trim(b.String(), " .")
	if r := []rune(keep); len(r) > 120 {
		keep = string(r[:120])
	}
	if keep == "" {
		return "file"
	}
	return keep
}

// Downloaded — результат скачивания вложения.
type Downloaded struct {
	Path     string
	Name     string
	MIME     string
	Size     int64
	Duration *float64
	Cached   bool
}

// DownloadFile — скачать вложение целиком: документ, видео, кружок, голосовое, фото.
// Медиа под спойлером — только если allow вернула true (nil — отказ
// SpoilerDenied, на диск ничего не пишется).
func (c *Conn) DownloadFile(ctx context.Context, t Target, msgID int, destDir string, maxBytes int64, allow SpoilerAllow) (*Downloaded, error) {
	m, _, err := c.Message(ctx, t, msgID)
	if err != nil {
		return nil, err
	}
	msg, ok := m.(*tg.Message)
	if !ok || m == nil {
		return nil, &Bad{fmt.Sprintf("Сообщения %d нет (удалено или id не из этого чата).", msgID)}
	}
	if _, err := CheckSpoiler(msg, allow); err != nil {
		return nil, err
	}
	return c.DownloadMessage(ctx, msg, destDir, maxBytes)
}

// mediaID — id фото или документа сообщения (0 — нет).
func mediaID(msg *tg.Message) int64 {
	if p := PhotoOf(msg); p != nil {
		return p.ID
	}
	if d := DocumentOf(msg); d != nil {
		return d.ID
	}
	return 0
}

// DownloadMessage — DownloadFile для уже полученного сообщения: качается
// именно оно, без повторного запроса (спойлеры вызывающий проверил на нём
// же). Файл на диске привязан к id медиа: тот же номер сообщения из другого
// чата (alias переназначили) прежний файл не подхватит.
func (c *Conn) DownloadMessage(ctx context.Context, msg *tg.Message, destDir string, maxBytes int64) (*Downloaded, error) {
	msgID := msg.ID
	f := File(msg)
	if f == nil {
		label := MediaLabel(msg)
		if label == "" {
			label = "None"
		}
		return nil, &Bad{fmt.Sprintf("В сообщении %d нет файла (media: %s).", msgID, label)}
	}
	if f.Size > maxBytes {
		return nil, &Bad{fmt.Sprintf("Файл %d МБ больше предела %d МБ (TG_MAX_DOWNLOAD_MB в .env).",
			f.Size/(1024*1024), maxBytes/(1024*1024))}
	}
	name := f.Name
	if name == "" {
		label := MediaLabel(msg)
		if label == "" {
			label = "file"
		}
		name = label + f.Ext
	}
	if err := os.MkdirAll(destDir, 0o700); err != nil {
		return nil, err
	}
	target := filepath.Join(destDir, fmt.Sprintf("%d-%d-%s", msgID, mediaID(msg), safeName(name)))
	cached := false
	if st, err := os.Stat(target); err == nil && st.Size() == f.Size {
		cached = true
	}
	if !cached {
		out, err := os.CreateTemp(destDir, fmt.Sprintf(".%d-*.part", msgID))
		if err != nil {
			return nil, err
		}
		tmp := out.Name()
		reset := func() error {
			if err := out.Truncate(0); err != nil {
				return err
			}
			_, err := out.Seek(0, io.SeekStart)
			return err
		}
		var derr error
		if p := PhotoOf(msg); p != nil {
			loc, inline := photoLocation(p)
			if inline != nil {
				_, derr = out.Write(inline)
			} else {
				derr = c.download(ctx, loc, p.DCID, out, reset)
			}
		} else if d := DocumentOf(msg); d != nil {
			derr = c.download(ctx, documentLocation(d, ""), d.DCID, out, reset)
		} else {
			derr = errors.New("нечего скачивать")
		}
		cerr := out.Close()
		if derr != nil || cerr != nil {
			_ = os.Remove(tmp)
			return nil, errors.Join(derr, cerr)
		}
		if err := os.Rename(tmp, target); err != nil {
			_ = os.Remove(tmp)
			return nil, err
		}
	}
	st, err := os.Stat(target)
	if err != nil {
		return nil, err
	}
	return &Downloaded{Path: target, Name: name, MIME: f.MIME, Size: st.Size(), Duration: f.Duration, Cached: cached}, nil
}
