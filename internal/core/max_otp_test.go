package core

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

	"tgagent/internal/maxc"
)

func resetMaxOTPCache() {
	maxOTPCache.Lock()
	maxOTPCache.vals = nil
	maxOTPCache.ring = nil
	maxOTPCache.pos = 0
	maxOTPCache.Unlock()
}

func otpTestMessage(id int64, payload string) maxc.Message {
	return maxc.Message{
		ID:     id,
		Time:   1700000000000,
		Sender: maxc.VerificationCodesBotID,
		Text:   "Нажмите кнопку, чтобы посмотреть код",
		Attaches: []map[string]any{
			{
				"type": "INLINE_KEYBOARD",
				"keyboard": map[string]any{
					"buttons": []any{
						[]any{
							map[string]any{
								"type":      "OPEN_APP",
								"webApp":    maxc.VerificationCodesWebApp,
								"contactId": maxc.VerificationCodesBotID,
								"payload":   payload,
							},
						},
					},
				},
			},
		},
	}
}

func TestMaxResolveOTPErrorsAndAudit(t *testing.T) {
	s, _ := maxEnv(t)
	resetMaxOTPCache()
	t.Cleanup(resetMaxOTPCache)

	maxRT.Lock()
	oldFP := maxRT.otpFP
	oldNames := maxRT.names
	maxRT.names = map[int64]string{maxc.VerificationCodesBotID: "Коды подтверждения"}
	maxRT.Unlock()
	t.Cleanup(func() {
		maxRT.Lock()
		maxRT.otpFP = oldFP
		maxRT.names = oldNames
		maxRT.Unlock()
	})

	oldFn := maxResolveOTPFn
	t.Cleanup(func() { maxResolveOTPFn = oldFn })

	const secretFP = "fp-super-secret-device-id"
	const startParam = "v2secretStartParam-sig"

	// 1. Обычное сообщение без OTP-кнопки — без ошибки и без аудита.
	plain := maxc.Message{ID: 1, Time: 1700000000000, Sender: maxc.VerificationCodesBotID, Text: "обычный текст"}
	item := maxMessageItem(context.Background(), s, &maxc.Conn{}, 299060099, plain)
	raw, err := json.Marshal(item)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "otp_error") {
		t.Fatalf("неожиданный otp_error для обычного сообщения: %s", raw)
	}

	// 2. Нет otp_fingerprint — ошибка в ответе и max_otp_failed в аудите.
	maxRT.Lock()
	maxRT.otpFP = ""
	maxRT.Unlock()
	msgNoFP := otpTestMessage(10, startParam)
	item = maxMessageItem(context.Background(), s, &maxc.Conn{}, 299060099, msgNoFP)
	raw, err = json.Marshal(item)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"otp_error":"нет otp_fingerprint`) {
		t.Fatalf("ожидался otp_error при пустом fingerprint, получено: %s", raw)
	}

	// 3. Ошибка ResolveOTP (с попыткой утечки fp и startParam) — санитизируется,
	// пишется в аудит без секретов, НЕ кэшируется.
	maxRT.Lock()
	maxRT.otpFP = secretFP
	maxRT.Unlock()
	calls := 0
	maxResolveOTPFn = func(_ context.Context, _ *maxc.Conn, _, _ int64, _, _ string) (string, error) {
		calls++
		if calls == 1 {
			return "", errors.New("maxc: otp/app/data HTTP 403 fp=" + secretFP + " sp=" + startParam)
		}
		return "Код входа: 482910", nil
	}

	msgFail := otpTestMessage(20, startParam)
	item = maxMessageItem(context.Background(), s, &maxc.Conn{}, 299060099, msgFail)
	raw, err = json.Marshal(item)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"otp_error":"maxc: otp/app/data HTTP 403 fp=*** sp=***"`) {
		t.Fatalf("ошибка не санитизирована в ответе: %s", raw)
	}
	if strings.Contains(string(raw), secretFP) || strings.Contains(string(raw), startParam) {
		t.Fatalf("утечка секрета в ответе агенту: %s", raw)
	}

	// Повторный вызов для того же msg_id: сбой не был закэширован — теперь успех и кэш.
	item = maxMessageItem(context.Background(), s, &maxc.Conn{}, 299060099, msgFail)
	raw, err = json.Marshal(item)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"text":"Код входа: 482910"`) || strings.Contains(string(raw), "otp_error") {
		t.Fatalf("ожидался раскрытый код без otp_error, получено: %s", raw)
	}
	// Третий вызов берёт из кэша, не дёргая maxResolveOTPFn.
	_ = maxMessageItem(context.Background(), s, &maxc.Conn{}, 299060099, msgFail)
	if calls != 2 {
		t.Fatalf("ожидалось 2 вызова maxResolveOTPFn (сбой + успех, затем кэш), было %d", calls)
	}

	// 4. Пустой ответ без ошибки — тоже фиксируется как otp_error и в аудите.
	maxResolveOTPFn = func(_ context.Context, _ *maxc.Conn, _, _ int64, _, _ string) (string, error) {
		return "   ", nil
	}
	msgEmpty := otpTestMessage(30, startParam)
	item = maxMessageItem(context.Background(), s, &maxc.Conn{}, 299060099, msgEmpty)
	raw, err = json.Marshal(item)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"otp_error":"пустой ответ мини-приложения кода"`) {
		t.Fatalf("ожидался otp_error при пустом ответе, получено: %s", raw)
	}

	// Проверяем аудит: есть записи max_otp_failed, нет секретов и самого OTP-кода.
	auditBytes, err := os.ReadFile(s.AuditPath())
	if err != nil {
		t.Fatalf("не удалось прочитать аудит: %v", err)
	}
	auditText := string(auditBytes)
	if got := strings.Count(auditText, `"action":"max_otp_failed"`); got != 3 {
		t.Fatalf("ожидалось 3 записи max_otp_failed в аудите, получено %d:\n%s", got, auditText)
	}
	for _, forbidden := range []string{secretFP, startParam, "482910"} {
		if strings.Contains(auditText, forbidden) {
			t.Fatalf("в аудит попало запрещённое значение %q:\n%s", forbidden, auditText)
		}
	}
}

func TestMaxForwardNotifyLogsOTPFailedWhenClientNil(t *testing.T) {
	s, _, _ := maxNotifyTestEnv(t, "all")
	resetMaxOTPCache()
	t.Cleanup(resetMaxOTPCache)

	maxRT.Lock()
	oldFP := maxRT.otpFP
	oldClient := maxRT.client
	maxRT.otpFP = "fp-notify-secret"
	maxRT.client = nil
	maxRT.Unlock()
	t.Cleanup(func() {
		maxRT.Lock()
		maxRT.otpFP = oldFP
		maxRT.client = oldClient
		maxRT.Unlock()
	})

	msg := otpTestMessage(99, "v2notifyPayload-sig")
	maxForwardNotify(s, maxc.Event{Kind: maxc.EventNew, ChatID: 700, Message: &msg})

	auditBytes, err := os.ReadFile(s.AuditPath())
	if err != nil {
		t.Fatalf("не удалось прочитать аудит: %v", err)
	}
	auditText := string(auditBytes)
	if !strings.Contains(auditText, `"action":"max_otp_failed"`) {
		t.Fatalf("ожидалась запись max_otp_failed при client==nil, получено:\n%s", auditText)
	}
	if strings.Contains(auditText, "fp-notify-secret") || strings.Contains(auditText, "v2notifyPayload-sig") {
		t.Fatalf("утечка секрета в аудит:\n%s", auditText)
	}
}

func TestSanitizeInspectValue(t *testing.T) {
	in := []any{
		map[string]any{
			"_type":       "PHOTO",
			"baseUrl":     "https://cdn.example/secret-photo.jpg",
			"photoToken":  "tok-12345",
			"previewData": []byte("PREVIEW-IMAGE-BYTES"),
			"width":       800,
		},
		map[string]any{
			"_type": "INLINE_KEYBOARD",
			"keyboard": map[string]any{
				"buttons": []any{[]any{map[string]any{
					"type":      "OPEN_APP",
					"text":      "Посмотреть код",
					"webApp":    "verificationcodes_bot",
					"contactId": int64(5267903),
					"payload":   map[string]any{"code": "4821"},
				}}},
			},
		},
		map[string]any{
			"_type":       "SHARE",
			"title":       "Код входа 123456",
			"description": "Никому не говорите",
		},
		map[string]any{
			"_type":    "CONTACT",
			"name":     "Иван",
			"phone":    int64(79991234567),
			"photoUrl": "https://a.b/c",
		},
	}
	raw, err := json.Marshal(sanitizeInspectValue("", in))
	if err != nil {
		t.Fatal(err)
	}
	s := string(raw)
	for _, secret := range []string{
		"secret-photo.jpg", "tok-12345", "PREVIEW-IMAGE-BYTES", "UFJFVklFVy",
		"Посмотреть код", "4821", "123456", "Никому не говорите", "Иван", "79991234567", "https://a.b/c",
	} {
		if strings.Contains(s, secret) {
			t.Fatalf("утечка %q в sanitizeInspectValue: %s", secret, s)
		}
	}
	for _, want := range []string{`"_type":"PHOTO"`, `"width":800`, `"_type":"INLINE_KEYBOARD"`, `"type":"OPEN_APP"`, `"webApp":"verificationcodes_bot"`, `"contactId":5267903`} {
		if !strings.Contains(s, want) {
			t.Fatalf("потеряны структурные метаданные %s: %s", want, s)
		}
	}
}
