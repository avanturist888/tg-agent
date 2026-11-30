package maxc

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"math/rand/v2"
	"strconv"
	"time"
)

// UserAgent — как клиент представляется серверу (SESSION_INIT). Порядок
// полей — как у веб-клиента; тот же набор хранится в сессии: после входа
// устройство должно выглядеть прежним. Мобильные поля omitempty, чтобы
// веб-клиент слал ровно прежний набор.
type UserAgent struct {
	DeviceType      string `json:"deviceType"`
	Locale          string `json:"locale"`
	DeviceLocale    string `json:"deviceLocale"`
	OSVersion       string `json:"osVersion"`
	DeviceName      string `json:"deviceName"`
	HeaderUserAgent string `json:"headerUserAgent,omitempty"`
	AppVersion      string `json:"appVersion"`
	Screen          string `json:"screen"`
	Timezone        string `json:"timezone"`
	PushDeviceType  string `json:"pushDeviceType,omitempty"`
	Arch            string `json:"arch,omitempty"`
	BuildNumber     int    `json:"buildNumber,omitempty"`
	Release         int    `json:"release,omitempty"`
}

// FallbackWebVersion — версия веб-клиента, если свежую узнать не удалось
// (сервер принимает и устаревшие: PyMax входит с 26.8.4).
const FallbackWebVersion = "26.10.7"

// WebUserAgent — веб-клиент в Chrome под Windows.
func WebUserAgent(appVersion string) UserAgent {
	if appVersion == "" {
		appVersion = FallbackWebVersion
	}
	return UserAgent{
		DeviceType: "WEB", Locale: "ru", DeviceLocale: "ru", OSVersion: "Windows",
		DeviceName: "Chrome",
		HeaderUserAgent: "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 " +
			"(KHTML, like Gecko) Chrome/147.0.0.0 Safari/537.36",
		AppVersion: appVersion, Screen: "1080x1920 1.0x", Timezone: "Europe/Moscow",
	}
}

// Handshake — SESSION_INIT: первое, что ждёт сервер после подключения.
func (c *Conn) Handshake(ctx context.Context, ua UserAgent, deviceID string) error {
	return c.Invoke(ctx, OpSessionInit, map[string]any{"userAgent": ua, "deviceId": deviceID}, nil)
}

// HandshakeMobile — SESSION_INIT мобильного TCP-клиента (возвращает callsSeed
// для расчёта chatCacheFingerprint при LOGIN).
func (c *Conn) HandshakeMobile(ctx context.Context, ua UserAgent, deviceID, mtInstanceID string) (int64, error) {
	if mtInstanceID == "" {
		mtInstanceID = deviceID
	}
	var resp struct {
		CallsSeed int64 `json:"callsSeed"`
	}
	err := c.Invoke(ctx, OpSessionInit, map[string]any{
		"mt_instanceid":   mtInstanceID,
		"userAgent":       ua,
		"clientSessionId": rand.IntN(70) + 1,
		"deviceId":        deviceID,
	}, &resp)
	return resp.CallsSeed, err
}

// Хэши APK MAX 26.37.1 (build 6900) из каталога PyMax для chatCacheFingerprint.
const (
	apk26371CertSHA = "1684414033eb263e2c615f8b7df5ed8793850a07656304997fbf07e9e21e1e93"
	apk26371DexSHA  = "dfa98ab26b96aed92da79424d30b71d265a51d8df4d2278c1a53e78a877f647b"
)

var apk26371SoSHA = map[string]string{
	"arm64-v8a":   "09d48edd1d5de5ff00f8dab591b69a5f2bea41d74747a8bbede13a682d3a9aa7",
	"armeabi-v7a": "61930b6f9dcb7f1b26b38493917957bd028584ab4927edff8264a85cf7f16303",
	"x86":         "1a676b7e2885cdb4270d97ad121cd07b463c28295602910df8d8ea406ab55403",
	"x86_64":      "7eafe59f98f49642cc786bbf9532148d2bdb20f7fe3738f2fa7b77b096a395b3",
}

func chatCacheFingerprint(deviceID string, callsSeed int64, arch string) []byte {
	if arch == "" {
		arch = "arm64-v8a"
	}
	soHex := apk26371SoSHA[arch]
	if soHex == "" {
		soHex = apk26371SoSHA["arm64-v8a"]
	}
	var seed [8]byte
	binary.BigEndian.PutUint64(seed[:], uint64(callsSeed))
	dev := []byte(deviceID)
	hashPart := func(h string) []byte {
		raw, _ := hex.DecodeString(h)
		s := sha256.New()
		s.Write(raw)
		s.Write(seed[:])
		s.Write(dev)
		return s.Sum(nil)
	}
	out := make([]byte, 0, 96)
	out = append(out, hashPart(apk26371CertSHA)...)
	out = append(out, hashPart(apk26371DexSHA)...)
	out = append(out, hashPart(soHex)...)
	return out
}

// ── вход по токену ───────────────────────────────────────────────────────

// ErrTokenRevoked — сервер не принял токен: сессию завершили (на телефоне
// или «выйти со всех устройств»). Нужен новый вход по QR — сам клиент
// его не начинает.
var ErrTokenRevoked = errors.New("maxc: сессия MAX завершена — нужен вход по QR")

type Name struct {
	Name      string `json:"name"`
	FirstName string `json:"firstName"`
	LastName  string `json:"lastName"`
	Type      string `json:"type"`
}

type Contact struct {
	ID    int64  `json:"id"`
	Names []Name `json:"names"`
	Phone int64  `json:"phone"`
}

// DisplayName — имя для людей.
func (c Contact) DisplayName() string {
	for _, n := range c.Names {
		if n.Name != "" {
			return n.Name
		}
		if s := n.FirstName + " " + n.LastName; s != " " {
			return s
		}
	}
	return fmt.Sprint(c.ID)
}

type Profile struct {
	Contact Contact `json:"contact"`
}

type Chat struct {
	ID               int64          `json:"id"`
	Type             string         `json:"type"` // DIALOG, CHAT, CHANNEL
	Status           string         `json:"status"`
	Owner            int64          `json:"owner"`
	Title            string         `json:"title"`
	Participants     Participants   `json:"participants"`
	LastMessage      *Message       `json:"lastMessage"`
	NewMessages      int            `json:"newMessages"` // непрочитанных
	Count            int            `json:"participantsCount"`
	LastEventTime    int64          `json:"lastEventTime"`
	DontDisturbUntil int64        `json:"dontDisturbUntil"`
	Options          any          `json:"options"` // может быть словарём или битовой маской int
}

// Muted — замьючен ли чат на момент now (dontDisturbUntil < 0 — навсегда,
// > now.UnixMilli() — до указанного момента в будущем).
func (c Chat) Muted(now time.Time) bool {
	until := c.DontDisturbUntil
	if until == 0 {
		if opts, ok := c.Options.(map[string]any); ok {
			if v, ok := opts["dontDisturbUntil"]; ok {
				until = optInt64(v)
			}
			if until == 0 {
				if v, ok := opts["DONT_DISTURB_UNTIL"]; ok {
					until = optInt64(v)
				}
			}
		}
	}
	return until < 0 || until > now.UnixMilli()
}

func optInt64(v any) int64 {
	switch n := v.(type) {
	case int64:
		return n
	case int:
		return int64(n)
	case int32:
		return int64(n)
	case int16:
		return int64(n)
	case int8:
		return int64(n)
	case uint64:
		return int64(n)
	case uint:
		return int64(n)
	case uint32:
		return int64(n)
	case uint16:
		return int64(n)
	case uint8:
		return int64(n)
	case float64:
		return int64(n)
	case float32:
		return int64(n)
	case string:
		parsed, err := strconv.ParseInt(n, 10, 64)
		if err == nil {
			return parsed
		}
	}
	return 0
}

// Login2Flags — флаги догрузки профиля и контактов после мобильного LOGIN.
type Login2Flags struct {
	ConfigEnabled  bool `json:"configEnabled"`
	ContactEnabled bool `json:"contactEnabled"`
	ProfileEnabled bool `json:"profileEnabled"`
}

// LoginResult — ответ на LOGIN: профиль, первые чаты и контакты.
type LoginResult struct {
	Profile     Profile      `json:"profile"`
	Chats       []Chat       `json:"chats"`
	Contacts    []Contact    `json:"contacts"`
	Token       string       `json:"token,omitempty"`
	Login2Flags *Login2Flags `json:"login2Flags,omitempty"`
}

// Login — вход по токену сессии. Синхронизацию просим полную (-1): кэша у
// шлюза нет.
func (c *Conn) Login(ctx context.Context, token string) (*LoginResult, error) {
	var r LoginResult
	err := c.Invoke(ctx, OpLogin, map[string]any{
		"token": token, "chatsCount": 40, "interactive": true,
		"chatsSync": -1, "contactsSync": -1, "presenceSync": -1, "draftsSync": -1,
	}, &r)
	return wrapLoginResult(&r, err)
}

// LoginMobile — вход мобильного TCP-клиента (с chatCacheFingerprint и догрузкой LOGIN2).
func (c *Conn) LoginMobile(ctx context.Context, ua UserAgent, token, deviceID string, callsSeed int64) (*LoginResult, error) {
	var r LoginResult
	err := c.Invoke(ctx, OpLogin, map[string]any{
		"userAgent":            ua,
		"token":                token,
		"chatCacheFingerprint": chatCacheFingerprint(deviceID, callsSeed, ua.Arch),
		"chatsSync":            -1,
		"contactsSync":         -1,
		"draftsSync":           -1,
		"interactive":          true,
		"presenceSync":         -1,
		"exp":                  map[string]any{"chatsCountGroups": []byte{0x0a, 0x32}},
		"configHash":           "0-0-0-0-0-0-0-0",
	}, &r)
	res, err := wrapLoginResult(&r, err)
	if err != nil {
		return nil, err
	}
	if res.Login2Flags != nil && (res.Login2Flags.ProfileEnabled || res.Login2Flags.ContactEnabled) {
		var r2 struct {
			Profile      Profile   `json:"profile"`
			ContactInfos []Contact `json:"contactInfos"`
		}
		if err2 := c.Invoke(ctx, OpLogin2, map[string]any{
			"needProfile":  res.Login2Flags.ProfileEnabled,
			"contactsSync": -1,
			"configHash":   "0-0-0-0-0-0-0-0",
		}, &r2); err2 == nil {
			if r2.Profile.Contact.ID != 0 {
				res.Profile = r2.Profile
			}
			if len(r2.ContactInfos) > 0 {
				res.Contacts = append(res.Contacts, r2.ContactInfos...)
			}
		}
	}
	return res, nil
}

func wrapLoginResult(r *LoginResult, err error) (*LoginResult, error) {
	var e *Error
	if errors.As(err, &e) && (e.Code == "FAIL_LOGIN_TOKEN" || e.Code == "FAIL_LOGOUT_ALL" ||
		e.Message == "FAIL_LOGIN_TOKEN" || e.Message == "FAIL_LOGOUT_ALL") {
		return nil, fmt.Errorf("%w (%s)", ErrTokenRevoked, e.Code)
	}
	if err != nil {
		return nil, err
	}
	return r, nil
}

// ── вход по QR ───────────────────────────────────────────────────────────

// QR — код для входа: ссылку показать QR-кодом, отсканировать в
// приложении MAX на телефоне.
type QR struct {
	TrackID  string `json:"trackId"`
	Link     string `json:"qrLink"`
	Expires  int64  `json:"expiresAt"`       // мс Unix
	Interval int64  `json:"pollingInterval"` // мс
}

func (q QR) ExpiresAt() time.Time { return time.UnixMilli(q.Expires) }

// ErrQRExpired — QR не отсканировали вовремя (живёт около двух минут).
var ErrQRExpired = errors.New("maxc: QR-код истёк")

// ErrPasswordRequired — у аккаунта облачный пароль, а спросить его не у кого.
var ErrPasswordRequired = errors.New("maxc: нужен облачный пароль аккаунта")

// LoginQR — показать QR (show), дождаться подтверждения на телефоне и, если
// у аккаунта облачный пароль, спросить его (password; hint — подсказка
// пароля, prev — почему не принят прошлый, nil при первом вопросе).
// Возвращает токен сессии.
func (c *Conn) LoginQR(ctx context.Context, show func(QR) error,
	password func(hint string, prev error) (string, error)) (token string, err error) {
	var q QR
	if err := c.Invoke(ctx, OpGetQR, nil, &q); err != nil {
		return "", err
	}
	if q.TrackID == "" || q.Link == "" {
		return "", errors.New("maxc: сервер не выдал QR")
	}
	if err := show(q); err != nil {
		return "", err
	}
	interval := time.Duration(q.Interval) * time.Millisecond // сервер просит 5 с
	switch {
	case interval <= 0:
		interval = 5 * time.Second
	case interval < 100*time.Millisecond:
		interval = 100 * time.Millisecond
	}
	for {
		if time.Now().After(q.ExpiresAt()) {
			return "", ErrQRExpired
		}
		var st struct {
			Status struct {
				LoginAvailable bool  `json:"loginAvailable"`
				Expires        int64 `json:"expiresAt"`
			} `json:"status"`
		}
		if err := c.Invoke(ctx, OpQRStatus, map[string]any{"trackId": q.TrackID}, &st); err != nil {
			return "", err
		}
		if st.Status.LoginAvailable {
			break
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(interval):
		}
	}
	var r tokenReply
	if err := c.Invoke(ctx, OpLoginByQR, map[string]any{"trackId": q.TrackID}, &r); err != nil {
		return "", err
	}
	if t := r.TokenAttrs.Login.Token; t != "" {
		return t, nil
	}
	ch := r.PasswordChallenge
	if ch == nil || ch.TrackID == "" {
		return "", errors.New("maxc: вход подтверждён, но сервер не выдал ни токена, ни запроса пароля")
	}
	if password == nil {
		return "", ErrPasswordRequired
	}
	var last error
	for range passwordAttempts {
		pw, err := password(ch.Hint, last)
		if err != nil {
			return "", err
		}
		if pw == "" {
			return "", errors.New("maxc: пароль не введён")
		}
		var pr tokenReply
		err = c.Invoke(ctx, OpCheckPassword, map[string]any{"trackId": ch.TrackID, "password": pw}, &pr)
		var e *Error
		if errors.As(err, &e) {
			last = err // неверный пароль — спросить ещё раз
			continue
		}
		if err != nil {
			return "", err
		}
		if pr.TokenAttrs.Login.Token == "" {
			return "", errors.New("maxc: пароль принят, но токена в ответе нет")
		}
		return pr.TokenAttrs.Login.Token, nil
	}
	return "", last
}

// passwordAttempts — сколько раз спросить пароль за один QR (как
// password_max_attempts у PyMax).
const passwordAttempts = 3

type tokenReply struct {
	TokenAttrs struct {
		Login struct {
			Token string `json:"token"`
		} `json:"LOGIN"`
	} `json:"tokenAttrs"`
	PasswordChallenge *struct {
		TrackID string `json:"trackId"`
		Hint    string `json:"hint"`
	} `json:"passwordChallenge"`
}
