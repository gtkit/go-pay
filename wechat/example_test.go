package wechat_test

import (
	"context"
	"fmt"

	"github.com/gtkit/go-pay/wechat"
)

// ExampleNewProvider 展示函数选项模式构造 Provider。
// 配置校验在构造期完成，缺失必填项立即返回可定位的错误。
func ExampleNewProvider() {
	_, err := wechat.NewProvider(context.Background(),
		wechat.WithAppID("wx1234567890abcdef"),
		wechat.WithMerchant("1900000001", "3775B6A45ACD588826D15E583A95F5DD", "your-apiv3-key-32-characters-lon"),
	)
	fmt.Println(err)
	// Output: wechat: mch_private_key, mch_private_key_pem or mch_private_key_path is required
}

// ExampleConfig_Validate 展示 APIv3 密钥长度前置校验：
// 密钥用于回调报文 AES-256-GCM 解密，必须正好 32 字节。
func ExampleConfig_Validate() {
	cfg := &wechat.Config{
		AppID:               "wx1234567890abcdef",
		MchID:               "1900000001",
		MchCertSerialNumber: "3775B6A45ACD588826D15E583A95F5DD",
		MchAPIv3Key:         "too-short",
	}
	fmt.Println(cfg.Validate())
	// Output: wechat: mch_apiv3_key must be exactly 32 bytes, got 9
}
