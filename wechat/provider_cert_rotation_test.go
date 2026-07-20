package wechat

// 本文件验证平台证书模式下的证书轮换回归：通知验签必须与 API 客户端共享
// downloader 的动态证书源。测试通过 httptest 模拟 /v3/certificates 端点，
// 预注册证书下载器后构造 Provider（不触网），先后用两张不同序列号的
// "平台"证书签名通知，均应通过验签，全程不重建 Provider。
// 所有密钥均为测试运行时生成，不含任何真实凭据。

import (
	"bytes"
	"context"
	"crypto"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/gtkit/go-pay/paymgr"
	"github.com/gtkit/json/v2"

	"github.com/wechatpay-apiv3/wechatpay-go/core"
	"github.com/wechatpay-apiv3/wechatpay-go/core/downloader"
	"github.com/wechatpay-apiv3/wechatpay-go/core/option"
	"github.com/wechatpay-apiv3/wechatpay-go/utils"
)

// rotationMchID 轮换测试专用商户号：downloader 注册在全局单例上按商户号索引，
// 使用独立值避免与其它测试互相污染。
const rotationMchID = "1900009999"

// platformCert 一张模拟平台证书及其签名私钥。
type platformCert struct {
	key    *rsa.PrivateKey
	cert   *x509.Certificate
	serial string
	pem    string
}

func newPlatformCert(t *testing.T, serialNumber int64) *platformCert {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("GenerateKey() error = %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(serialNumber),
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("CreateCertificate() error = %v", err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("ParseCertificate() error = %v", err)
	}
	certPEM := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
	return &platformCert{
		key:    key,
		cert:   cert,
		serial: utils.GetCertificateSerialNumber(*cert),
		pem:    certPEM,
	}
}

// certServer 模拟微信平台证书下载端点，返回内容可在测试中途切换。
type certServer struct {
	t          *testing.T
	apiV3Key   string
	mu         sync.Mutex
	serving    *platformCert // 端点当前下发的证书
	respSigner *platformCert // 响应签名用的证书（轮换时为上一张，nil 表示不签名）
}

// serve 处理 /v3/certificates：证书 PEM 用 APIv3Key AES-256-GCM 加密后返回。
func (s *certServer) serve(w http.ResponseWriter, _ *http.Request) {
	s.mu.Lock()
	serving, signer := s.serving, s.respSigner
	s.mu.Unlock()

	block, err := aes.NewCipher([]byte(s.apiV3Key))
	if err != nil {
		s.t.Errorf("aes.NewCipher() error = %v", err)
		return
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		s.t.Errorf("cipher.NewGCM() error = %v", err)
		return
	}
	const (
		gcmNonce       = "0123456789ab"
		associatedData = "certificate"
	)
	ciphertext := aead.Seal(nil, []byte(gcmNonce), []byte(serving.pem), []byte(associatedData))

	body, err := json.Marshal(map[string]any{
		"data": []map[string]any{{
			"serial_no":      serving.serial,
			"effective_time": time.Now().Add(-time.Hour).Format(time.RFC3339),
			"expire_time":    time.Now().Add(24 * time.Hour).Format(time.RFC3339),
			"encrypt_certificate": map[string]string{
				"algorithm":       "AEAD_AES_256_GCM",
				"nonce":           gcmNonce,
				"associated_data": associatedData,
				"ciphertext":      base64.StdEncoding.EncodeToString(ciphertext),
			},
		}},
	})
	if err != nil {
		s.t.Errorf("json.Marshal() error = %v", err)
		return
	}

	// downloader 首次成功下载后会给自身 client 附加响应验签器，
	// 后续刷新响应必须由其当前持有的证书对应私钥签名（复刻微信轮换语义）。
	if signer != nil {
		timestamp := strconv.FormatInt(time.Now().Unix(), 10)
		const nonce = "rotation-response-nonce"
		message := timestamp + "\n" + nonce + "\n" + string(body) + "\n"
		hashed := sha256.Sum256([]byte(message))
		sig, err := rsa.SignPKCS1v15(rand.Reader, signer.key, crypto.SHA256, hashed[:])
		if err != nil {
			s.t.Errorf("sign response: %v", err)
			return
		}
		w.Header().Set("Wechatpay-Timestamp", timestamp)
		w.Header().Set("Wechatpay-Nonce", nonce)
		w.Header().Set("Wechatpay-Serial", signer.serial)
		w.Header().Set("Wechatpay-Signature", base64.StdEncoding.EncodeToString(sig))
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(body)
}

// rotationNotifyRequest 构造由指定平台证书私钥签名的合法回调请求。
func rotationNotifyRequest(t *testing.T, pc *platformCert, apiV3Key string, plaintext []byte) *http.Request {
	t.Helper()

	block, err := aes.NewCipher([]byte(apiV3Key))
	if err != nil {
		t.Fatalf("aes.NewCipher() error = %v", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatalf("cipher.NewGCM() error = %v", err)
	}
	const (
		gcmNonce       = "0123456789ab"
		associatedData = "transaction"
	)
	ciphertext := aead.Seal(nil, []byte(gcmNonce), plaintext, []byte(associatedData))

	body := mustJSON(t, map[string]any{
		"id":            "EV-ROTATE",
		"create_time":   time.Now().Format(time.RFC3339),
		"event_type":    "TRANSACTION.SUCCESS",
		"resource_type": "encrypt-resource",
		"summary":       "证书轮换测试通知",
		"resource": map[string]string{
			"algorithm":       "AEAD_AES_256_GCM",
			"ciphertext":      base64.StdEncoding.EncodeToString(ciphertext),
			"associated_data": associatedData,
			"nonce":           gcmNonce,
			"original_type":   "transaction",
		},
	})

	req := httptest.NewRequest(http.MethodPost, "https://merchant.example.com/pay/notify", bytes.NewReader(body))
	timestamp := strconv.FormatInt(time.Now().Unix(), 10)
	const headerNonce = "rotation-notify-nonce"
	message := timestamp + "\n" + headerNonce + "\n" + string(body) + "\n"
	hashed := sha256.Sum256([]byte(message))
	sig, err := rsa.SignPKCS1v15(rand.Reader, pc.key, crypto.SHA256, hashed[:])
	if err != nil {
		t.Fatalf("sign notify: %v", err)
	}
	req.Header.Set("Wechatpay-Timestamp", timestamp)
	req.Header.Set("Wechatpay-Nonce", headerNonce)
	req.Header.Set("Wechatpay-Serial", pc.serial)
	req.Header.Set("Wechatpay-Signature", base64.StdEncoding.EncodeToString(sig))
	return req
}

func TestParseNotifyPlatformCertRotation(t *testing.T) {
	merchantKey, _ := sharedTestKeys(t)
	certA := newPlatformCert(t, 0xA1)
	certB := newPlatformCert(t, 0xB2)

	cfg := baseConfig(merchantKey)
	cfg.MchID = rotationMchID
	cfg.WechatPayCertificate = certA.cert // 平台证书模式：本地证书仅做配置校验

	cs := &certServer{t: t, apiV3Key: cfg.MchAPIv3Key, serving: certA}
	mux := http.NewServeMux()
	mux.HandleFunc("/v3/certificates", cs.serve)
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)

	target, err := url.Parse(server.URL)
	if err != nil {
		t.Fatalf("parse test server url: %v", err)
	}

	// 预注册指向模拟端点的证书下载器：注册时立即下载证书 A；
	// NewProviderWithConfig 内部的 WithWechatPayAutoAuthCipher 发现下载器
	// 已存在即复用，不再触网。
	dlClient, err := core.NewClient(t.Context(),
		option.WithMerchantCredential(cfg.MchID, cfg.MchCertSerialNumber, merchantKey),
		option.WithoutValidator(),
		option.WithHTTPClient(&http.Client{Transport: rewriteTransport{target: target}}),
	)
	if err != nil {
		t.Fatalf("core.NewClient() error = %v", err)
	}
	mgr := downloader.MgrInstance()
	if err := mgr.RegisterDownloaderWithClient(t.Context(), dlClient, cfg.MchID, cfg.MchAPIv3Key); err != nil {
		t.Fatalf("RegisterDownloaderWithClient() error = %v", err)
	}
	t.Cleanup(func() { mgr.RemoveDownloader(context.Background(), cfg.MchID) })

	provider, err := NewProviderWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatalf("NewProviderWithConfig() error = %v", err)
	}

	plaintext := testTransactionPlaintext(t, cfg.MchID, cfg.AppID)

	// 轮换前：证书 A 签名的通知通过验签。
	result, err := provider.ParseNotify(t.Context(), rotationNotifyRequest(t, certA, cfg.MchAPIv3Key, plaintext))
	if err != nil {
		t.Fatalf("ParseNotify() with cert A error = %v", err)
	}
	if result.OutTradeNo != "ORD-N-1" {
		t.Fatalf("OutTradeNo = %q, want ORD-N-1", result.OutTradeNo)
	}

	// 模拟微信轮换：端点切换为新序列号证书 B（响应由旧证书 A 签名），
	// 触发一次定时刷新等价的下载。
	cs.mu.Lock()
	cs.serving, cs.respSigner = certB, certA
	cs.mu.Unlock()
	mgr.DownloadCertificates(t.Context())

	// 轮换后：不重建 Provider，证书 B 签名的通知必须通过验签。
	result, err = provider.ParseNotify(t.Context(), rotationNotifyRequest(t, certB, cfg.MchAPIv3Key, plaintext))
	if err != nil {
		t.Fatalf("ParseNotify() with rotated cert B error = %v", err)
	}
	if result.OutTradeNo != "ORD-N-1" {
		t.Fatalf("OutTradeNo = %q, want ORD-N-1", result.OutTradeNo)
	}

	// 未知序列号的伪造证书仍被拒绝，确认动态证书源没有放松验签。
	forged := newPlatformCert(t, 0xC3)
	if _, err := provider.ParseNotify(t.Context(), rotationNotifyRequest(t, forged, cfg.MchAPIv3Key, plaintext)); !errors.Is(err, paymgr.ErrInvalidNotify) {
		t.Fatalf("ParseNotify() with unknown cert error = %v, want ErrInvalidNotify", err)
	}
}

// migrationMchID 迁移测试专用商户号，与轮换测试隔离。
const migrationMchID = "1900008888"

// signedNotifyRequest 构造由任意 RSA 私钥签名、指定序列号头的合法回调请求。
func signedNotifyRequest(t *testing.T, key *rsa.PrivateKey, serial, apiV3Key string, plaintext []byte) *http.Request {
	t.Helper()
	pc := &platformCert{key: key, serial: serial}
	return rotationNotifyRequest(t, pc, apiV3Key, plaintext)
}

func TestParseNotifyPublicKeyMigration(t *testing.T) {
	merchantKey, _ := sharedTestKeys(t)
	platCert := newPlatformCert(t, 0xD4)
	pubKeyPair, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("GenerateKey() error = %v", err)
	}

	cfg := baseConfig(merchantKey)
	cfg.MchID = migrationMchID
	cfg.WechatPayPublicKeyID = testPubKeyID
	cfg.WechatPayPublicKey = &pubKeyPair.PublicKey
	cfg.WechatPayCertificate = platCert.cert // 公钥 + 平台证书 = 灰度迁移期

	// 预注册指向模拟端点的下载器，Provider 构造时经 HasDownloader 短路不触网。
	cs := &certServer{t: t, apiV3Key: cfg.MchAPIv3Key, serving: platCert}
	mux := http.NewServeMux()
	mux.HandleFunc("/v3/certificates", cs.serve)
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	target, err := url.Parse(server.URL)
	if err != nil {
		t.Fatalf("parse test server url: %v", err)
	}
	dlClient, err := core.NewClient(t.Context(),
		option.WithMerchantCredential(cfg.MchID, cfg.MchCertSerialNumber, merchantKey),
		option.WithoutValidator(),
		option.WithHTTPClient(&http.Client{Transport: rewriteTransport{target: target}}),
	)
	if err != nil {
		t.Fatalf("core.NewClient() error = %v", err)
	}
	mgr := downloader.MgrInstance()
	if err := mgr.RegisterDownloaderWithClient(t.Context(), dlClient, cfg.MchID, cfg.MchAPIv3Key); err != nil {
		t.Fatalf("RegisterDownloaderWithClient() error = %v", err)
	}
	t.Cleanup(func() { mgr.RemoveDownloader(context.Background(), cfg.MchID) })

	provider, err := NewProviderWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatalf("NewProviderWithConfig() error = %v", err)
	}

	plaintext := testTransactionPlaintext(t, cfg.MchID, cfg.AppID)

	// 平台证书签名的存量回调通过。
	if _, err := provider.ParseNotify(t.Context(), rotationNotifyRequest(t, platCert, cfg.MchAPIv3Key, plaintext)); err != nil {
		t.Fatalf("ParseNotify() with platform cert error = %v", err)
	}
	// 公钥签名的新回调同样通过。
	if _, err := provider.ParseNotify(t.Context(),
		signedNotifyRequest(t, pubKeyPair, testPubKeyID, cfg.MchAPIv3Key, plaintext)); err != nil {
		t.Fatalf("ParseNotify() with public key error = %v", err)
	}
}

func TestPublicKeyOnlyModeSkipsDownloader(t *testing.T) {
	merchantKey, platformKey := sharedTestKeys(t)

	cfg := baseConfig(merchantKey)
	cfg.MchID = "1900007777" // 独立商户号：断言纯公钥路径不注册下载器
	cfg.WechatPayPublicKeyID = testPubKeyID
	cfg.WechatPayPublicKey = &platformKey.PublicKey

	if _, err := NewProviderWithConfig(t.Context(), cfg); err != nil {
		t.Fatalf("NewProviderWithConfig() error = %v", err)
	}
	if downloader.MgrInstance().HasDownloader(t.Context(), cfg.MchID) {
		t.Fatal("public-key-only provider should not register a certificate downloader")
	}
}
