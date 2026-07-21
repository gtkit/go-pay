package alipay_test

import (
	"errors"
	"fmt"

	"github.com/gtkit/go-pay/alipay"
	"github.com/gtkit/go-pay/paymgr"
)

// ExampleNewProvider 展示函数选项模式构造 Provider。
// 配置校验在构造期完成，缺失必填项立即返回可定位的错误。
func ExampleNewProvider() {
	_, err := alipay.NewProvider(
		alipay.WithAppID("2021000000000001"),
		alipay.WithProduction(false),
	)
	fmt.Println(err)
	// Output: alipay: private_key or private_key_path is required
}

// ExampleConfig_Validate 展示配置完整性校验：
// 证书模式三项与普通公钥模式至少配置其一。
func ExampleConfig_Validate() {
	cfg := &alipay.Config{
		AppID:      "2021000000000001",
		PrivateKey: "-----BEGIN RSA PRIVATE KEY-----\n...",
	}
	fmt.Println(cfg.Validate())
	// Output: alipay: either cert paths or alipay_public_key is required
}

// ExampleProvider_ParseNotify 展示回调解析错误的哨兵判断方式：
// 验签失败、身份不符、必返字段缺失等均可用 errors.Is 精确区分。
func ExampleProvider_ParseNotify() {
	// 生产代码中 err 来自 provider.ParseNotify(ctx, r)
	err := fmt.Errorf("%w: missing app_id", paymgr.ErrInvalidNotify)

	switch {
	case errors.Is(err, paymgr.ErrInvalidSign):
		fmt.Println("验签失败，拒绝并返回非 200")
	case errors.Is(err, paymgr.ErrInvalidNotify):
		fmt.Println("非法通知，拒绝并返回非 200")
	}
	// Output: 非法通知，拒绝并返回非 200
}
