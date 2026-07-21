package wechat

// BenchmarkParseNotify 覆盖回调热路径：RSA 验签 + AES-256-GCM 解密 +
// JSON 反序列化 + 身份/必返字段校验，反映单实例回调解析吞吐。

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/wechatpay-apiv3/wechatpay-go/core/auth/verifiers"
	"github.com/wechatpay-apiv3/wechatpay-go/core/notify"
)

func BenchmarkParseNotify(b *testing.B) {
	merchantKey, platformKey := sharedTestKeys(b)

	cfg := baseConfig(merchantKey)
	cfg.WechatPayPublicKeyID = testPubKeyID
	cfg.WechatPayPublicKey = &platformKey.PublicKey
	handler, err := notify.NewRSANotifyHandler(
		cfg.MchAPIv3Key,
		verifiers.NewSHA256WithRSAPubkeyVerifier(testPubKeyID, platformKey.PublicKey),
	)
	if err != nil {
		b.Fatalf("notify.NewRSANotifyHandler() error = %v", err)
	}
	p := &Provider{cfg: cfg, notifyHandler: handler}

	// 预生成签名请求，循环内只复制 body 与 header，测量纯解析成本。
	pc := &platformCert{key: platformKey, serial: testPubKeyID}
	proto := rotationNotifyRequest(b, pc, cfg.MchAPIv3Key, testTransactionPlaintext(b, cfg.MchID, cfg.AppID))
	body, err := io.ReadAll(proto.Body)
	if err != nil {
		b.Fatalf("read prototype body: %v", err)
	}
	ctx := b.Context()

	b.ReportAllocs()
	for b.Loop() {
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/notify", bytes.NewReader(body))
		req.Header = proto.Header.Clone()
		if _, err := p.ParseNotify(ctx, req); err != nil {
			b.Fatal(err)
		}
	}
}
