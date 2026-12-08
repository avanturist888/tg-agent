package tgc

// Спойлеры (TG-58): скрытый текст (MessageEntitySpoiler — в тексте, опросе,
// чеклисте, пунктах, добавленных в чеклист служебным сообщением,
// rich-сообщении) и фото/файлы под спойлером. Агент видит их только с
// согласия владельца кнопкой в боте (core/spoiler.go); по умолчанию — маска
// SpoilerMask, у медиа — отказ до скачивания.
//
// Интервалы сущностей Telegram — в единицах UTF-16; эмодзи вне BMP — пара
// суррогатов, и граница посреди пары раздвигается так, чтобы спрятать
// символ целиком.

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"hash"
	"html"
	"reflect"
	"slices"
	"strings"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"

	"tgagent/internal/richtext"
)

// SpoilerMask — чем агент видит каждый скрытый фрагмент.
const SpoilerMask = "[спойлер скрыт]"

// SpoilerAllow — открыл ли владелец спойлеры сообщения (nil — не открыл).
type SpoilerAllow = func(tg.MessageClass) bool

// SpoilerDenied — медиа сообщения под спойлером, а владелец его не открыл.
type SpoilerDenied struct{ ID int }

func (e *SpoilerDenied) Error() string {
	return fmt.Sprintf("Медиа сообщения %d под спойлером — его открывает только владелец (tg_request_spoiler).", e.ID)
}

func isHighSurrogate(c uint16) bool { return c >= 0xD800 && c < 0xDC00 }
func isLowSurrogate(c uint16) bool  { return c >= 0xDC00 && c < 0xE000 }

// spoilerRanges — интервалы спойлеров [начало, конец) в UTF-16 текста u:
// зажаты в его границы, не режут суррогатную пару, отсортированы, а
// пересекающиеся и смежные слиты. Пустые и неверные пропускаются.
func spoilerRanges(u []uint16, entities []tg.MessageEntityClass) [][2]int {
	var rs [][2]int
	for _, e := range entities {
		sp, ok := e.(*tg.MessageEntitySpoiler)
		if !ok || sp.Length <= 0 {
			continue
		}
		start, end := max(sp.Offset, 0), min(sp.Offset+sp.Length, len(u))
		if sp.Offset > len(u) || start >= end {
			continue
		}
		if start > 0 && isLowSurrogate(u[start]) && isHighSurrogate(u[start-1]) {
			start--
		}
		if end < len(u) && isLowSurrogate(u[end]) && isHighSurrogate(u[end-1]) {
			end++
		}
		rs = append(rs, [2]int{start, end})
	}
	slices.SortFunc(rs, func(a, b [2]int) int { return a[0] - b[0] })
	var out [][2]int
	for _, r := range rs {
		if n := len(out); n > 0 && r[0] <= out[n-1][1] {
			out[n-1][1] = max(out[n-1][1], r[1])
			continue
		}
		out = append(out, r)
	}
	return out
}

// touchesSpoiler — сущность задевает скрытый интервал.
func touchesSpoiler(e tg.MessageEntityClass, ranges [][2]int) bool {
	start, end := e.GetOffset(), e.GetOffset()+e.GetLength()
	return slices.ContainsFunc(ranges, func(r [2]int) bool { return start < r[1] && end > r[0] })
}

// maskSpoilers — текст, где каждый спойлер заменён на mask; ranges — скрытые
// интервалы исходного текста (UTF-16), kept — сущности, не задевающие
// спойлеров, со смещениями по новому тексту. Спойлеров нет — всё как было.
func maskSpoilers(text string, entities []tg.MessageEntityClass, mask string) (masked string, ranges [][2]int, kept []tg.MessageEntityClass) {
	u := utf16.Encode([]rune(text))
	ranges = spoilerRanges(u, entities)
	if len(ranges) == 0 {
		return text, nil, entities
	}
	m := utf16.Encode([]rune(mask))
	out := make([]uint16, 0, len(u))
	prev := 0
	for _, r := range ranges {
		out = append(out, u[prev:r[0]]...)
		out = append(out, m...)
		prev = r[1]
	}
	out = append(out, u[prev:]...)
	kept = []tg.MessageEntityClass{}
	for _, e := range entities {
		if _, ok := e.(*tg.MessageEntitySpoiler); ok || touchesSpoiler(e, ranges) {
			continue
		}
		off := e.GetOffset()
		for _, r := range ranges {
			if r[1] <= e.GetOffset() {
				off -= (r[1] - r[0]) - len(m)
			}
		}
		if moved := withOffset(e, off); moved != nil {
			kept = append(kept, moved)
		}
	}
	return string(utf16.Decode(out)), ranges, kept
}

// withOffset — копия сущности с другим смещением (nil — не вышло).
func withOffset(e tg.MessageEntityClass, off int) tg.MessageEntityClass {
	v := reflect.ValueOf(e)
	if v.Kind() != reflect.Pointer || v.IsNil() {
		return nil
	}
	cp := reflect.New(v.Elem().Type())
	cp.Elem().Set(v.Elem())
	f := cp.Elem().FieldByName("Offset")
	if !f.IsValid() || !f.CanSet() || f.Kind() != reflect.Int {
		return nil
	}
	f.SetInt(int64(off))
	moved, _ := cp.Interface().(tg.MessageEntityClass)
	return moved
}

// MaskTextSpoilers — текст, где каждый спойлер заменён на SpoilerMask;
// ranges — скрытые интервалы исходного текста (UTF-16), hidden — были ли.
func MaskTextSpoilers(text string, entities []tg.MessageEntityClass) (masked string, ranges [][2]int, hidden bool) {
	masked, ranges, _ = maskSpoilers(text, entities, SpoilerMask)
	return masked, ranges, len(ranges) > 0
}

// outsideSpoilers — сущности, не задевающие скрытых интервалов (смещения
// прежние — по исходному тексту). Упоминание, ссылка или кастомный эмодзи
// внутри спойлера выдали бы его.
func outsideSpoilers(entities []tg.MessageEntityClass, ranges [][2]int) []tg.MessageEntityClass {
	if len(ranges) == 0 {
		return entities
	}
	var out []tg.MessageEntityClass
	for _, e := range entities {
		if _, ok := e.(*tg.MessageEntitySpoiler); ok || touchesSpoiler(e, ranges) {
			continue
		}
		out = append(out, e)
	}
	return out
}

// textPart — текст сообщения со своими сущностями: сам текст, вопрос и
// варианты опроса, чеклист, пункты, добавленные в чеклист.
type textPart struct {
	tag, prefix string // prefix — пометка в карточке владельцу
	text        string
	entities    []tg.MessageEntityClass
}

func asMessage(m tg.MessageClass) *tg.Message {
	v, _ := m.(*tg.Message)
	return v
}

// isRich — текст сообщения живёт в rich-блоках (message пустой).
func isRich(m *tg.Message) bool {
	_, ok := m.GetRichMessage()
	return ok && m.Message == ""
}

// textParts — все тексты сообщения с сущностями (rich-блоки — отдельно).
func textParts(m tg.MessageClass) []textPart {
	var parts []textPart
	twe := func(tag, prefix string, t tg.TextWithEntities) {
		parts = append(parts, textPart{tag, prefix, t.Text, t.Entities})
	}
	switch v := m.(type) {
	case *tg.Message:
		if v == nil {
			return nil
		}
		if !isRich(v) {
			parts = append(parts, textPart{"text", "", v.Message, v.Entities})
		}
		switch media := v.Media.(type) {
		case *tg.MessageMediaPoll:
			twe("poll-question", "📊 ", media.Poll.Question)
			for i, a := range media.Poll.Answers {
				if pa, ok := a.(*tg.PollAnswer); ok {
					twe(fmt.Sprintf("poll-answer-%d", i), "— ", pa.Text)
				}
			}
			if sol, ok := media.Results.GetSolution(); ok {
				ents, _ := media.Results.GetSolutionEntities()
				parts = append(parts, textPart{"poll-solution", "💡 ", sol, ents})
			}
		case *tg.MessageMediaToDo:
			twe("todo-title", "☑️ ", media.Todo.Title)
			for _, item := range media.Todo.List {
				twe(fmt.Sprintf("todo-item-%d", item.ID), "— ", item.Title)
			}
		}
	case *tg.MessageService:
		if v == nil {
			return nil
		}
		if a, ok := v.Action.(*tg.MessageActionTodoAppendTasks); ok {
			for _, item := range a.List {
				twe(fmt.Sprintf("todo-append-%d", item.ID), "➕ ", item.Title)
			}
		}
	}
	return parts
}

func partHidden(p textPart) bool {
	return len(spoilerRanges(utf16.Encode([]rune(p.text)), p.entities)) > 0
}

// HasMediaSpoiler — фото или файл сообщения под спойлером.
func HasMediaSpoiler(m *tg.Message) bool {
	if m == nil {
		return false
	}
	switch media := m.Media.(type) {
	case *tg.MessageMediaPhoto:
		return media.Spoiler
	case *tg.MessageMediaDocument:
		return media.Spoiler
	}
	return false
}

// richSpoiler — rich-сообщение (его текст — в блоках) со спойлером.
func richSpoiler(m *tg.Message) bool {
	if !isRich(m) {
		return false
	}
	rich, _ := m.GetRichMessage()
	return richtext.HasSpoiler(rich.Blocks)
}

// HasSpoilers — в сообщении есть что прятать: спойлер в тексте, опросе,
// чеклисте, добавленных пунктах, rich-блоках или медиа под спойлером.
func HasSpoilers(m tg.MessageClass) bool {
	if slices.ContainsFunc(textParts(m), partHidden) {
		return true
	}
	v := asMessage(m)
	return v != nil && (HasMediaSpoiler(v) || richSpoiler(v))
}

// MediaHiddenBySpoiler — показать, отдать, расшифровать или назвать файл
// сообщения значило бы открыть спойлер: медиа под спойлером, а у превью
// ссылки — ещё и текст со спойлером (ссылка могла быть в нём).
func MediaHiddenBySpoiler(m *tg.Message) bool {
	if m == nil {
		return false
	}
	if HasMediaSpoiler(m) {
		return true
	}
	if webpageOf(m) == nil {
		return false
	}
	if _, _, hidden := MaskTextSpoilers(m.Message, m.Entities); hidden {
		return true
	}
	return richSpoiler(m)
}

// hashTL — объект Telegram в отпечаток целиком (все поля, TL-кодировкой).
func hashTL(h hash.Hash, tag string, e bin.Encoder) {
	var buf bin.Buffer
	if err := e.Encode(&buf); err != nil {
		fmt.Fprintf(h, "%s:error:%v\n", tag, err)
		return
	}
	fmt.Fprintf(h, "%s:%d:", tag, len(buf.Buf))
	h.Write(buf.Buf)
	h.Write([]byte{'\n'})
}

// fingerprintPart — скрытые фрагменты текста и все сущности, которые их
// задевают (адрес ссылки, id упомянутого, язык кода…).
func fingerprintPart(h hash.Hash, p textPart) {
	u := utf16.Encode([]rune(p.text))
	ranges := spoilerRanges(u, p.entities)
	for _, r := range ranges {
		frag := string(utf16.Decode(u[r[0]:r[1]]))
		fmt.Fprintf(h, "%s:%d:%d:%s\n", p.tag, r[0], len(frag), frag)
	}
	if len(ranges) == 0 {
		return
	}
	n := 0
	for _, e := range p.entities {
		if touchesSpoiler(e, ranges) {
			hashTL(h, fmt.Sprintf("%s-entity-%d", p.tag, n), e)
			n++
		}
	}
}

// SpoilerFingerprint — отпечаток спойлеров сообщения (SHA-256, hex): дата
// правки, все скрытые фрагменты с задевающими их сущностями, скрытые узлы
// rich-блоков и медиа под спойлером (у превью ссылки — адрес, фото и файл).
// Сообщение поправили — отпечаток другой, и прежнее согласие владельца на
// него не действует.
func SpoilerFingerprint(m tg.MessageClass) string {
	h := sha256.New()
	v := asMessage(m)
	edit := 0
	if v != nil {
		edit, _ = v.GetEditDate()
	}
	fmt.Fprintf(h, "edit:%d\n", edit)
	if s, ok := m.(*tg.MessageService); ok && s != nil {
		fmt.Fprintf(h, "service:%s\n", typeName(s.Action))
	}
	for _, p := range textParts(m) {
		fingerprintPart(h, p)
	}
	if v == nil {
		return hex.EncodeToString(h.Sum(nil))
	}
	if richSpoiler(v) {
		rich, _ := v.GetRichMessage()
		for i, n := range richtext.HiddenNodes(rich.Blocks) {
			hashTL(h, fmt.Sprintf("rich-%d", i), n)
		}
	}
	if MediaHiddenBySpoiler(v) {
		if wp := webpageOf(v); wp != nil {
			fmt.Fprintf(h, "webpage:%d:%d:%s\n", wp.ID, len(wp.URL), wp.URL)
		}
		if p := PhotoOf(v); p != nil {
			fmt.Fprintf(h, "media:photo:%d\n", p.ID)
		}
		if d := DocumentOf(v); d != nil {
			fmt.Fprintf(h, "media:document:%d\n", d.ID)
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

// maskTWE — текст с масками; сущности вне спойлеров — со сдвинутыми смещениями.
func maskTWE(t tg.TextWithEntities) tg.TextWithEntities {
	masked, ranges, kept := maskSpoilers(t.Text, t.Entities, SpoilerMask)
	if len(ranges) == 0 {
		return t
	}
	return tg.TextWithEntities{Text: masked, Entities: kept}
}

// hideSpoilers — копия сообщения без содержимого спойлеров для сериализации:
// сущности внутри спойлеров убраны (текст маскирует SerializeWithSpoilers —
// по нему считаются смещения), опрос и чеклист — с масками. Исходное
// сообщение не меняется.
func hideSpoilers(v *tg.Message) *tg.Message {
	cp := *v
	_, ranges, _ := MaskTextSpoilers(v.Message, v.Entities)
	cp.Entities = outsideSpoilers(v.Entities, ranges)
	switch media := v.Media.(type) {
	case *tg.MessageMediaPoll:
		mp := *media
		mp.Poll.Question = maskTWE(media.Poll.Question)
		mp.Poll.Answers = make([]tg.PollAnswerClass, len(media.Poll.Answers))
		for i, a := range media.Poll.Answers {
			if pa, ok := a.(*tg.PollAnswer); ok {
				c := *pa
				c.Text = maskTWE(pa.Text)
				a = &c
			}
			mp.Poll.Answers[i] = a
		}
		if sol, ok := media.Results.GetSolution(); ok {
			ents, _ := media.Results.GetSolutionEntities()
			if masked, ranges, kept := maskSpoilers(sol, ents, SpoilerMask); len(ranges) > 0 {
				mp.Results.Solution, mp.Results.SolutionEntities = masked, kept
			}
		}
		cp.Media = &mp
	case *tg.MessageMediaToDo:
		mt := *media
		mt.Todo.Title = maskTWE(media.Todo.Title)
		mt.Todo.List = make([]tg.TodoItem, len(media.Todo.List))
		for i, item := range media.Todo.List {
			item.Title = maskTWE(item.Title)
			mt.Todo.List[i] = item
		}
		cp.Media = &mt
	}
	return &cp
}

// hideService — копия служебного сообщения: добавленные в чеклист пункты —
// с масками.
func hideService(v *tg.MessageService) *tg.MessageService {
	cp := *v
	if a, ok := v.Action.(*tg.MessageActionTodoAppendTasks); ok {
		ca := *a
		ca.List = make([]tg.TodoItem, len(a.List))
		for i, item := range a.List {
			item.Title = maskTWE(item.Title)
			ca.List[i] = item
		}
		cp.Action = &ca
	}
	return &cp
}

// MaskMessageText — текст сообщения (и rich) без содержимого спойлеров.
func MaskMessageText(m *tg.Message) string {
	if rich, ok := m.GetRichMessage(); ok && m.Message == "" {
		s, _ := richtext.ToMarkdownMasked(rich, SpoilerMask)
		return s
	}
	s, _, _ := MaskTextSpoilers(m.Message, m.Entities)
	return s
}

// openText — только открытые фрагменты сообщения (спойлеры — разрывом
// строки, без текста маски): текст, rich-блоки, опрос, чеклист, пункты.
func openText(m tg.MessageClass) string {
	var parts []string
	if v := asMessage(m); v != nil && isRich(v) {
		rich, _ := v.GetRichMessage()
		s, _ := richtext.ToMarkdownMasked(rich, "\n")
		parts = append(parts, s)
	}
	for _, p := range textParts(m) {
		s, _, _ := maskSpoilers(p.text, p.entities, "\n")
		parts = append(parts, s)
	}
	return strings.Join(parts, "\n")
}

func foldText(s string) string { return strings.ReplaceAll(strings.ToLower(s), "ё", "е") }

// SearchVisible — все слова запроса есть в открытой части сообщения.
// Telegram ищет по полному тексту, спойлеры тоже: находка только по
// скрытому фрагменту выдала бы его (оракул поиска), такую находку прячем.
// Текст самой маски в расчёт не идёт: иначе «спойлер скрыт» находил бы
// любой спойлер.
func SearchVisible(m tg.MessageClass, query string) bool {
	text := foldText(openText(m))
	for _, w := range strings.Fields(foldText(query)) {
		if !strings.Contains(text, w) {
			return false
		}
	}
	return true
}

// segment — кусок текста для HTML-карточки: обычный или под спойлером.
type segment struct {
	text    string
	spoiler bool
}

func textSegments(text string, entities []tg.MessageEntityClass) []segment {
	u := utf16.Encode([]rune(text))
	var segs []segment
	prev := 0
	for _, r := range spoilerRanges(u, entities) {
		if r[0] > prev {
			segs = append(segs, segment{string(utf16.Decode(u[prev:r[0]])), false})
		}
		segs = append(segs, segment{string(utf16.Decode(u[r[0]:r[1]])), true})
		prev = r[1]
	}
	if prev < len(u) {
		segs = append(segs, segment{string(utf16.Decode(u[prev:])), false})
	}
	return segs
}

func richSegments(rich tg.RichMessage) []segment {
	var segs []segment
	for _, s := range richtext.Segments(rich) {
		segs = append(segs, segment{s.Text, s.Spoiler})
	}
	return segs
}

// RenderSpoilerHTML — текст для HTML-карточки владельцу: обычное
// экранировано, спойлеры — в <tg-spoiler>. Готовый HTML не длиннее maxRunes
// рун; обрезка — с «…» и без разрыва тегов и HTML-сущностей.
func RenderSpoilerHTML(text string, entities []tg.MessageEntityClass, maxRunes int) string {
	return renderSegmentsHTML(textSegments(text, entities), maxRunes)
}

func renderSegmentsHTML(segs []segment, maxRunes int) string {
	const open, close, more = "<tg-spoiler>", "</tg-spoiler>", "…"
	if maxRunes <= 0 {
		return ""
	}
	var b strings.Builder
	n := 0 // рун в b
	put := func(s string) {
		b.WriteString(s)
		n += utf8.RuneCountInString(s)
	}
	for _, sg := range segs {
		reserve := 1 // «…»
		if sg.spoiler {
			reserve += len(close)
			if n+len(open)+reserve+1 > maxRunes {
				if n+1 <= maxRunes {
					put(more)
				}
				return b.String()
			}
			put(open)
		}
		for _, r := range sg.text {
			esc := html.EscapeString(string(r))
			if n+utf8.RuneCountInString(esc)+reserve > maxRunes {
				if sg.spoiler {
					put(close)
				}
				put(more)
				return b.String()
			}
			put(esc)
		}
		if sg.spoiler {
			put(close)
		}
	}
	return b.String()
}

// SpoilerPreviewHTML — сообщение для карточки владельцу (текст или
// rich-блоки, опрос, чеклист, добавленные пункты; спойлеры — в
// <tg-spoiler>), не длиннее maxRunes рун HTML.
func SpoilerPreviewHTML(m tg.MessageClass, maxRunes int) string {
	var parts []string
	left := maxRunes
	add := func(prefix string, segs []segment) {
		if len(segs) == 0 || left <= len(prefix)+1 {
			return
		}
		h := html.EscapeString(prefix) + renderSegmentsHTML(segs, left-len(prefix)-1)
		parts = append(parts, h)
		left -= utf8.RuneCountInString(h) + 1
	}
	if v := asMessage(m); v != nil && isRich(v) {
		rich, _ := v.GetRichMessage()
		add("", richSegments(rich))
	}
	for _, p := range textParts(m) {
		add(p.prefix, textSegments(p.text, p.entities))
	}
	return strings.Join(parts, "\n")
}

// MessageDate — дата сообщения (unix), в том числе служебного.
func MessageDate(m tg.MessageClass) int { return messageDate(m) }

// SenderName — имя автора сообщения (и служебного) для карточки владельцу.
func SenderName(m tg.MessageClass, b *Batch) string {
	var (
		out        bool
		peer, from tg.PeerClass
	)
	switch v := m.(type) {
	case *tg.Message:
		out, peer, from = v.Out, v.PeerID, v.FromID
	case *tg.MessageService:
		out, peer, from = v.Out, v.PeerID, v.FromID
	default:
		return "?"
	}
	if out {
		return "ты"
	}
	id, kind := senderOf(m, peer, from, false, 0)
	if p := person(id, b, kind); p != nil {
		if name, ok := p.Get("name"); ok {
			return fmt.Sprint(name)
		}
	}
	return "?"
}
