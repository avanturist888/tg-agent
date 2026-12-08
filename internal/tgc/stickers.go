package tgc

import (
	"bytes"
	"context"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/gotd/td/tg"

	"tgagent/internal/omap"
)

func stickerFormat(d *tg.Document) string {
	switch d.MimeType {
	case "application/x-tgsticker":
		return "animated"
	case "video/webm":
		return "video"
	}
	for _, a := range d.Attributes {
		switch a.(type) {
		case *tg.DocumentAttributeAnimated:
			return "animated"
		case *tg.DocumentAttributeVideo:
			return "video"
		}
	}
	return "static"
}

func stickerAlt(d *tg.Document) (alt string, isEmoji bool) {
	for _, a := range d.Attributes {
		switch v := a.(type) {
		case *tg.DocumentAttributeCustomEmoji:
			return v.Alt, true
		case *tg.DocumentAttributeSticker:
			return v.Alt, false
		}
	}
	return "", false
}

func detectImageFormat(data []byte) string {
	switch {
	case len(data) >= 12 && bytes.Equal(data[:4], []byte("RIFF")) && bytes.Equal(data[8:12], []byte("WEBP")):
		return "webp"
	case len(data) >= 8 && bytes.Equal(data[:8], []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}):
		return "png"
	case len(data) >= 4 && (bytes.Equal(data[:4], []byte("GIF8"))):
		return "gif"
	default:
		return "jpeg"
	}
}

// ListStickerPacks — установленные паки кастомных эмодзи (emoji=true) или стикеров (emoji=false).
func (c *Conn) ListStickerPacks(ctx context.Context, emoji bool, query string, limit int) (*omap.Map, error) {
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	var (
		res tg.MessagesAllStickersClass
		err error
	)
	if emoji {
		res, err = c.API.MessagesGetEmojiStickers(ctx, 0)
	} else {
		res, err = c.API.MessagesGetAllStickers(ctx, 0)
	}
	if err != nil {
		return nil, err
	}
	all, ok := res.(*tg.MessagesAllStickers)
	if !ok {
		return omap.New().Set("kind", kindName(emoji)).Set("count", 0).Set("packs", []*omap.Map{}), nil
	}
	q := strings.ToLower(strings.TrimSpace(query))
	packs := make([]*omap.Map, 0, min(len(all.Sets), limit))
	total := 0
	for _, s := range all.Sets {
		if q != "" {
			if !strings.Contains(strings.ToLower(s.Title), q) && !strings.Contains(strings.ToLower(s.ShortName), q) {
				continue
			}
		}
		total++
		if len(packs) < limit {
			packs = append(packs, omap.New().
				Set("pack", s.ShortName).
				Set("title", s.Title).
				Set("count", s.Count))
		}
	}
	out := omap.New().Set("kind", kindName(emoji)).Set("count", len(packs)).Set("total", total).Set("packs", packs)
	if emoji {
		out.Set("hint", "Открой пак через pack=<имя>. Вставка в сообщение: ![🔥](tg://emoji?id=<id>), реакция: tg_react(emoji='custom:<id>').")
	} else {
		out.Set("hint", "Открой пак через pack=<имя>. Отправка стикера: tg_draft_message(chat=..., sticker='<pack>/<id>').")
	}
	return out, nil
}

func kindName(emoji bool) string {
	if emoji {
		return "emoji"
	}
	return "sticker"
}

func (c *Conn) fetchStickerSet(ctx context.Context, shortName string) (*tg.MessagesStickerSet, error) {
	shortName = strings.TrimSpace(shortName)
	if shortName == "" {
		return nil, &Bad{"Укажите short_name пака."}
	}
	res, err := c.API.MessagesGetStickerSet(ctx, &tg.MessagesGetStickerSetRequest{
		Stickerset: &tg.InputStickerSetShortName{ShortName: shortName},
		Hash:       0,
	})
	if err != nil {
		return nil, err
	}
	set, ok := res.(*tg.MessagesStickerSet)
	if !ok {
		return nil, &Bad{fmt.Sprintf("Пак «%s» не найден.", shortName)}
	}
	return set, nil
}

// GetStickerPack — содержимое пака стикеров или кастомных эмодзи по short_name.
func (c *Conn) GetStickerPack(ctx context.Context, shortName, query string, limit int) (*omap.Map, error) {
	if limit <= 0 {
		limit = 100
	}
	if limit > 200 {
		limit = 200
	}
	set, err := c.fetchStickerSet(ctx, shortName)
	if err != nil {
		return nil, err
	}
	altByID := map[int64][]string{}
	for _, p := range set.Packs {
		for _, id := range p.Documents {
			altByID[id] = append(altByID[id], p.Emoticon)
		}
	}
	q := strings.TrimSpace(query)
	qNorm := NormalizeEmoji(q)
	items := make([]*omap.Map, 0, min(len(set.Documents), limit))
	total := 0
	for _, dc := range set.Documents {
		d, ok := dc.(*tg.Document)
		if !ok {
			continue
		}
		alt, isEmoji := stickerAlt(d)
		if !set.Set.Emojis && isEmoji {
			// документ сам помечен как custom emoji
		} else if set.Set.Emojis {
			isEmoji = true
		}
		if alt == "" && len(altByID[d.ID]) > 0 {
			alt = altByID[d.ID][0]
		}
		if q != "" {
			matched := strings.Contains(alt, q) || (qNorm != "" && strings.Contains(NormalizeEmoji(alt), qNorm))
			if !matched {
				for _, e := range altByID[d.ID] {
					if strings.Contains(e, q) || (qNorm != "" && strings.Contains(NormalizeEmoji(e), qNorm)) {
						matched = true
						break
					}
				}
			}
			if !matched {
				continue
			}
		}
		total++
		if len(items) < limit {
			idStr := strconv.FormatInt(d.ID, 10)
			row := omap.New().
				Set("id", idStr).
				Set("emoji", alt).
				Set("format", stickerFormat(d))
			if isEmoji {
				disp := alt
				if disp == "" {
					disp = "⭐"
				}
				row.Set("markdown", fmt.Sprintf("![%s](tg://emoji?id=%s)", disp, idStr))
				row.Set("reaction", "custom:"+idStr)
			} else {
				row.Set("sticker", set.Set.ShortName+"/"+idStr)
			}
			items = append(items, row)
		}
	}
	return omap.New().
		Set("pack", set.Set.ShortName).
		Set("title", set.Set.Title).
		Set("kind", kindName(set.Set.Emojis)).
		Set("count", len(items)).
		Set("total", total).
		Set("items", items), nil
}

// FetchStickerPreview — скачать превью стикера или кастомного эмодзи в память.
// Если pack пуст — ищет кастомный эмодзи по docID через messages.getCustomEmojiDocuments.
func (c *Conn) FetchStickerPreview(ctx context.Context, pack string, docID int64) (*Image, error) {
	if docID <= 0 {
		return nil, &Bad{"Неверный id стикера/эмодзи."}
	}
	var doc *tg.Document
	if strings.TrimSpace(pack) != "" {
		set, err := c.fetchStickerSet(ctx, pack)
		if err != nil {
			return nil, err
		}
		for _, dc := range set.Documents {
			if d, ok := dc.(*tg.Document); ok && d.ID == docID {
				doc = d
				break
			}
		}
		if doc == nil {
			return nil, &Bad{fmt.Sprintf("В паке «%s» нет элемента с id %d.", pack, docID)}
		}
	} else {
		docs, err := c.API.MessagesGetCustomEmojiDocuments(ctx, []int64{docID})
		if err != nil {
			return nil, err
		}
		for _, dc := range docs {
			if d, ok := dc.(*tg.Document); ok && d.ID == docID {
				doc = d
				break
			}
		}
		if doc == nil {
			return nil, &Bad{fmt.Sprintf("Кастомный эмодзи %d не найден (для обычного стикера укажите ещё pack).", docID)}
		}
	}

	var buf bytes.Buffer
	reset := func() error {
		buf.Reset()
		return nil
	}
	kind := "sticker"
	alt, isEmoji := stickerAlt(doc)
	if isEmoji {
		kind = "custom_emoji"
	}
	if imageFormats[doc.MimeType] != "" && doc.Size <= MaxImageBytes {
		if err := c.download(ctx, documentLocation(doc, ""), doc.DCID, &buf, reset); err != nil {
			return nil, err
		}
	} else {
		typ, inline, _ := largestPhotoSize(doc.Thumbs)
		switch {
		case inline != nil:
			buf.Write(inline)
		case typ != "":
			if err := c.download(ctx, documentLocation(doc, typ), doc.DCID, &buf, reset); err != nil {
				return nil, err
			}
		}
	}
	if buf.Len() == 0 {
		return nil, &Bad{fmt.Sprintf("У элемента %d нет статичного превью, показать нечего.", docID)}
	}
	data := buf.Bytes()
	caption := fmt.Sprintf("%s id=%d", kind, docID)
	if alt != "" {
		caption += " emoji=" + alt
	}
	return &Image{
		Data:    data,
		Format:  detectImageFormat(data),
		Kind:    kind,
		Caption: caption,
	}, nil
}

// SendSticker — отправить стикер из пака pack по его document_id.
func (c *Conn) SendSticker(ctx context.Context, t Target, pack string, docID int64, reply *int64) (*omap.Map, error) {
	set, err := c.fetchStickerSet(ctx, pack)
	if err != nil {
		return nil, &PreSend{Err: err}
	}
	if set.Set.Emojis {
		return nil, &PreSend{Err: &Bad{fmt.Sprintf("«%s» — это пак кастомных эмодзи, а не стикеров. Вставляй их в текст как ![🔥](tg://emoji?id=%d) или в tg_react как custom:%d.", pack, docID, docID)}}
	}
	var doc *tg.Document
	for _, dc := range set.Documents {
		if d, ok := dc.(*tg.Document); ok && d.ID == docID {
			doc = d
			break
		}
	}
	if doc == nil {
		return nil, &PreSend{Err: &Bad{fmt.Sprintf("Стикер %d не найден в паке «%s».", docID, pack)}}
	}
	if _, isEmoji := stickerAlt(doc); isEmoji {
		return nil, &PreSend{Err: &Bad{fmt.Sprintf("Элемент %d — кастомный эмодзи, а не стикер.", docID)}}
	}
	req := &tg.MessagesSendMediaRequest{
		Peer:     t.Input,
		RandomID: randomID(),
		Media: &tg.InputMediaDocument{
			ID: &tg.InputDocument{
				ID:            doc.ID,
				AccessHash:    doc.AccessHash,
				FileReference: doc.FileReference,
			},
		},
	}
	if r := replyTo(reply, t.Topic); r != nil {
		req.ReplyTo = r
	}
	if t.ScheduleIn > 0 {
		req.SetScheduleDate(int(time.Now().Add(t.ScheduleIn).Unix()))
	}
	res, err := c.API.MessagesSendMedia(ctx, req)
	if err != nil {
		return nil, err
	}
	ids, date := sent(res, []int64{req.RandomID})
	if len(ids) == 0 {
		return nil, fmt.Errorf("Telegram не вернул id отправленного стикера")
	}
	var d any
	if date != 0 {
		d = isoTime(date)
	}
	return omap.New().Set("message_id", ids[0]).Set("date", d).Set("format", "sticker"), nil
}

// customEmojis — кастомные эмодзи из текста сообщения (обычного или rich).
func customEmojis(m *tg.Message) []*omap.Map { return customEmojisOf(m, false) }

// customEmojisOf — то же; hide — без эмодзи внутри спойлеров rich-блоков.
func customEmojisOf(m *tg.Message, hide bool) []*omap.Map {
	if m == nil {
		return nil
	}
	seen := map[int64]bool{}
	var out []*omap.Map
	add := func(id int64, alt string) {
		if id <= 0 || seen[id] {
			return
		}
		seen[id] = true
		out = append(out, omap.New().Set("id", strconv.FormatInt(id, 10)).Set("emoji", alt))
	}
	if len(m.Entities) > 0 && m.Message != "" {
		u16 := utf16.Encode([]rune(m.Message))
		for _, e := range m.Entities {
			ce, ok := e.(*tg.MessageEntityCustomEmoji)
			if !ok {
				continue
			}
			alt := ""
			if ce.Offset >= 0 && ce.Length > 0 && ce.Offset+ce.Length <= len(u16) {
				alt = string(utf16.Decode(u16[ce.Offset : ce.Offset+ce.Length]))
			}
			add(ce.DocumentID, alt)
		}
	}
	if rich, ok := m.GetRichMessage(); ok && len(rich.Blocks) > 0 {
		collectRichCustomEmoji(reflect.ValueOf(rich.Blocks), add, hide)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func collectRichCustomEmoji(v reflect.Value, add func(int64, string), hide bool) {
	switch v.Kind() {
	case reflect.Pointer:
		if !v.IsNil() {
			collectRichCustomEmoji(v.Elem(), add, hide)
		}
	case reflect.Interface:
		if v.IsNil() {
			return
		}
		if ce, ok := v.Interface().(*tg.TextCustomEmoji); ok {
			add(ce.DocumentID, ce.Alt)
			return
		}
		if hide && richHidden(v.Interface()) {
			return
		}
		collectRichCustomEmoji(v.Elem(), add, hide)
	case reflect.Struct:
		for i := 0; i < v.NumField(); i++ {
			if v.Type().Field(i).IsExported() {
				collectRichCustomEmoji(v.Field(i), add, hide)
			}
		}
	case reflect.Slice:
		for i := 0; i < v.Len(); i++ {
			collectRichCustomEmoji(v.Index(i), add, hide)
		}
	}
}
