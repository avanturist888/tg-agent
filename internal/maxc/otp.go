package maxc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

const (
	// VerificationCodesBotID — бот мини-приложения «Коды подтверждения» MAX.
	VerificationCodesBotID  int64 = 5267903
	VerificationCodesWebApp       = "verificationcodes_bot"
	otpReleaseSHA                 = "76f1ba8c"
	otpBase62Alphabet             = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"
)

// otpBaseURL — базовый адрес API мини-приложения кодов подтверждения (тесты подменяют).
var otpBaseURL = "https://b2bapi.max.ru"

func mapType(m map[string]any) string {
	if t, _ := m["_type"].(string); t != "" {
		return t
	}
	t, _ := m["type"].(string)
	return t
}

// FindOTPButton — ищет в attaches кнопку OPEN_APP мини-приложения
// verificationcodes_bot («Посмотреть код») и возвращает botID + start_param.
// В сообщении может быть несколько кнопок OPEN_APP этого бота (например,
// короткая кнопка действия и кнопка «Посмотреть код» с v2-payload): предпочитаем
// кнопку, чей payload проходит DecodeOTPStartParam.
func FindOTPButton(attaches []map[string]any) (botID int64, startParam string, ok bool) {
	var fallbackCID int64
	var fallbackPayload string
	for _, a := range attaches {
		if mapType(a) != "INLINE_KEYBOARD" {
			continue
		}
		kb, _ := a["keyboard"].(map[string]any)
		if kb == nil {
			continue
		}
		rows, _ := kb["buttons"].([]any)
		for _, rowRaw := range rows {
			row, _ := rowRaw.([]any)
			for _, btnRaw := range row {
				btn, _ := btnRaw.(map[string]any)
				if btn == nil {
					continue
				}
				if mapType(btn) != "OPEN_APP" {
					continue
				}
				webApp, _ := btn["webApp"].(string)
				cid := optInt64(btn["contactId"])
				if webApp != VerificationCodesWebApp && cid != VerificationCodesBotID {
					continue
				}
				payload, _ := btn["payload"].(string)
				if payload == "" {
					continue
				}
				if cid == 0 {
					cid = VerificationCodesBotID
				}
				if _, _, _, valid := DecodeOTPStartParam(payload); valid {
					return cid, payload, true
				}
				if fallbackPayload == "" {
					fallbackCID, fallbackPayload = cid, payload
				}
			}
		}
	}
	if fallbackPayload != "" {
		return fallbackCID, fallbackPayload, true
	}
	return 0, "", false
}

// DecodeOTPStartParam — декодирует start_param формата "v2<base62>-<sig>"
// мини-приложения verificationcodes_bot и возвращает request_id и channel.
func DecodeOTPStartParam(startParam string) (requestID string, channel int, hasChannel bool, ok bool) {
	if !strings.HasPrefix(startParam, "v2") {
		return "", 0, false, false
	}
	raw, _, _ := strings.Cut(startParam[2:], "-")
	if raw == "" {
		return "", 0, false, false
	}
	decoded, err := decodeBase62(raw)
	if err != nil || len(decoded) == 0 {
		return "", 0, false, false
	}
	var payload struct {
		R string `json:"r"`
		C *int   `json:"c"`
	}
	if err := json.Unmarshal(decoded, &payload); err != nil || payload.R == "" {
		return "", 0, false, false
	}
	if payload.C != nil {
		return payload.R, *payload.C, true, true
	}
	return payload.R, 0, false, true
}

func decodeBase62(s string) ([]byte, error) {
	base := big.NewInt(62)
	val := new(big.Int)
	digit := new(big.Int)
	for i := 0; i < len(s); i++ {
		idx := strings.IndexByte(otpBase62Alphabet, s[i])
		if idx < 0 {
			return nil, fmt.Errorf("maxc: invalid base62 char %q", s[i])
		}
		val.Mul(val, base)
		val.Add(val, digit.SetInt64(int64(idx)))
	}
	b := val.Bytes()
	leading := 0
	for leading < len(s) && s[leading] == '0' {
		leading++
	}
	if leading == 0 {
		return b, nil
	}
	out := make([]byte, leading+len(b))
	copy(out[leading:], b)
	return out, nil
}

// WebAppInitData — запрашивает подписанный URL запуска мини-приложения (opcode 160).
func (c *Conn) WebAppInitData(ctx context.Context, botID, chatID int64, startParam string) (string, error) {
	req := map[string]any{"botId": botID}
	if chatID != 0 {
		req["chatId"] = chatID
	}
	if startParam != "" {
		req["startParam"] = startParam
	}
	var resp struct {
		URL string `json:"url"`
	}
	if err := c.Invoke(ctx, OpWebAppInitData, req, &resp); err != nil {
		return "", err
	}
	if resp.URL == "" {
		return "", errors.New("maxc: пустой url в WEB_APP_INIT_DATA")
	}
	return resp.URL, nil
}

// ResolveOTP — раскрывает кнопку verificationcodes_bot через доверенное
// устройство (opcode 160 + POST /v1/otp/app/data) и возвращает текст с кодом.
func (c *Conn) ResolveOTP(ctx context.Context, httpClient *http.Client, chatID, botID int64, startParam, fingerprint string) (string, error) {
	if fingerprint == "" {
		return "", errors.New("maxc: нет otp_fingerprint доверенного устройства")
	}
	reqID, ch, hasCh, ok := DecodeOTPStartParam(startParam)
	if !ok {
		return "", errors.New("maxc: не удалось разобрать start_param кода")
	}
	rawURL, err := c.WebAppInitData(ctx, botID, chatID, startParam)
	if err != nil {
		return "", err
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return "", errors.New("maxc: некорректный url мини-приложения")
	}
	frag, err := url.ParseQuery(u.EscapedFragment())
	if err != nil {
		return "", errors.New("maxc: некорректный fragment мини-приложения")
	}
	initData := frag.Get("WebAppData")
	if initData == "" {
		return "", errors.New("maxc: в url мини-приложения нет WebAppData")
	}
	platform := frag.Get("WebAppPlatform")
	if platform == "" {
		platform = "android"
	}
	appVer := frag.Get("WebAppVersion")
	if appVer == "" {
		appVer = "26.37.1"
	}
	devName := frag.Get("WebAppDeviceName")

	body, err := json.Marshal(map[string]string{
		"init_data":   initData,
		"request_id":  reqID,
		"fingerprint": fingerprint,
	})
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(otpBaseURL, "/")+"/v1/otp/app/data", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "https://b2bapi.max.ru")
	req.Header.Set("Referer", "https://b2bapi.max.ru/otp-web-app/index.html")
	req.Header.Set("X-Release-Sha", otpReleaseSHA)
	req.Header.Set("X-Platform", platform)
	req.Header.Set("X-App-Version", appVer)
	if devName != "" {
		req.Header.Set("X-Device-Name", devName)
	}
	req.Header.Set("X-DeviceId", fingerprint)
	if hasCh {
		req.Header.Set("X-Channel", strconv.Itoa(ch))
	}

	hc := httpClient
	if hc == nil {
		hc = HTTP
	}
	resp, err := hc.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("maxc: otp/app/data HTTP %d", resp.StatusCode)
	}
	var out struct {
		Result string `json:"result"`
		Data   struct {
			Text string `json:"text"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", fmt.Errorf("maxc: otp/app/data json: %w", err)
	}
	if out.Result != "ok" || strings.TrimSpace(out.Data.Text) == "" {
		return "", fmt.Errorf("maxc: otp/app/data result=%q", out.Result)
	}
	return strings.TrimSpace(out.Data.Text), nil
}
