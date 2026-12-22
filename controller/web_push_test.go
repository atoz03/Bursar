package main

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"strings"
	"testing"
	"time"
)

func mustDecodeWebPush(t *testing.T, raw string) []byte {
	t.Helper()
	out, err := decodeWebPushKey(raw)
	if err != nil {
		t.Fatalf("base64url 解码 %q 失败：%v", raw, err)
	}
	return out
}

// testBrowserSubscription 模拟一个浏览器：持有私钥与认证密钥，可以解密收到的推送。
type testBrowserSubscription struct {
	private *ecdh.PrivateKey
	auth    []byte
}

func newTestBrowserSubscription(t *testing.T) testBrowserSubscription {
	t.Helper()
	private, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	auth := make([]byte, webPushAuthSize)
	if _, err := rand.Read(auth); err != nil {
		t.Fatal(err)
	}
	return testBrowserSubscription{private: private, auth: auth}
}

func (b testBrowserSubscription) p256dh() string {
	return base64.RawURLEncoding.EncodeToString(b.private.PublicKey().Bytes())
}

func (b testBrowserSubscription) authKey() string {
	return base64.RawURLEncoding.EncodeToString(b.auth)
}

// decrypt 按 RFC 8188 / RFC 8291 的接收方流程解密，与发送方代码只共用 HKDF。
func (b testBrowserSubscription) decrypt(body []byte) ([]byte, error) {
	if len(body) < 21 {
		return nil, errors.New("内容过短")
	}
	salt, recordSize, keyLen := body[:16], binary.BigEndian.Uint32(body[16:20]), int(body[20])
	if len(body) < 21+keyLen {
		return nil, errors.New("缺少发送方公钥")
	}
	rawKey, record := body[21:21+keyLen], body[21+keyLen:]
	if len(record) > int(recordSize) {
		return nil, fmt.Errorf("记录 %d 字节，超过声明的 %d", len(record), recordSize)
	}
	senderKey, err := ecdh.P256().NewPublicKey(rawKey)
	if err != nil {
		return nil, err
	}
	shared, err := b.private.ECDH(senderKey)
	if err != nil {
		return nil, err
	}
	info := "WebPush: info\x00" + string(b.private.PublicKey().Bytes()) + string(rawKey)
	ikm, err := webPushHKDF(shared, b.auth, info, 32)
	if err != nil {
		return nil, err
	}
	key, err := webPushHKDF(ikm, salt, "Content-Encoding: aes128gcm\x00", 16)
	if err != nil {
		return nil, err
	}
	nonce, err := webPushHKDF(ikm, salt, "Content-Encoding: nonce\x00", 12)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	plain, err := gcm.Open(nil, nonce, record, nil)
	if err != nil {
		return nil, err
	}
	plain = bytes.TrimRight(plain, "\x00")
	if len(plain) == 0 || plain[len(plain)-1] != 0x02 {
		return nil, errors.New("缺少最后一条记录的分隔符")
	}
	return plain[:len(plain)-1], nil
}

// TestWebPushEncryptionMatchesRFC8291Vector 用 RFC 8291 附录 A 的固定密钥与盐核对中间值和完整请求体。
func TestWebPushEncryptionMatchesRFC8291Vector(t *testing.T) {
	const (
		plaintext = "When I grow up, I want to be a watermelon"
		asPrivate = "yfWPiYE-n46HLnH0KqZOF1fJJU3MYrct3AELtAQ-oRw"
		asPublic  = "BP4z9KsN6nGRTbVYI_c7VJSPQTBtkgcy27mlmlMoZIIgDll6e3vCYLocInmYWAmS6TlzAC8wEqKK6PBru3jl7A8"
		uaPrivate = "q1dXpw3UpT5VOmu_cf_v6ih07Aems3njxI-JWgLcM94"
		uaPublic  = "BCVxsr7N_eNgVRqvHtD0zTZsEc6-VV-JvLexhqUzORcxaOzi6-AYWXvTBHm4bjyPjs7Vd8pZGH6SRpkNtoIAiw4"
		salt      = "DGv6ra1nlYgDCS1FRnbzlw"
		auth      = "BTBZMqHH6r4Tts7J_aSIgg"
		ikm       = "S4lYMb_L0FxCeq0WhDx813KgSYqU26kOyzWUdsXYyrg"
		cek       = "oIhVW04MRdy2XN9CiKLxTg"
		nonce     = "4h_95klXJ5E_qnoN"
		body      = "DGv6ra1nlYgDCS1FRnbzlwAAEABBBP4z9KsN6nGRTbVYI_c7VJSPQTBtkgcy27mlmlMoZIIgDll6e3vCYLocInmYWAmS6TlzAC8wEqKK6PBru3jl7A_yl95bQpu6cVPTpK4Mqgkf1CXztLVBSt2Ks3oZwbuwXPXLWyouBWLVWGNWQexSgSxsj_Qulcy4a-fN"
	)
	sender, err := ecdh.P256().NewPrivateKey(mustDecodeWebPush(t, asPrivate))
	if err != nil {
		t.Fatal(err)
	}
	encode := base64.RawURLEncoding.EncodeToString
	if got := encode(sender.PublicKey().Bytes()); got != asPublic {
		t.Fatalf("发送方公钥 %s", got)
	}

	receiverKey, err := ecdh.P256().NewPublicKey(mustDecodeWebPush(t, uaPublic))
	if err != nil {
		t.Fatal(err)
	}
	shared, err := sender.ECDH(receiverKey)
	if err != nil {
		t.Fatal(err)
	}
	gotIKM, err := webPushHKDF(shared, mustDecodeWebPush(t, auth), "WebPush: info\x00"+string(receiverKey.Bytes())+string(sender.PublicKey().Bytes()), 32)
	if err != nil || encode(gotIKM) != ikm {
		t.Fatalf("IKM=%s err=%v", encode(gotIKM), err)
	}
	gotKey, err := webPushHKDF(gotIKM, mustDecodeWebPush(t, salt), "Content-Encoding: aes128gcm\x00", 16)
	if err != nil || encode(gotKey) != cek {
		t.Fatalf("CEK=%s err=%v", encode(gotKey), err)
	}
	gotNonce, err := webPushHKDF(gotIKM, mustDecodeWebPush(t, salt), "Content-Encoding: nonce\x00", 12)
	if err != nil || encode(gotNonce) != nonce {
		t.Fatalf("NONCE=%s err=%v", encode(gotNonce), err)
	}

	sealed, err := sealWebPushPayload([]byte(plaintext), mustDecodeWebPush(t, uaPublic), mustDecodeWebPush(t, auth), sender, mustDecodeWebPush(t, salt))
	if err != nil {
		t.Fatal(err)
	}
	if got := encode(sealed); got != body {
		t.Fatalf("请求体与 RFC 8291 附录 A 不一致：\n得到 %s\n期望 %s", got, body)
	}

	// 用 RFC 给出的浏览器私钥解密同一份请求体，确认测试里的解密流程本身也正确。
	receiver, err := ecdh.P256().NewPrivateKey(mustDecodeWebPush(t, uaPrivate))
	if err != nil {
		t.Fatal(err)
	}
	opened, err := testBrowserSubscription{private: receiver, auth: mustDecodeWebPush(t, auth)}.decrypt(mustDecodeWebPush(t, body))
	if err != nil || string(opened) != plaintext {
		t.Fatalf("解密 RFC 请求体：%q err=%v", opened, err)
	}
}

func TestEncryptWebPushPayloadRoundTrip(t *testing.T) {
	browser := newTestBrowserSubscription(t)
	uaPublic := browser.private.PublicKey().Bytes()
	longest := strings.Repeat("卡", webPushMaxPlaintext/3)
	for _, text := range []string{"", "进程已被终止", longest} {
		sealed, err := encryptWebPushPayload([]byte(text), uaPublic, browser.auth)
		if err != nil {
			t.Fatalf("加密 %d 字节失败：%v", len(text), err)
		}
		if len(sealed) > webPushRecordSize {
			t.Fatalf("%d 字节的内容加密后为 %d 字节，超过推送服务 4096 的上限", len(text), len(sealed))
		}
		opened, err := browser.decrypt(sealed)
		if err != nil || string(opened) != text {
			t.Fatalf("解密得到 %d 字节，期望 %d，err=%v", len(opened), len(text), err)
		}
	}

	// 临时密钥与盐每次重新生成，相同内容的两次加密不能相同。
	first, err := encryptWebPushPayload([]byte("same"), uaPublic, browser.auth)
	if err != nil {
		t.Fatal(err)
	}
	second, err := encryptWebPushPayload([]byte("same"), uaPublic, browser.auth)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(first[:16], second[:16]) || bytes.Equal(first[21:86], second[21:86]) {
		t.Fatal("盐或临时公钥被复用")
	}

	// 别的浏览器解不开；内容被改动后也解不开。
	if _, err := newTestBrowserSubscription(t).decrypt(first); err == nil {
		t.Fatal("其他浏览器不应能解密")
	}
	first[len(first)-1] ^= 1
	if _, err := browser.decrypt(first); err == nil {
		t.Fatal("被改动的内容不应通过认证")
	}

	valid := []byte("x")
	for name, err := range map[string]error{
		"内容过长":    errOf(encryptWebPushPayload(make([]byte, webPushMaxPlaintext+1), uaPublic, browser.auth)),
		"公钥不在曲线上": errOf(encryptWebPushPayload(valid, append([]byte{4}, make([]byte, 64)...), browser.auth)),
		"公钥长度不对":  errOf(encryptWebPushPayload(valid, uaPublic[:40], browser.auth)),
		"认证密钥过短":  errOf(encryptWebPushPayload(valid, uaPublic, browser.auth[:8])),
	} {
		if err == nil {
			t.Fatalf("%s：应当报错", name)
		}
	}
}

func errOf[T any](_ T, err error) error { return err }

func newTestWebPushKeys(t *testing.T, subject string) webPushKeys {
	t.Helper()
	private, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	keys, err := newWebPushKeys(private, subject)
	if err != nil {
		t.Fatal(err)
	}
	return keys
}

type testVAPIDClaims struct {
	Aud string `json:"aud"`
	Exp int64  `json:"exp"`
	Sub string `json:"sub"`
}

// verifyTestVAPID 按 RFC 8292 校验 Authorization 头：格式、JWT 头部，以及用头里自带的公钥 k 验证 ES256 签名。
func verifyTestVAPID(header string) (testVAPIDClaims, string, error) {
	var claims testVAPIDClaims
	rest, ok := strings.CutPrefix(header, "vapid t=")
	if !ok {
		return claims, "", fmt.Errorf("Authorization 格式不对：%q", header)
	}
	token, public, ok := strings.Cut(rest, ", k=")
	if !ok {
		return claims, "", errors.New("缺少公钥 k")
	}
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return claims, "", fmt.Errorf("JWT 应有三段，得到 %d 段", len(parts))
	}
	decoded := make([][]byte, 3)
	for i, part := range parts {
		raw, err := base64.RawURLEncoding.DecodeString(part)
		if err != nil {
			return claims, "", fmt.Errorf("第 %d 段不是无填充的 base64url：%w", i+1, err)
		}
		decoded[i] = raw
	}
	var head map[string]string
	if err := json.Unmarshal(decoded[0], &head); err != nil || head["alg"] != "ES256" || head["typ"] != "JWT" {
		return claims, "", fmt.Errorf("JWT 头部 %s", decoded[0])
	}
	if err := json.Unmarshal(decoded[1], &claims); err != nil {
		return claims, "", err
	}
	if len(decoded[2]) != 64 {
		return claims, "", fmt.Errorf("ES256 签名应为 64 字节的 r||s，得到 %d", len(decoded[2]))
	}
	rawKey, err := base64.RawURLEncoding.DecodeString(public)
	if err != nil {
		return claims, "", err
	}
	key, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), rawKey)
	if err != nil {
		return claims, "", err
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if !ecdsa.Verify(key, digest[:], new(big.Int).SetBytes(decoded[2][:32]), new(big.Int).SetBytes(decoded[2][32:])) {
		return claims, "", errors.New("签名校验不通过")
	}
	return claims, public, nil
}

func TestWebPushVAPIDAuthorization(t *testing.T) {
	now := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	keys := newTestWebPushKeys(t, "mailto:ops@example.com")
	if raw := mustDecodeWebPush(t, keys.Public); len(raw) != 65 || raw[0] != 4 {
		t.Fatalf("applicationServerKey 应为 65 字节的未压缩公钥，得到 %d 字节", len(raw))
	}
	// ECDSA 每次签名的随机数不同，r 或 s 有时不足 32 字节；多签几次覆盖补零。
	for range 300 {
		header, err := keys.authorization("https://push.example.com:8443/send/abc?x=1", now)
		if err != nil {
			t.Fatal(err)
		}
		claims, public, err := verifyTestVAPID(header)
		if err != nil {
			t.Fatal(err)
		}
		if public != keys.Public || claims.Aud != "https://push.example.com:8443" || claims.Sub != "mailto:ops@example.com" {
			t.Fatalf("claims=%+v public=%s", claims, public)
		}
		if ttl := time.Unix(claims.Exp, 0).Sub(now); ttl <= 0 || ttl > 24*time.Hour {
			t.Fatalf("exp 距签发 %s，RFC 8292 要求不超过 24 小时", ttl)
		}
	}
	if keys := newTestWebPushKeys(t, "  "); keys.Subject != defaultWebPushSubject {
		t.Fatalf("空的联系地址应使用默认值，得到 %q", keys.Subject)
	}
	if _, err := keys.authorization("not a url", now); err == nil {
		t.Fatal("无效的推送地址应报错")
	}
}

func TestWebPushPayloadFitsAndQuietHours(t *testing.T) {
	created := time.Date(2026, 12, 20, 2, 0, 0, 0, time.UTC)
	day := time.Date(2026, 12, 20, 4, 0, 0, 0, time.UTC)    // 北京时间 12:00
	night := time.Date(2026, 12, 20, 17, 0, 0, 0, time.UTC) // 北京时间次日 01:00
	decode := func(priority string, now time.Time) webPushMessage {
		t.Helper()
		raw, err := webPushPayload(42, priority, "标题", "正文", "/user/balance", created, now)
		if err != nil {
			t.Fatal(err)
		}
		var msg webPushMessage
		if err := json.Unmarshal(raw, &msg); err != nil {
			t.Fatal(err)
		}
		return msg
	}
	want := webPushMessage{Title: "标题", Body: "正文", URL: "/user/balance", Tag: "gpuops-42", Priority: NotifyPriorityHigh, Timestamp: created.UnixMilli()}
	if got := decode(NotifyPriorityHigh, day); got != want {
		t.Fatalf("白天的高优先级消息：%+v", got)
	}
	for _, tc := range []struct {
		priority string
		now      time.Time
		silent   bool
	}{
		{NotifyPriorityLow, day, true},
		{NotifyPriorityNormal, day, false},
		{NotifyPriorityNormal, night, true},
		{NotifyPriorityHigh, night, true},
		{NotifyPriorityCritical, night, false},
	} {
		if got := decode(tc.priority, tc.now).Silent; got != tc.silent {
			t.Fatalf("%s 在 %s：silent=%v", tc.priority, tc.now, got)
		}
	}

	// 列宽上限的标题与超长正文（JSON 转义后最长的情形）仍在单条推送的上限以内。
	worst := strings.Repeat("\x01", 5000)
	raw, err := webPushPayload(1<<62, NotifyPriorityCritical, worst, worst, "/"+strings.Repeat("a", notificationLinkMaxRunes-1), created, day)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) > webPushMaxPlaintext {
		t.Fatalf("推送内容 %d 字节，超过上限 %d", len(raw), webPushMaxPlaintext)
	}
}

func TestWebPushStatusRules(t *testing.T) {
	for priority, want := range map[string]string{
		NotifyPriorityCritical: "high", NotifyPriorityHigh: "high", NotifyPriorityNormal: "normal", NotifyPriorityLow: "low", "": "normal",
	} {
		if got := webPushUrgency(priority); got != want {
			t.Fatalf("webPushUrgency(%q)=%s", priority, got)
		}
	}
	for _, tc := range []struct {
		status          int
		gone, retryable bool
	}{
		{0, false, true},
		{http.StatusBadRequest, false, false},
		{http.StatusForbidden, false, false},
		{http.StatusNotFound, true, false},
		{http.StatusGone, true, false},
		{http.StatusRequestEntityTooLarge, false, false},
		{http.StatusTooManyRequests, false, true},
		{http.StatusServiceUnavailable, false, true},
	} {
		if gone, retryable := webPushGone(tc.status), webPushRetryable(tc.status); gone != tc.gone || retryable != tc.retryable {
			t.Fatalf("状态 %d：gone=%v retryable=%v", tc.status, gone, retryable)
		}
	}
}

func TestParseWebPushSubscription(t *testing.T) {
	browser := newTestBrowserSubscription(t)
	request := func(endpoint, p256dh, auth string) webPushSubscribeReq {
		req := webPushSubscribeReq{Endpoint: endpoint}
		req.Keys.P256dh, req.Keys.Auth = p256dh, auth
		return req
	}
	const endpoint = "https://8.8.8.8/push/abc" // 写成公网 IP，不触发 DNS 查询

	sub, err := parseWebPushSubscription(request(" "+endpoint+" ", browser.p256dh()+"=", browser.authKey()+"=="))
	if err != nil {
		t.Fatal(err)
	}
	if sub.Endpoint != endpoint || sub.P256dh != browser.p256dh() || sub.Auth != browser.authKey() {
		t.Fatalf("应去掉空白与 base64 填充：%+v", sub)
	}

	offCurve := base64.RawURLEncoding.EncodeToString(append([]byte{4}, make([]byte, 64)...))
	for name, req := range map[string]webPushSubscribeReq{
		"空地址":       request("", browser.p256dh(), browser.authKey()),
		"http 地址":   request("http://8.8.8.8/push/abc", browser.p256dh(), browser.authKey()),
		"本机地址":      request("https://127.0.0.1/push/abc", browser.p256dh(), browser.authKey()),
		"内网地址":      request("https://10.0.0.8/push/abc", browser.p256dh(), browser.authKey()),
		"Tailscale": request("https://100.64.0.7/push/abc", browser.p256dh(), browser.authKey()),
		"无法解析的域名":   request("https://push.example.invalid/abc", browser.p256dh(), browser.authKey()),
		"localhost": request("https://localhost/push/abc", browser.p256dh(), browser.authKey()),
		"过长的地址":     request(endpoint+strings.Repeat("a", webPushEndpointMaxLen), browser.p256dh(), browser.authKey()),
		"缺少公钥":      request(endpoint, "", browser.authKey()),
		"公钥不是曲线上的点": request(endpoint, offCurve, browser.authKey()),
		"公钥不是编码":    request(endpoint, "!!!", browser.authKey()),
		"缺少认证密钥":    request(endpoint, browser.p256dh(), ""),
		"认证密钥过短":    request(endpoint, browser.p256dh(), "AAAA"),
	} {
		if _, err := parseWebPushSubscription(req); err == nil {
			t.Fatalf("%s：应当拒绝", name)
		}
	}
}

func TestSendWebPushRequest(t *testing.T) {
	browser := newTestBrowserSubscription(t)
	keys := newTestWebPushKeys(t, "")
	status, reply := http.StatusCreated, ""
	var transportErr error
	var got *http.Request
	var body []byte
	s := &Server{notifyHTTPClient: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if transportErr != nil {
			return nil, transportErr
		}
		got = r
		body, _ = io.ReadAll(r.Body)
		return stubResponse(status, reply), nil
	})}}
	sub := UserWebPushSubscription{Endpoint: "https://8.8.8.8:8443/push/token", P256dh: browser.p256dh(), Auth: browser.authKey()}

	code, err := s.sendWebPush(context.Background(), keys, sub, []byte(`{"title":"积分不足"}`), NotifyPriorityHigh)
	if err != nil || code != http.StatusCreated {
		t.Fatalf("status=%d err=%v", code, err)
	}
	for header, want := range map[string]string{
		"Content-Encoding": "aes128gcm",
		"Content-Type":     "application/octet-stream",
		"Ttl":              "86400",
		"Urgency":          "high",
	} {
		if v := got.Header.Get(header); v != want {
			t.Fatalf("%s=%q，期望 %q", header, v, want)
		}
	}
	if got.Method != http.MethodPost || got.URL.Path != "/push/token" {
		t.Fatalf("请求 %s %s", got.Method, got.URL.Path)
	}
	claims, public, err := verifyTestVAPID(got.Header.Get("Authorization"))
	if err != nil || claims.Aud != "https://8.8.8.8:8443" || public != keys.Public {
		t.Fatalf("claims=%+v err=%v", claims, err)
	}
	if plain, err := browser.decrypt(body); err != nil || string(plain) != `{"title":"积分不足"}` {
		t.Fatalf("浏览器解密得到 %q，err=%v", plain, err)
	}

	for _, tc := range []struct {
		status int
		reply  string
		want   string
	}{
		{http.StatusGone, "expired", "推送服务返回 410，该浏览器的订阅已失效"},
		{http.StatusForbidden, "bad vapid", "推送服务返回 403：bad vapid"},
	} {
		status, reply = tc.status, tc.reply
		code, err := s.sendWebPush(context.Background(), keys, sub, []byte(`{}`), NotifyPriorityLow)
		if code != tc.status || err == nil || err.Error() != tc.want {
			t.Fatalf("status=%d err=%v", code, err)
		}
	}

	// 网络错误里不能带出推送地址：它相当于这台浏览器的收件凭证。
	transportErr = errors.New("connection refused")
	code, err = s.sendWebPush(context.Background(), keys, sub, []byte(`{}`), NotifyPriorityLow)
	if code != 0 || err == nil || strings.Contains(err.Error(), "/push/token") || !strings.Contains(err.Error(), "connection refused") {
		t.Fatalf("status=%d err=%v", code, err)
	}
	// 发送前再次校验推送地址。
	transportErr, got = nil, nil
	sub.Endpoint = "https://127.0.0.1/push/token"
	if _, err := s.sendWebPush(context.Background(), keys, sub, []byte(`{}`), NotifyPriorityLow); err == nil || got != nil {
		t.Fatalf("应拒绝本机地址：请求=%v err=%v", got, err)
	}
}
