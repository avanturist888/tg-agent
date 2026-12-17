package tgc

import (
	"strings"
	"testing"
	"unicode/utf16"

	"github.com/gotd/td/tg"
)

func utf16Span(t *testing.T, text, sub string) (off, length int) {
	t.Helper()
	idx := strings.Index(text, sub)
	if idx < 0 {
		t.Fatalf("подстрока %q не найдена в %q", sub, text)
	}
	off = len(utf16.Encode([]rune(text[:idx])))
	length = len(utf16.Encode([]rune(sub)))
	return off, length
}

func TestApplyTextURLs(t *testing.T) {
	// Эмодзи (суррогатная пара UTF-16) + несколько ссылок (не по порядку) +
	// ссылка, где якорь совпадает с URL + перекрывающаяся ссылка.
	text := "🔥 лид · задача · https://same.example"
	lo, ln := utf16Span(t, text, "лид")
	zo, zn := utf16Span(t, text, "задача")
	so, sn := utf16Span(t, text, "https://same.example")

	ents := []tg.MessageEntityClass{
		&tg.MessageEntityTextURL{Offset: zo, Length: zn, URL: "https://crm.test/task(2)/view"},
		&tg.MessageEntityTextURL{Offset: lo, Length: ln, URL: "https://crm.test/lead/1"},
		&tg.MessageEntityTextURL{Offset: lo + 1, Length: 1, URL: "https://overlap.test"},
		&tg.MessageEntityTextURL{Offset: 1, Length: 1, URL: "https://split-surrogate.test"}, // режет 🔥 пополам — пропуск
		&tg.MessageEntityTextURL{Offset: so, Length: sn, URL: "https://same.example"},
		&tg.MessageEntityTextURL{Offset: 999, Length: 5, URL: "https://oob.test"},
		&tg.MessageEntityBold{Offset: 0, Length: 2},
	}
	got := applyTextURLs(text, ents)
	want := "🔥 [лид](https://crm.test/lead/1) · [задача](https://crm.test/task%282%29/view) · https://same.example"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestSerializePreservesTextURLsWithLinkPreview(t *testing.T) {
	c := &Conn{Peers: &PeerCache{data: newPeerData()}}
	text := "1) лид · задача — перезвонить\n2) контакт · задача — ждём"
	l1o, l1n := utf16Span(t, text, "лид")
	z1o, z1n := utf16Span(t, text, "задача")
	k2o, k2n := utf16Span(t, text, "контакт")
	secondLine := strings.Index(text, "\n") + 1
	z2RelOff := strings.Index(text[secondLine:], "задача")
	z2o := len(utf16.Encode([]rune(text[:secondLine+z2RelOff])))
	z2n := len(utf16.Encode([]rune("задача")))

	m := &tg.Message{
		ID:      3631818,
		Date:    1_700_000_000,
		PeerID:  &tg.PeerUser{UserID: 42},
		Message: text,
		Media:   &tg.MessageMediaWebPage{Webpage: &tg.WebPage{URL: "https://crm.test/lead/10"}},
		Entities: []tg.MessageEntityClass{
			&tg.MessageEntityTextURL{Offset: l1o, Length: l1n, URL: "https://crm.test/lead/10"},
			&tg.MessageEntityTextURL{Offset: z1o, Length: z1n, URL: "https://crm.test/task/11"},
			&tg.MessageEntityTextURL{Offset: k2o, Length: k2n, URL: "https://crm.test/contact/20"},
			&tg.MessageEntityTextURL{Offset: z2o, Length: z2n, URL: "https://crm.test/task/21"},
		},
	}
	out := c.SerializeWithSpoilers(m, &Batch{}, nil)
	gotText, _ := out.Get("text")
	want := "1) [лид](https://crm.test/lead/10) · [задача](https://crm.test/task/11) — перезвонить\n" +
		"2) [контакт](https://crm.test/contact/20) · [задача](https://crm.test/task/21) — ждём"
	if gotText != want {
		t.Fatalf("text = %q, want %q", gotText, want)
	}
	if media, _ := out.Get("media"); media != "link_preview" {
		t.Fatalf("media = %v, want link_preview", media)
	}
}

func TestSerializeTextURLsRespectSpoilers(t *testing.T) {
	c := &Conn{Peers: &PeerCache{data: newPeerData()}}
	text := "до лид1 секрет лид2 после"
	o1, n1 := utf16Span(t, text, "лид1")
	so, sn := utf16Span(t, text, "секрет")
	o2, n2 := utf16Span(t, text, "лид2")

	m := &tg.Message{
		ID:      100,
		Date:    1_700_000_000,
		PeerID:  &tg.PeerUser{UserID: 42},
		Message: text,
		Entities: []tg.MessageEntityClass{
			&tg.MessageEntityTextURL{Offset: o1, Length: n1, URL: "https://ok.test/1"},
			&tg.MessageEntitySpoiler{Offset: so, Length: sn},
			&tg.MessageEntityTextURL{Offset: so, Length: sn, URL: "https://secret.test/leak"},
			&tg.MessageEntityTextURL{Offset: o2, Length: n2, URL: "https://ok.test/2"},
		},
	}

	hidden := c.SerializeWithSpoilers(m, &Batch{}, nil)
	gotHidden, _ := hidden.Get("text")
	gotHiddenStr, _ := gotHidden.(string)
	if strings.Contains(gotHiddenStr, "secret.test") || strings.Contains(gotHiddenStr, "секрет") {
		t.Fatalf("URL или текст под спойлером утекли: %q", gotHiddenStr)
	}
	wantHidden := "до [лид1](https://ok.test/1) " + SpoilerMask + " [лид2](https://ok.test/2) после"
	if gotHiddenStr != wantHidden {
		t.Fatalf("hidden text = %q, want %q", gotHiddenStr, wantHidden)
	}

	revealed := c.SerializeWithSpoilers(m, &Batch{}, func(tg.MessageClass) bool { return true })
	gotRev, _ := revealed.Get("text")
	wantRev := "до [лид1](https://ok.test/1) [секрет](https://secret.test/leak) [лид2](https://ok.test/2) после"
	if gotRev != wantRev {
		t.Fatalf("revealed text = %q, want %q", gotRev, wantRev)
	}
}
