package tgc

import (
	"cmp"
	"slices"
	"strings"
	"unicode/utf16"

	"github.com/gotd/td/tg"
)

type textLink struct {
	off, end int
	url      string
}

func splitsSurrogate(u []uint16, idx int) bool {
	if idx <= 0 || idx >= len(u) {
		return false
	}
	return u[idx-1] >= 0xD800 && u[idx-1] <= 0xDBFF && u[idx] >= 0xDC00 && u[idx] <= 0xDFFF
}

func escapeMarkdownURL(raw string) string {
	if !strings.ContainsAny(raw, "()") {
		return raw
	}
	r := strings.NewReplacer("(", "%28", ")", "%29")
	return r.Replace(raw)
}

// applyTextURLs встраивает скрытые гиперссылки MessageEntityTextURL из
// сущностей обычного сообщения в текст в виде Markdown [якорь](url), как это
// делает richtext.ToMarkdown для rich-сообщений. Смещения и длины сущностей
// Telegram задаёт в кодовых единицах UTF-16.
func applyTextURLs(text string, entities []tg.MessageEntityClass) string {
	if text == "" || len(entities) == 0 {
		return text
	}
	var links []textLink
	var u []uint16
	for _, e := range entities {
		tu, ok := e.(*tg.MessageEntityTextURL)
		if !ok || tu.URL == "" || tu.Offset < 0 || tu.Length <= 0 {
			continue
		}
		if u == nil {
			u = utf16.Encode([]rune(text))
		}
		end := tu.Offset + tu.Length
		if end > len(u) || splitsSurrogate(u, tu.Offset) || splitsSurrogate(u, end) {
			continue
		}
		links = append(links, textLink{off: tu.Offset, end: end, url: tu.URL})
	}
	if len(links) == 0 {
		return text
	}
	slices.SortFunc(links, func(a, b textLink) int {
		if c := cmp.Compare(a.off, b.off); c != 0 {
			return c
		}
		return cmp.Compare(b.end, a.end)
	})
	var b strings.Builder
	b.Grow(len(text) + len(links)*32)
	pos := 0
	for _, l := range links {
		if l.off < pos {
			continue // перекрывается с предыдущей ссылкой
		}
		if l.off > pos {
			b.WriteString(string(utf16.Decode(u[pos:l.off])))
		}
		anchor := string(utf16.Decode(u[l.off:l.end]))
		if strings.TrimSpace(anchor) == l.url {
			b.WriteString(anchor)
		} else {
			b.WriteByte('[')
			b.WriteString(anchor)
			b.WriteString("](")
			b.WriteString(escapeMarkdownURL(l.url))
			b.WriteByte(')')
		}
		pos = l.end
	}
	if pos < len(u) {
		b.WriteString(string(utf16.Decode(u[pos:])))
	}
	return b.String()
}
