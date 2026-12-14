package maxc

import (
	"context"
	"crypto/tls"
	"encoding/binary"
	"encoding/json"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func syntheticStartParam(t *testing.T, rawJSON string) string {
	t.Helper()
	n := new(big.Int).SetBytes([]byte(rawJSON))
	base := big.NewInt(62)
	rem := new(big.Int)
	var chars []byte
	for n.Sign() > 0 {
		n.QuoRem(n, base, rem)
		chars = append(chars, otpBase62Alphabet[rem.Int64()])
	}
	for i, j := 0, len(chars)-1; i < j; i, j = i+1, j-1 {
		chars[i], chars[j] = chars[j], chars[i]
	}
	return "v2" + string(chars) + "-syntheticsig"
}

func TestDecodeOTPStartParam(t *testing.T) {
	sp := syntheticStartParam(t, `{"c":2,"exp":1800000000,"r":"11111111-2222-3333-4444-555555555555","t":1}`)
	reqID, ch, hasCh, ok := DecodeOTPStartParam(sp)
	if !ok {
		t.Fatal("expected ok=true")
	}
	if reqID != "11111111-2222-3333-4444-555555555555" {
		t.Fatalf("reqID=%q", reqID)
	}
	if !hasCh || ch != 2 {
		t.Fatalf("channel=(%d, %v), want (2, true)", ch, hasCh)
	}
	if _, _, _, ok := DecodeOTPStartParam("v1abc-sig"); ok {
		t.Fatal("expected ok=false for non-v2")
	}
	if _, _, _, ok := DecodeOTPStartParam("v2!!!-sig"); ok {
		t.Fatal("expected ok=false for invalid base62")
	}
}

func TestFindOTPButton(t *testing.T) {
	attaches := []map[string]any{
		{"type": "PHOTO"},
		{
			"type": "INLINE_KEYBOARD",
			"keyboard": map[string]any{
				"buttons": []any{
					[]any{
						map[string]any{
							"type":      "OPEN_APP",
							"text":      "Посмотреть код",
							"contactId": int64(5267903),
							"webApp":    "verificationcodes_bot",
							"payload":   "v2abc-sig",
						},
					},
				},
			},
		},
	}
	botID, sp, ok := FindOTPButton(attaches)
	if !ok || botID != 5267903 || sp != "v2abc-sig" {
		t.Fatalf("got (%d, %q, %v)", botID, sp, ok)
	}
	if _, _, ok := FindOTPButton([]map[string]any{{"type": "PHOTO"}}); ok {
		t.Fatal("expected ok=false without keyboard")
	}
}

func TestChatCacheFingerprint(t *testing.T) {
	fp := chatCacheFingerprint("0123456789abcdef", 123456789, "arm64-v8a")
	if len(fp) != 96 {
		t.Fatalf("len=%d, want 96", len(fp))
	}
	fp2 := chatCacheFingerprint("0123456789abcdef", 123456789, "")
	if string(fp) != string(fp2) {
		t.Fatal("default arch should match arm64-v8a")
	}
}

func TestDialTCPMobileAndResolveOTP(t *testing.T) {
	// Берём готовый самоподписанный TLS-сертификат из httptest.NewTLSServer.
	certSrv := httptest.NewTLSServer(http.NotFoundHandler())
	defer certSrv.Close()
	tlsCert := certSrv.TLS.Certificates[0]

	wantInitData := "ip=1.2.3.4&hash=abc123&user=%7B%22id%22%3A1%7D"

	// Фейковый b2bapi.max.ru/v1/otp/app/data
	var gotPlatform, gotDeviceID, gotChannel, gotInitData string
	otpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/otp/app/data" || r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		gotPlatform = r.Header.Get("X-Platform")
		gotDeviceID = r.Header.Get("X-DeviceId")
		gotChannel = r.Header.Get("X-Channel")
		var body map[string]string
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		gotInitData = body["init_data"]
		if body["request_id"] != "11111111-2222-3333-4444-555555555555" || body["fingerprint"] != "fp-test-uuid" || gotInitData != wantInitData {
			http.Error(w, "bad body", 400)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"result":"ok","data":{"text":"TESTSHOP: 41199 - ваш код подтверждения"}}`))
	}))
	defer otpSrv.Close()

	oldBase := otpBaseURL
	otpBaseURL = otpSrv.URL
	defer func() { otpBaseURL = oldBase }()

	// Локальный TLS TCP-сервер, имитирующий api2.oneme.ru:443.
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{tlsCert}})
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	serverErr := make(chan error, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			serverErr <- err
			return
		}
		defer conn.Close()
		for {
			var hdr [headerSize]byte
			if _, err := io.ReadFull(conn, hdr[:]); err != nil {
				return
			}
			n := int(binary.BigEndian.Uint32(hdr[6:]) & maxPayload)
			buf := make([]byte, headerSize+n)
			copy(buf[:headerSize], hdr[:])
			if n > 0 {
				if _, err := io.ReadFull(conn, buf[headerSize:]); err != nil {
					return
				}
			}
			frames, err := decodeFrames(buf)
			if err != nil || len(frames) != 1 {
				serverErr <- err
				return
			}
			f := frames[0]
			var resp any
			switch f.Opcode {
			case OpSessionInit:
				resp = map[string]any{"callsSeed": int64(42)}
			case OpLogin:
				var req map[string]any
				_ = f.Decode(&req)
				ccf, _ := req["chatCacheFingerprint"].([]byte)
				if len(ccf) != 96 {
					serverErr <- io.ErrShortBuffer
					return
				}
				resp = map[string]any{
					"token":       "rotated-token-2",
					"chats":       []any{},
					"login2Flags": map[string]any{"profileEnabled": true, "contactEnabled": true},
				}
			case OpLogin2:
				resp = map[string]any{
					"profile": map[string]any{"contact": map[string]any{"id": int64(100001), "names": []any{map[string]any{"name": "Test User"}}}},
				}
			case OpWebAppInitData:
				var req map[string]any
				_ = f.Decode(&req)
				if sp, _ := req["startParam"].(string); strings.HasSuffix(sp, "-badurl") {
					resp = map[string]any{
						"url": "https://b2bapi.max.ru/otp-web-app/index.html#WebAppData=user%3D1%26hash%3DSECRET_HASH%zz&x=1",
					}
					break
				}
				// Вложенные %26 и %257B проверяют, что u.EscapedFragment() не обрезает WebAppData.
				resp = map[string]any{
					"url": "https://b2bapi.max.ru/otp-web-app/index.html#WebAppData=ip%3D1.2.3.4%26hash%3Dabc123%26user%3D%257B%2522id%2522%253A1%257D&WebAppPlatform=android&WebAppVersion=26.37.1&WebAppDeviceName=samsung+SM-G991B+Android+14",
				}
			case OpPing:
				resp = map[string]any{}
			}
			out, err := encodeFrame(CmdResponse, f.Seq, f.Opcode, resp)
			if err != nil {
				serverErr <- err
				return
			}
			if _, err := conn.Write(out); err != nil {
				return
			}
		}
	}()

	sess := &Session{
		Token:          "initial-token-1",
		DeviceID:       "0123456789abcdef",
		MTInstanceID:   "fedcba9876543210",
		OTPFingerprint: "fp-test-uuid",
		UserAgent: UserAgent{
			DeviceType:     "ANDROID",
			AppVersion:     "26.37.1",
			OSVersion:      "Android 14",
			DeviceName:     "samsung SM-G991B",
			Arch:           "arm64-v8a",
			BuildNumber:    6900,
			PushDeviceType: "GCM",
			Locale:         "ru",
			DeviceLocale:   "ru",
			Screen:         "xxhdpi 480dpi 1080x2400",
			Timezone:       "Europe/Moscow",
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, res, err := Open(ctx, sess, Options{
		TCPAddr:   ln.Addr().String(),
		TLSConfig: &tls.Config{InsecureSkipVerify: true},
	})
	if err != nil {
		t.Fatalf("Open mobile: %v", err)
	}
	defer c.Close()
	if res.Token != "rotated-token-2" {
		t.Fatalf("rotated token=%q, want rotated-token-2", res.Token)
	}
	if res.Profile.Contact.ID != 100001 {
		t.Fatalf("profile id=%d, want 100001 (from LOGIN2)", res.Profile.Contact.ID)
	}

	sp := syntheticStartParam(t, `{"c":2,"exp":1800000000,"r":"11111111-2222-3333-4444-555555555555","t":1}`)
	text, err := c.ResolveOTP(ctx, otpSrv.Client(), 299060099, VerificationCodesBotID, sp, sess.OTPFingerprint)
	if err != nil {
		t.Fatalf("ResolveOTP: %v", err)
	}
	if text != "TESTSHOP: 41199 - ваш код подтверждения" {
		t.Fatalf("text=%q", text)
	}
	if gotInitData != wantInitData {
		t.Fatalf("init_data=%q, want %q", gotInitData, wantInitData)
	}
	if gotPlatform != "android" || gotDeviceID != "fp-test-uuid" || gotChannel != "2" {
		t.Fatalf("headers=(%q, %q, %q)", gotPlatform, gotDeviceID, gotChannel)
	}
	badSP := sp + "-badurl"
	if _, err := c.ResolveOTP(ctx, otpSrv.Client(), 299060099, VerificationCodesBotID, badSP, sess.OTPFingerprint); err == nil {
		t.Fatal("expected error for malformed mini-app url")
	} else if strings.Contains(err.Error(), "SECRET_HASH") || strings.Contains(err.Error(), "WebAppData") {
		t.Fatalf("malformed url error leaked WebAppData: %v", err)
	}
	// FindOTPButton должен находить клавиатуру с реальным ключом MAX "_type" (и с "type"),
	// и при нескольких кнопках verificationcodes_bot выбирать кнопку с валидным v2 start_param.
	for _, typeKey := range []string{"_type", "type"} {
		att := []map[string]any{{
			typeKey: "INLINE_KEYBOARD",
			"keyboard": map[string]any{
				"buttons": []any{
					[]any{map[string]any{
						typeKey:     "OPEN_APP",
						"webApp":    VerificationCodesWebApp,
						"contactId": VerificationCodesBotID,
						"payload":   "short-non-otp-action-payload",
					}},
					[]any{map[string]any{
						typeKey:     "OPEN_APP",
						"webApp":    VerificationCodesWebApp,
						"contactId": VerificationCodesBotID,
						"payload":   sp,
					}},
				},
			},
		}}
		if bid, gotSP, ok := FindOTPButton(att); !ok || bid != VerificationCodesBotID || gotSP != sp {
			t.Fatalf("FindOTPButton(%s) = (%d, %q, %v)", typeKey, bid, gotSP, ok)
		}
	}
	select {
	case err := <-serverErr:
		t.Fatalf("server error: %v", err)
	default:
	}
}
