// Package richtext — rich message (блоки Telegram) → Markdown для агента.
//
// У rich-сообщений поле message пустое, весь текст живёт в блоках. Без этого
// конвертера агент видел бы такие сообщения пустыми.
package richtext

import (
	"fmt"
	"reflect"
	"strconv"
	"strings"

	"github.com/gotd/td/tg"
)

func wrap(pattern string, inner string) string {
	if strings.TrimSpace(inner) == "" {
		return inner
	}
	return fmt.Sprintf(pattern, inner)
}

// rtext — RichText → строка с markdown-разметкой; спойлеры — между
// spoilerOpen и spoilerClose (раскрывает или прячет их reveal/mask).
func rtext(node tg.RichTextClass) string {
	switch n := node.(type) {
	case nil:
		return ""
	case *tg.TextEmpty:
		return ""
	case *tg.TextPlain:
		return n.Text
	case *tg.TextConcat:
		var b strings.Builder
		for _, t := range n.Texts {
			b.WriteString(rtext(t))
		}
		return b.String()
	case *tg.TextBold:
		return wrap("**%s**", rtext(n.Text))
	case *tg.TextItalic:
		return wrap("*%s*", rtext(n.Text))
	case *tg.TextFixed:
		return wrap("`%s`", rtext(n.Text))
	case *tg.TextStrike:
		return wrap("~~%s~~", rtext(n.Text))
	case *tg.TextMarked:
		return wrap("==%s==", rtext(n.Text))
	case *tg.TextUnderline:
		return rtext(n.Text)
	case *tg.TextSubscript:
		return rtext(n.Text)
	case *tg.TextSuperscript:
		return rtext(n.Text)
	case *tg.TextURL:
		return hideWhole(n.Text, fmt.Sprintf("[%s](%s)", rtext(n.Text), n.URL))
	case *tg.TextEmail:
		return hideWhole(n.Text, fmt.Sprintf("[%s](mailto:%s)", rtext(n.Text), n.Email))
	case *tg.TextPhone:
		return hideWhole(n.Text, fmt.Sprintf("[%s](tel:%s)", rtext(n.Text), n.Phone))
	case *tg.TextImage:
		return ""
	case *tg.TextMentionName: // упоминание человека без username — по id
		return hideWhole(n.Text, fmt.Sprintf("[%s](tg://user?id=%d)", rtext(n.Text), n.UserID))
	case *tg.TextMention:
		return hideWhole(n.Text, rtext(n.Text))
	case *tg.TextMath:
		if n.Source == "" {
			return ""
		}
		return "$" + n.Source + "$"
	case *tg.TextCustomEmoji:
		return n.Alt
	case *tg.TextSpoiler:
		// внутри спойлера своих меток нет (и чужих, подложенных в текст, —
		// тоже): закрыть маску раньше времени нечем
		return spoilerOpen + unmarked(rtext(n.Text)) + spoilerClose
	}
	// незнакомый тип из будущих слоёв: берём, что похоже на текст
	return fallbackText(node)
}

func fallbackText(node any) string {
	v := reflect.ValueOf(node)
	for v.Kind() == reflect.Pointer || v.Kind() == reflect.Interface {
		if v.IsNil() {
			return ""
		}
		v = v.Elem()
	}
	if v.Kind() != reflect.Struct {
		return ""
	}
	if f := v.FieldByName("Texts"); f.IsValid() && f.Kind() == reflect.Slice {
		var b strings.Builder
		for i := 0; i < f.Len(); i++ {
			if t, ok := f.Index(i).Interface().(tg.RichTextClass); ok {
				b.WriteString(rtext(t))
			}
		}
		return b.String()
	}
	if f := v.FieldByName("Text"); f.IsValid() {
		switch t := f.Interface().(type) {
		case tg.RichTextClass:
			return rtext(t)
		case string:
			return t
		}
	}
	if f := v.FieldByName("Source"); f.IsValid() && f.Kind() == reflect.String {
		return f.String()
	}
	return ""
}

func items(list []tg.PageListItemClass, indent string) []string {
	var lines []string
	for _, item := range list {
		switch it := item.(type) {
		case *tg.PageListItemBlocks:
			lines = append(lines, nested(it.Blocks, "-", indent)...)
		case *tg.PageListItemText:
			lines = append(lines, indent+"- "+rtext(it.Text))
		default:
			lines = append(lines, indent+"- "+fallbackText(item))
		}
	}
	return lines
}

func orderedItems(list []tg.PageListOrderedItemClass, indent string) []string {
	var lines []string
	for n, item := range list {
		num := func(s string) string {
			if s == "" {
				return strconv.Itoa(n+1) + "."
			}
			return s + "."
		}
		switch it := item.(type) {
		case *tg.PageListOrderedItemBlocks:
			lines = append(lines, nested(it.Blocks, num(it.Num), indent)...)
		case *tg.PageListOrderedItemText:
			lines = append(lines, indent+num(it.Num)+" "+rtext(it.Text))
		default:
			mark := strconv.Itoa(n+1) + "."
			v := reflect.ValueOf(item).Elem()
			if f := v.FieldByName("Num"); f.IsValid() && f.Kind() == reflect.String && f.String() != "" {
				mark = f.String() + "."
			}
			if f := v.FieldByName("Blocks"); f.IsValid() {
				if bl, ok := f.Interface().([]tg.PageBlockClass); ok {
					lines = append(lines, nested(bl, mark, indent)...)
					continue
				}
			}
			lines = append(lines, indent+mark+" "+fallbackText(item))
		}
	}
	return lines
}

func nested(bl []tg.PageBlockClass, mark, indent string) []string {
	parts := strings.Split(blocks(bl, indent+"  "), "\n")
	first := strings.TrimSpace(parts[0])
	out := []string{indent + mark + " " + first}
	return append(out, parts[1:]...)
}

func table(b *tg.PageBlockTable) string {
	var rows []string
	for i, row := range b.Rows {
		cells := make([]string, len(row.Cells))
		for j, c := range row.Cells {
			t := ""
			if c.Text != nil {
				t = rtext(c.Text)
			}
			cells[j] = strings.ReplaceAll(strings.ReplaceAll(t, "|", `\|`), "\n", " ")
		}
		rows = append(rows, "| "+strings.Join(cells, " | ")+" |")
		if i == 0 {
			rows = append(rows, "|"+strings.Repeat("---|", len(cells)))
		}
	}
	title := rtext(b.Title)
	head := ""
	if title != "" {
		head = "**" + title + "**\n"
	}
	return head + strings.Join(rows, "\n")
}

func caption(c tg.PageCaption, kind string) string {
	t := rtext(c.Text)
	if t != "" {
		return "[" + kind + ": " + t + "]"
	}
	return "[" + kind + "]"
}

// block — один блок в markdown.
func block(b tg.PageBlockClass, indent string) string {
	switch n := b.(type) {
	case *tg.PageBlockHeading1:
		return "# " + rtext(n.Text)
	case *tg.PageBlockHeading2:
		return "## " + rtext(n.Text)
	case *tg.PageBlockHeading3:
		return "### " + rtext(n.Text)
	case *tg.PageBlockHeading4:
		return "#### " + rtext(n.Text)
	case *tg.PageBlockHeading5:
		return "##### " + rtext(n.Text)
	case *tg.PageBlockHeading6:
		return "###### " + rtext(n.Text)
	case *tg.PageBlockTitle:
		return "# " + rtext(n.Text)
	case *tg.PageBlockHeader:
		return "# " + rtext(n.Text)
	case *tg.PageBlockSubtitle:
		return "## " + rtext(n.Text)
	case *tg.PageBlockSubheader:
		return "## " + rtext(n.Text)
	case *tg.PageBlockParagraph:
		return indent + rtext(n.Text)
	case *tg.PageBlockPreformatted:
		return "```" + n.Language + "\n" + rtext(n.Text) + "\n```"
	case *tg.PageBlockBlockquote:
		return quote(rtext(n.Text))
	case *tg.PageBlockPullquote:
		return quote(rtext(n.Text))
	case *tg.PageBlockDivider:
		return "---"
	case *tg.PageBlockList:
		return strings.Join(items(n.Items, indent), "\n")
	case *tg.PageBlockOrderedList:
		return strings.Join(orderedItems(n.Items, indent), "\n")
	case *tg.PageBlockTable:
		return table(n)
	case *tg.PageBlockDetails:
		return "**" + rtext(n.Title) + "**\n" + blocks(n.Blocks, indent)
	case *tg.PageBlockPhoto:
		return caption(n.Caption, "photo")
	case *tg.PageBlockVideo:
		return caption(n.Caption, "video")
	case *tg.PageBlockAudio:
		return caption(n.Caption, "audio")
	case *tg.PageBlockMath:
		if n.Source == "" {
			return ""
		}
		body := strings.ReplaceAll(n.Source, "\n", "\n"+indent)
		return indent + "$$\n" + indent + body + "\n" + indent + "$$"
	}
	// запасной путь для незнакомых блоков
	v := reflect.ValueOf(b)
	for v.Kind() == reflect.Pointer {
		if v.IsNil() {
			return ""
		}
		v = v.Elem()
	}
	name := strings.TrimPrefix(v.Type().Name(), "PageBlock")
	if v.Kind() == reflect.Struct {
		if f := v.FieldByName("Blocks"); f.IsValid() {
			if bl, ok := f.Interface().([]tg.PageBlockClass); ok {
				return blocks(bl, indent)
			}
		}
		if f := v.FieldByName("Text"); f.IsValid() {
			if t, ok := f.Interface().(tg.RichTextClass); ok {
				return indent + rtext(t)
			}
		}
	}
	return "[PageBlock" + name + "]"
}

func quote(body string) string {
	lines := strings.Split(body, "\n")
	for i, l := range lines {
		lines[i] = "> " + l
	}
	return strings.Join(lines, "\n")
}

// blocks — последовательность блоков, через пустую строку.
func blocks(list []tg.PageBlockClass, indent string) string {
	var parts []string
	for _, b := range list {
		if p := block(b, indent); strings.TrimSpace(p) != "" {
			parts = append(parts, p)
		}
	}
	return strings.Join(parts, "\n\n")
}

// ToMarkdown — rich message целиком; спойлеры — в ||…||. Лучше пометка,
// чем падение всего чтения.
func ToMarkdown(rich tg.RichMessage) string {
	return reveal(marked(rich))
}

// ToMarkdownMasked — rich message без содержимого спойлеров: каждый
// заменён на mask. hidden — спойлеры были.
func ToMarkdownMasked(rich tg.RichMessage, mask string) (out string, hidden bool) {
	return maskMarked(marked(rich), mask)
}

func marked(rich tg.RichMessage) (out string) {
	defer func() {
		if r := recover(); r != nil {
			out = fmt.Sprintf("[rich-сообщение не удалось разобрать: %v]", r)
		}
	}()
	return blocks(rich.Blocks, "")
}

// Text — RichText → строка с markdown-разметкой (спойлеры — в ||…||).
func Text(node tg.RichTextClass) string { return reveal(rtext(node)) }

// Blocks — последовательность блоков, через пустую строку.
func Blocks(list []tg.PageBlockClass, indent string) string { return reveal(blocks(list, indent)) }

// Block — один блок в markdown.
func Block(b tg.PageBlockClass, indent string) string { return reveal(block(b, indent)) }

// Метки спойлера во внутреннем выводе (символы из области частного
// использования). Подложенные в сам текст не мешают: внутри спойлера их
// вычищает rtext, а вне его лишняя метка только спрячет больше.
const (
	spoilerOpen  = "\ue000"
	spoilerClose = "\ue001"
)

func unmarked(s string) string {
	return strings.NewReplacer(spoilerOpen, "", spoilerClose, "").Replace(s)
}

func reveal(s string) string {
	return strings.NewReplacer(spoilerOpen, "||", spoilerClose, "||").Replace(s)
}

// maskMarked — спойлеры (от метки до парной) → mask; незакрытый прячется до
// конца текста.
func maskMarked(s, mask string) (string, bool) {
	if !strings.Contains(s, spoilerOpen) {
		return unmarked(s), false
	}
	var b strings.Builder
	depth := 0
	for _, r := range s {
		switch string(r) {
		case spoilerOpen:
			if depth == 0 {
				b.WriteString(mask)
			}
			depth++
		case spoilerClose:
			if depth > 0 {
				depth--
			}
		default:
			if depth == 0 {
				b.WriteRune(r)
			}
		}
	}
	return b.String(), true
}

// hideWhole — ссылка, почта, телефон или упоминание со спойлером внутри
// прячутся целиком: адрес выдал бы скрытую подпись.
func hideWhole(inner tg.RichTextClass, s string) string {
	if !HasSpoiler(inner) {
		return s
	}
	return spoilerOpen + unmarked(s) + spoilerClose
}

// HasSpoiler — в поддереве rich-текста (или блоков) есть спойлер.
func HasSpoiler(node any) bool { return len(HiddenNodes(node)) > 0 }

// HiddenNodes — узлы rich-текста, которые маска прячет целиком: спойлеры, а
// ссылка, почта, телефон или упоминание со спойлером внутри — вместе с
// адресом. По ним считается отпечаток спойлеров.
func HiddenNodes(node any) []tg.RichTextClass {
	var out []tg.RichTextClass
	collectHidden(reflect.ValueOf(node), &out)
	return out
}

func collectHidden(v reflect.Value, out *[]tg.RichTextClass) {
	switch v.Kind() {
	case reflect.Interface, reflect.Pointer:
		if v.IsNil() {
			return
		}
		switch n := v.Interface().(type) {
		case *tg.TextSpoiler:
			*out = append(*out, n)
			return
		case *tg.TextURL, *tg.TextEmail, *tg.TextPhone, *tg.TextMention, *tg.TextMentionName:
			var inner []tg.RichTextClass
			collectHidden(v.Elem(), &inner)
			if len(inner) > 0 {
				*out = append(*out, n.(tg.RichTextClass))
			}
			return
		}
		collectHidden(v.Elem(), out)
	case reflect.Struct:
		for i := 0; i < v.NumField(); i++ {
			if v.Type().Field(i).IsExported() {
				collectHidden(v.Field(i), out)
			}
		}
	case reflect.Slice:
		for i := 0; i < v.Len(); i++ {
			collectHidden(v.Index(i), out)
		}
	}
}

// Segment — кусок rich-сообщения: обычный текст или спойлер (Markdown).
type Segment struct {
	Text    string
	Spoiler bool
}

// Segments — rich message кусками: открытые и под спойлером (для HTML с
// <tg-spoiler>). Незакрытый спойлер тянется до конца текста.
func Segments(rich tg.RichMessage) []Segment {
	var (
		out   []Segment
		b     strings.Builder
		depth int
	)
	flush := func(spoiler bool) {
		if b.Len() > 0 {
			out = append(out, Segment{Text: b.String(), Spoiler: spoiler})
			b.Reset()
		}
	}
	for _, r := range marked(rich) {
		switch string(r) {
		case spoilerOpen:
			if depth == 0 {
				flush(false)
			}
			depth++
		case spoilerClose:
			if depth > 0 {
				depth--
				if depth == 0 {
					flush(true)
				}
			}
		default:
			b.WriteRune(r)
		}
	}
	flush(depth > 0)
	return out
}
