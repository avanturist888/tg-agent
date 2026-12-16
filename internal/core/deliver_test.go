package core

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/gotd/td/tg"

	"tgagent/internal/omap"
	"tgagent/internal/outbox"
	"tgagent/internal/tgc"
)

type fakeSender struct {
	sent, edited, deleted, files int
	polls                        []tgc.PollOut
	filesErr                     error // SendFiles: ушло filesOK файлов, дальше эта ошибка
	filesOK                      int
	fileArgs                     []tgc.OutFile
	lastTarget                   tgc.Target
	msg                          tg.MessageClass
	msgErr                       error
	delErr                       error
	msgSendErr                   error // SendMessage: ответа нет
	publishNow                   bool  // Telegram не отложил, а опубликовал сразу
	filesNow                     bool  // то же, но только файлы
}

// reply — ответ отправки: просили отложить — стоит в отложенных.
func (f *fakeSender) reply(target tgc.Target, id int, format string) *omap.Map {
	out := omap.New().Set("message_id", id).Set("format", format)
	if f.queued(target) {
		out.Set("scheduled", true)
	}
	return out
}

func (f *fakeSender) queued(target tgc.Target) bool {
	return (target.ScheduleIn > 0 || !target.ScheduleAt.IsZero()) && !f.publishNow
}

func (f *fakeSender) SendMessage(_ context.Context, target tgc.Target, _ string, _ *int64, format string) (*omap.Map, error) {
	f.sent++
	f.lastTarget = target
	if f.msgSendErr != nil {
		return nil, f.msgSendErr
	}
	return f.reply(target, 3606036, "rich_"+format), nil
}

func (f *fakeSender) EditMessage(_ context.Context, target tgc.Target, id int, _, format string) (*omap.Map, error) {
	f.edited++
	f.lastTarget = target
	return omap.New().Set("message_id", id).Set("edited", true).Set("format", format), nil
}

func (f *fakeSender) SendPoll(_ context.Context, target tgc.Target, p tgc.PollOut, _ *int64) (*omap.Map, error) {
	f.polls = append(f.polls, p)
	f.lastTarget = target
	return f.reply(target, 900, "poll"), nil
}

func (f *fakeSender) SendVote(_ context.Context, target tgc.Target, msgID int, _ []int) (*omap.Map, error) {
	f.lastTarget = target
	return omap.New().Set("message_id", msgID).Set("format", "vote"), nil
}

func (f *fakeSender) SendSticker(_ context.Context, target tgc.Target, _ string, _ int64, _ *int64) (*omap.Map, error) {
	f.lastTarget = target
	return f.reply(target, 901, "sticker"), nil
}

func (f *fakeSender) Message(_ context.Context, target tgc.Target, id int) (tg.MessageClass, *tgc.Batch, error) {
	f.lastTarget = target
	if f.msgErr != nil {
		return nil, nil, f.msgErr
	}
	if f.msg != nil {
		return f.msg, nil, nil
	}
	return &tg.Message{ID: id, Out: true, Message: "old"}, nil, nil
}

func (f *fakeSender) DeleteMessages(_ context.Context, target tgc.Target, _ []int) error {
	f.deleted++
	f.lastTarget = target
	return f.delErr
}

func (f *fakeSender) SendFiles(_ context.Context, target tgc.Target, files []tgc.OutFile, _ *int64) ([]tgc.Sent, error) {
	f.files++
	f.fileArgs = append(f.fileArgs, files...)
	f.lastTarget = target
	ids := make([]tgc.Sent, len(files))
	for i := range ids {
		ids[i] = tgc.Sent{ID: 500 + i, Scheduled: f.queued(target) && !f.filesNow}
	}
	if f.filesErr != nil {
		return ids[:f.filesOK], f.filesErr
	}
	return ids, nil
}

func TestSendDraftPreservesFileKinds(t *testing.T) {
	f := &fakeSender{}
	d := &outbox.Draft{Files: []outbox.FileSnap{
		{Path: "photo.jpg", Kind: outbox.KindPhoto},
		{Path: "chapter.mp3", Kind: outbox.KindAudio},
		{Path: "forced.mp3"},
	}}
	if _, err := sendDraft(context.Background(), f, tgc.Target{}, d); err != nil {
		t.Fatal(err)
	}
	if len(f.fileArgs) != 3 || !f.fileArgs[0].Photo || f.fileArgs[0].Audio || !f.fileArgs[1].Audio || f.fileArgs[1].Photo || f.fileArgs[2].Photo || f.fileArgs[2].Audio {
		t.Fatalf("file kinds lost: %+v", f.fileArgs)
	}
	if sentAs(d.Files[0]) != "photo" || sentAs(d.Files[1]) != "audio" || sentAs(d.Files[2]) != "document" {
		t.Fatal("reported file kinds differ from sending kinds")
	}
}

// Текст или часть файлов ушли, дальше сбой: отказ окончательный — повтор
// задвоил бы ушедшее. Ничего не ушло — обычный сбой, его можно повторить.
func TestSendDraftPartialIsFinal(t *testing.T) {
	ctx := context.Background()
	files := []outbox.FileSnap{{Path: "a.txt", Name: "a.txt"}, {Path: "b.txt", Name: "b.txt"}}
	var d *Denied
	for _, c := range []struct {
		name    string
		draft   outbox.Draft
		ok      int
		partial bool
	}{
		{"текст ушёл", outbox.Draft{Text: "раз", Files: files}, 0, true},
		{"файл ушёл", outbox.Draft{Files: files}, 1, true},
		{"ничего не ушло", outbox.Draft{Files: files}, 0, false},
	} {
		_, err := sendDraft(ctx, &fakeSender{filesErr: errors.New("upload failed"), filesOK: c.ok}, tgc.Target{}, &c.draft)
		if err == nil || errors.As(err, &d) != c.partial {
			t.Errorf("%s: %v", c.name, err)
		}
	}
}

// Файл не загрузился до отправляющего запроса, а до него ничего не ушло —
// сбой остаётся «до отправки» (PreSend): deliverTelegram отдаст его как
// NotSent, и попытка повторится.
func TestSendDraftPreSendKept(t *testing.T) {
	d := outbox.Draft{Files: []outbox.FileSnap{{Path: "a.txt", Name: "a.txt"}}}
	_, err := sendDraft(context.Background(), &fakeSender{filesErr: &tgc.PreSend{Err: errors.New("upload failed")}}, tgc.Target{}, &d)
	var dn *Denied
	if !tgc.BeforeSend(err) || errors.As(err, &dn) {
		t.Fatalf("сбой загрузки: %v", err)
	}
}

// Ответ отправки — с настоящим message_id: без него tg_wait_approval отдаёт 0,
// а tg_edit_message не находит своё сообщение (так было 27.10–02.11).
func TestSendDraftKeepsMessageID(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name string
		d    outbox.Draft
		want int64
	}{
		{"текст", outbox.Draft{Text: "привет", Fmt: "markdown"}, 3606036},
		{"текст и файл", outbox.Draft{Text: "привет", Files: []outbox.FileSnap{{Path: "a.txt"}}}, 3606036},
		{"только файлы", outbox.Draft{Files: []outbox.FileSnap{{Path: "a.txt"}, {Path: "b.txt"}}}, 500},
		{"правка", outbox.Draft{Text: "стало", EditOf: 77, EditPeer: 10}, 77},
		{"удаление", outbox.Draft{DeleteOf: 88, DeleteOld: "старое", DeletePeer: 10}, 88},
		{"голос", outbox.Draft{Vote: &outbox.VoteSpec{MessageID: 41, Options: []int{0}}}, 41},
		{"опрос", outbox.Draft{Poll: &outbox.PollSpec{Question: "Кто идёт?", Options: []string{"я", "не я"}}}, 900},
	}
	for _, c := range cases {
		r, err := sendDraft(ctx, &fakeSender{}, tgc.Target{Kind: "user", ID: 10}, &c.d)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		mid, _ := r.Get("message_id")
		if got := toInt64(mid); got != c.want {
			t.Errorf("%s: message_id %d, ждали %d", c.name, got, c.want)
		}
	}
}

func TestSendDraftSchedulesSelf(t *testing.T) {
	for _, tc := range []struct {
		name   string
		target tgc.Target
		draft  outbox.Draft
		want   time.Duration
	}{
		{"Избранное", tgc.Target{Kind: "self"}, outbox.Draft{Text: "привет"}, time.Minute},
		{"обычный чат", tgc.Target{Kind: "user"}, outbox.Draft{Text: "привет"}, 0},
		{"правка в Избранном", tgc.Target{Kind: "self", ID: 1}, outbox.Draft{Text: "стало", EditOf: 77, EditPeer: 1}, 0},
		{"удаление в Избранном", tgc.Target{Kind: "self", ID: 1}, outbox.Draft{DeleteOf: 88, DeleteOld: "старое", DeletePeer: 1}, 0},
		{"файлы в Избранном", tgc.Target{Kind: "self"}, outbox.Draft{Files: []outbox.FileSnap{{Path: "a.txt"}}}, time.Minute},
		{"опрос в Избранном", tgc.Target{Kind: "self"}, outbox.Draft{Poll: &outbox.PollSpec{Question: "Кто?", Options: []string{"я"}}}, time.Minute},
		{"голос в Избранном", tgc.Target{Kind: "self"}, outbox.Draft{Vote: &outbox.VoteSpec{MessageID: 41, Options: []int{0}}}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeSender{}
			if _, err := sendDraft(context.Background(), f, tc.target, &tc.draft); err != nil {
				t.Fatal(err)
			}
			if f.lastTarget.ScheduleIn != tc.want {
				t.Fatalf("ScheduleIn = %v, ждали %v", f.lastTarget.ScheduleIn, tc.want)
			}
		})
	}
}
