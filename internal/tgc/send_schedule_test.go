package tgc

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
)

// Ответ отложенной отправки, как у Telegram: Updates с UpdateMessageID
// (id очереди, привязан к RandomID) и UpdateNewScheduledMessage.
func TestSendMessageScheduleDate(t *testing.T) {
	for _, tc := range []struct {
		name  string
		delay time.Duration
	}{
		{"сразу", 0},
		{"отложенно", time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now()
			var request *tg.MessagesSendMessageRequest
			c := &Conn{}
			c.API = tg.NewClient(historySinceInvoker(func(_ context.Context, in bin.Encoder, out bin.Decoder) error {
				req, ok := in.(*tg.MessagesSendMessageRequest)
				if !ok {
					t.Fatalf("unexpected RPC %T", in)
				}
				request = req
				out.(*tg.UpdatesBox).Updates = &tg.Updates{Updates: []tg.UpdateClass{
					&tg.UpdateMessageID{RandomID: req.RandomID, ID: 7},
					&tg.UpdateNewScheduledMessage{Message: &tg.Message{ID: 8}},
				}}
				return nil
			}))
			r, err := c.SendMessage(context.Background(), Target{ScheduleIn: tc.delay}, "текст", nil, "plain")
			if err != nil {
				t.Fatal(err)
			}
			if got, _ := r.Get("message_id"); got != 7 {
				t.Fatalf("message_id = %v, ждали 7 (id очереди из UpdateMessageID)", got)
			}
			date, ok := request.GetScheduleDate()
			if tc.delay == 0 {
				if ok {
					t.Fatalf("schedule_date установлен без ScheduleIn: %d", date)
				}
				return
			}
			if !ok {
				t.Fatal("schedule_date не установлен")
			}
			at := time.Unix(int64(date), 0)
			if at.Before(now.Add(55*time.Second)) || at.After(now.Add(70*time.Second)) {
				t.Fatalf("schedule_date = %v, now = %v", at, now)
			}
		})
	}
}

// Ответ без UpdateMessageID (только UpdateNewScheduledMessage) — id достаётся
// запасным путём: сообщение в очереди, черновик не остаётся «могло уйти».
func TestSendMessageScheduleFallbackID(t *testing.T) {
	c := &Conn{}
	c.API = tg.NewClient(historySinceInvoker(func(_ context.Context, in bin.Encoder, out bin.Decoder) error {
		out.(*tg.UpdatesBox).Updates = &tg.Updates{Updates: []tg.UpdateClass{
			&tg.UpdateNewScheduledMessage{Message: &tg.Message{ID: 42}},
		}}
		return nil
	}))
	r, err := c.SendMessage(context.Background(), Target{ScheduleIn: time.Minute}, "текст", nil, "plain")
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := r.Get("message_id"); got != 42 {
		t.Fatalf("message_id = %v, ждали 42", got)
	}
}

// scheduleConn — подставной Telegram: принимает загрузку файлов и отправку,
// записывает schedule_date каждого отправляющего запроса («имя RPC» → дата, 0 — нет).
func scheduleConn(t *testing.T, got *[]string) *Conn {
	t.Helper()
	media := int64(0)
	c := &Conn{Peers: &PeerCache{data: newPeerData()}}
	c.API = tg.NewClient(historySinceInvoker(func(_ context.Context, in bin.Encoder, out bin.Decoder) error {
		reply := func(kind string, date int, randoms ...int64) {
			*got = append(*got, fmt.Sprintf("%s %d", kind, date))
			var ups []tg.UpdateClass
			for i, r := range randoms {
				ups = append(ups, &tg.UpdateMessageID{RandomID: r, ID: 70 + i})
			}
			out.(*tg.UpdatesBox).Updates = &tg.Updates{Updates: ups}
		}
		switch req := in.(type) {
		case *tg.UploadSaveFilePartRequest:
			out.(*tg.BoolBox).Bool = &tg.BoolTrue{}
		case *tg.MessagesUploadMediaRequest:
			media++
			if _, ok := req.Media.(*tg.InputMediaUploadedPhoto); ok {
				out.(*tg.MessageMediaBox).MessageMedia = &tg.MessageMediaPhoto{Photo: &tg.Photo{ID: media}}
			} else {
				out.(*tg.MessageMediaBox).MessageMedia = &tg.MessageMediaDocument{Document: &tg.Document{ID: media}}
			}
		case *tg.MessagesGetStickerSetRequest:
			out.(*tg.MessagesStickerSetBox).StickerSet = &tg.MessagesStickerSet{
				Set: tg.StickerSet{ID: 3, ShortName: "CatsPack"},
				Documents: []tg.DocumentClass{&tg.Document{ID: 5, MimeType: "image/webp",
					Attributes: []tg.DocumentAttributeClass{&tg.DocumentAttributeSticker{Alt: "😺"}}}},
			}
		case *tg.MessagesSendMessageRequest:
			reply("text", req.ScheduleDate, req.RandomID)
		case *tg.MessagesSendMediaRequest:
			reply("media", req.ScheduleDate, req.RandomID)
		case *tg.MessagesSendMultiMediaRequest:
			var randoms []int64
			for _, m := range req.MultiMedia {
				randoms = append(randoms, m.RandomID)
			}
			reply("album", req.ScheduleDate, randoms...)
		default:
			return fmt.Errorf("unexpected RPC %T", in)
		}
		return nil
	}))
	return c
}

// ffmpegFile — короткий синтетический ролик или трек; нет ffmpeg — пропуск.
func ffmpegFile(t *testing.T, name string, args ...string) string {
	t.Helper()
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip("нет " + tool)
		}
	}
	path := filepath.Join(t.TempDir(), name)
	if out, err := exec.Command("ffmpeg", append(append([]string{"-v", "error"}, args...), path)...).CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg: %v\n%s", err, out)
	}
	return path
}

// ScheduleAt — ровно в schedule_date каждого вида сообщений; без него даты нет.
func TestScheduleAtEveryKind(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	file := func(name string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte("synthetic"), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	files := func(list ...OutFile) func(*testing.T, *Conn, Target) error {
		return func(_ *testing.T, c *Conn, target Target) error {
			_, err := c.SendFiles(ctx, target, list, nil)
			return err
		}
	}
	for _, tc := range []struct {
		name string
		want []string // какие запросы уходят
		send func(t *testing.T, c *Conn, target Target) error
	}{
		{"текст plain", []string{"text"}, func(_ *testing.T, c *Conn, target Target) error {
			_, err := c.SendMessage(ctx, target, "привет", nil, "plain")
			return err
		}},
		{"текст markdown", []string{"text"}, func(_ *testing.T, c *Conn, target Target) error {
			_, err := c.SendMessage(ctx, target, "**привет**", nil, "markdown")
			return err
		}},
		{"фото", []string{"media"}, files(OutFile{Path: file("a.jpg"), Photo: true})},
		{"альбом фото", []string{"album"}, files(OutFile{Path: file("b.jpg"), Photo: true}, OutFile{Path: file("c.jpg"), Photo: true})},
		{"документ GIF", []string{"media"}, files(OutFile{Path: file("d.gif")})},
		{"альбом документов", []string{"album"}, files(OutFile{Path: file("e.txt")}, OutFile{Path: file("f.txt")})},
		{"голосовое", []string{"media"}, files(OutFile{Path: file("g.ogg")})},
		{"фото и документ", []string{"media", "media"}, files(OutFile{Path: file("h.jpg"), Photo: true}, OutFile{Path: file("i.txt")})},
		{"стикер", []string{"media"}, func(_ *testing.T, c *Conn, target Target) error {
			_, err := c.SendSticker(ctx, target, "CatsPack", 5, nil)
			return err
		}},
		{"опрос", []string{"media"}, func(_ *testing.T, c *Conn, target Target) error {
			_, err := c.SendPoll(ctx, target, PollOut{Question: "Кто?", Options: []string{"я", "ты"}}, nil)
			return err
		}},
		{"видео", []string{"media"}, func(t *testing.T, c *Conn, target Target) error {
			p := ffmpegFile(t, "v.mp4", "-f", "lavfi", "-i", "color=c=red:s=64x64:d=1", "-c:v", "mpeg4")
			_, err := c.SendFiles(ctx, target, []OutFile{{Path: p, Video: true}}, nil)
			return err
		}},
		{"аудио", []string{"media"}, func(t *testing.T, c *Conn, target Target) error {
			p := ffmpegFile(t, "a.m4a", "-f", "lavfi", "-i", "sine=d=1", "-c:a", "aac")
			_, err := c.SendFiles(ctx, target, []OutFile{{Path: p, Audio: true}}, nil)
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, at := range []time.Time{{}, time.Now().Add(48 * time.Hour)} {
				var got, want []string
				// ScheduleIn вместе с ScheduleAt: побеждает точное время
				target := Target{Kind: "user", ID: 42, Input: &tg.InputPeerUser{UserID: 42}, ScheduleAt: at}
				date := 0
				if !at.IsZero() {
					target.ScheduleIn, date = time.Minute, int(at.Unix())
				}
				for _, kind := range tc.want {
					want = append(want, fmt.Sprintf("%s %d", kind, date))
				}
				if err := tc.send(t, scheduleConn(t, &got), target); err != nil {
					t.Fatal(err)
				}
				if strings.Join(got, ", ") != strings.Join(want, ", ") {
					t.Fatalf("запросы %v, ждали %v", got, want)
				}
			}
		})
	}
}

// Назначенное время прошло, пока ждали связь или грузили файл: Telegram
// опубликовал бы сообщение сразу — запрос не уходит, сбой «до отправки».
func TestScheduleAtMissedIsNotSent(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "a.txt")
	if err := os.WriteFile(path, []byte("synthetic"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, left := range []time.Duration{-time.Hour, 5 * time.Second} {
		var got []string
		c := scheduleConn(t, &got)
		target := Target{Kind: "user", ID: 42, ScheduleAt: time.Now().Add(left)}
		for _, format := range []string{"plain", "markdown"} {
			if _, err := c.SendMessage(ctx, target, "привет", nil, format); !BeforeSend(err) {
				t.Fatalf("текст %s, осталось %v: %v", format, left, err)
			}
		}
		if _, err := c.SendFiles(ctx, target, []OutFile{{Path: path}}, nil); !BeforeSend(err) {
			t.Fatalf("файл, осталось %v: %v", left, err)
		}
		if len(got) != 0 {
			t.Fatalf("ушло в Telegram: %v", got)
		}
	}
}

// Повтор gotd не должен дойти до Telegram впритык к ScheduleAt: у каждого
// отправляющего запроса крайний срок — ScheduleAt-15с; без ScheduleAt — прежний.
func TestScheduleRPCDeadline(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	file := func(name string) OutFile {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte("synthetic"), 0o600); err != nil {
			t.Fatal(err)
		}
		return OutFile{Path: path}
	}
	one, two := file("a.txt"), file("b.txt")
	at := time.Now().Add(time.Hour)
	for _, when := range []time.Time{{}, at} {
		var sends int
		var got []string
		base := scheduleConn(t, &got)
		inner := base.API
		c := &Conn{Peers: base.Peers}
		c.API = tg.NewClient(historySinceInvoker(func(ctx context.Context, in bin.Encoder, out bin.Decoder) error {
			switch in.(type) {
			case *tg.MessagesSendMessageRequest, *tg.MessagesSendMediaRequest, *tg.MessagesSendMultiMediaRequest:
				sends++
				limit, ok := ctx.Deadline()
				if ok == when.IsZero() || ok && !limit.Equal(at.Add(-15*time.Second)) {
					t.Errorf("%T: крайний срок %v (%v), ScheduleAt %v", in, limit, ok, when)
				}
			}
			return inner.Invoker().Invoke(ctx, in, out)
		}))
		target := Target{Kind: "user", ID: 42, ScheduleAt: when}
		if _, err := c.SendMessage(ctx, target, "привет", nil, "plain"); err != nil {
			t.Fatal(err)
		}
		for _, files := range [][]OutFile{{one}, {one, two}} {
			if _, err := c.SendFiles(ctx, target, files, nil); err != nil {
				t.Fatal(err)
			}
		}
		if sends != 3 {
			t.Fatalf("отправляющих запросов %d, ждали 3", sends)
		}
	}
	// вызывающий ограничил строже — его срок в силе
	short, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	capped, done := scheduleRPCContext(short, Target{ScheduleAt: at})
	defer done()
	want, _ := short.Deadline()
	if got, _ := capped.Deadline(); !got.Equal(want) {
		t.Fatalf("срок вызывающего потерян: %v, ждали %v", got, want)
	}
}

// Отложено или опубликовано — по ответу Telegram, а не по просьбе.
func TestSentScheduledFromReply(t *testing.T) {
	id := &tg.UpdateMessageID{RandomID: 1, ID: 7}
	msg := &tg.Message{ID: 7}
	updates := func(list ...tg.UpdateClass) tg.UpdatesClass { return &tg.Updates{Updates: list} }
	for _, tc := range []struct {
		name  string
		reply tg.UpdatesClass
		asked bool
		want  bool
	}{
		{"отложено", updates(id, &tg.UpdateNewScheduledMessage{Message: msg}), true, true},
		{"просили отложить, вышло сразу", updates(id, &tg.UpdateNewMessage{Message: msg}), true, false},
		{"то же в канале", updates(id, &tg.UpdateNewChannelMessage{Message: msg}), true, false},
		{"короткий ответ — уже в чате", &tg.UpdateShortSentMessage{ID: 7}, true, false},
		{"ответ молчит, просили", updates(id), true, true},
		{"ответ молчит, не просили", updates(id), false, false},
		{"обычная отправка", updates(id, &tg.UpdateNewMessage{Message: msg}), false, false},
	} {
		got, _ := sent(tc.reply, []int64{1}, tc.asked)
		if len(got) != 1 || got[0] != (Sent{ID: 7, Scheduled: tc.want}) {
			t.Errorf("%s: %+v, ждали scheduled=%v", tc.name, got, tc.want)
		}
	}
}

// Местные часы отстают от Telegram на 8 с: до ScheduleAt по локальному времени
// ещё 16 с, но на сервере Telegram уже 8 с (< ScheduleLead) — и проверка перед
// отправкой, и срок RPC должны отсечь запрос, чтобы сообщение не вышло сразу.
func TestScheduleClockSkew(t *testing.T) {
	skewMu.Lock()
	prevVal, prevAt := skewValue, skewChecked
	skewValue, skewChecked = 0, time.Time{}
	skewMu.Unlock()
	t.Cleanup(func() {
		skewMu.Lock()
		skewValue, skewChecked = prevVal, prevAt
		skewMu.Unlock()
	})
	// HTTP-проба на старте не удалась — поправка подхватывается из MTProto (tg.Config.Date).
	recordServerTime(int(time.Now().Add(8 * time.Second).Unix()))
	if off := cachedClockOffset(); off < 6*time.Second || off > 10*time.Second {
		t.Fatalf("recordServerTime не подхватил сдвиг: %v", off)
	}
	target := Target{ScheduleAt: time.Now().Add(16 * time.Second)}
	var req tg.MessagesSendMessageRequest
	err := target.schedule(&req)
	if err == nil {
		t.Fatal("schedule пропустил запрос при отстающих локальных часах")
	}
	if _, ok := err.(*PreSend); !ok {
		t.Fatalf("ждали *PreSend, получили %T: %v", err, err)
	}
	if _, set := req.GetScheduleDate(); set {
		t.Fatal("schedule_date не должен ставиться при отказе")
	}
	rctx, cancel := scheduleRPCContext(context.Background(), target)
	defer cancel()
	if dl, ok := rctx.Deadline(); !ok || !dl.Before(time.Now()) {
		t.Fatalf("срок RPC должен учитывать поправку часов и быть уже истёкшим: deadline=%v ok=%v", dl, ok)
	}
	if rctx.Err() != context.DeadlineExceeded {
		t.Fatalf("контекст RPC должен быть истёкшим, получили %v", rctx.Err())
	}
}
