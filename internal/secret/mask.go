// Package secret — секреты в тексте сообщений, которые не должны попасть
// агенту в контекст (а оттуда — в транскрипт сессии).
//
// Сейчас это токены ботов: ответ BotFather на /newbot и /revoke несёт
// действующий токен открытым текстом, а превью последнего сообщения чата
// видит любой агент, открывший tg_list_chats(with_status=true).
package secret

import (
	"regexp"
	"strings"
)

// botToken — «<id бота>:<секрет>». Хвост короче настоящего (35 символов)
// тоже прячем: превью обрезает текст и может разрезать токен. Без \b:
// в JSON перед токеном бывает «\n», и граница слова не находится.
// Секретная часть реального токена Telegram (base64url, начинается с «AA…»)
// всегда содержит заглавные ASCII-буквы; проверка на хотя бы одну A–Z
// отсекает Docker-теги и хэши вида «name-20261115:rollback-srv359-26568c12»
// без ослабления маскировки настоящих токенов.
var botToken = regexp.MustCompile(`\d{6,12}:[A-Za-z0-9_-]{12,}`)

func hasUpperASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 'A' && s[i] <= 'Z' {
			return true
		}
	}
	return false
}

// Mask заменяет секрет токена на пометку; id бота (не секрет) остаётся.
func Mask(s string) string {
	return botToken.ReplaceAllStringFunc(s, func(m string) string {
		i := strings.IndexByte(m, ':')
		if i < 0 || !hasUpperASCII(m[i+1:]) {
			return m
		}
		return m[:i] + ":[токен бота скрыт tg-agent]"
	})
}

// BotTokens — все токены ботов в тексте, по порядку.
func BotTokens(s string) []string {
	raw := botToken.FindAllString(s, -1)
	var out []string
	for _, m := range raw {
		if i := strings.IndexByte(m, ':'); i >= 0 && hasUpperASCII(m[i+1:]) {
			out = append(out, m)
		}
	}
	return out
}
