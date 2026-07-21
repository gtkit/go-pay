// Package wechat 实现微信支付 APIv3 渠道的统一支付接口。
//
// 它以 paymgr.ChannelWechat 渠道实现 paymgr.Provider，覆盖统一下单
// （APP / JSAPI / 小程序 / Native / H5）、订单查询、关单、退款、退款查询
// 与回调通知的验签解密。验签支持平台证书模式（自动下载轮转）与微信支付
// 公钥模式，两者同时配置时回调按灰度迁移期组合验签；底层基于
// github.com/wechatpay-apiv3/wechatpay-go。
package wechat

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/gtkit/go-pay/paymgr"
	"github.com/gtkit/json/v2"

	"time"

	"github.com/wechatpay-apiv3/wechatpay-go/core"
	"github.com/wechatpay-apiv3/wechatpay-go/core/auth"
	"github.com/wechatpay-apiv3/wechatpay-go/core/auth/verifiers"
	"github.com/wechatpay-apiv3/wechatpay-go/core/downloader"
	"github.com/wechatpay-apiv3/wechatpay-go/core/notify"
	"github.com/wechatpay-apiv3/wechatpay-go/core/option"
	"github.com/wechatpay-apiv3/wechatpay-go/services/payments"
	"github.com/wechatpay-apiv3/wechatpay-go/services/payments/app"
	"github.com/wechatpay-apiv3/wechatpay-go/services/payments/h5"
	"github.com/wechatpay-apiv3/wechatpay-go/services/payments/jsapi"
	"github.com/wechatpay-apiv3/wechatpay-go/services/payments/native"
	"github.com/wechatpay-apiv3/wechatpay-go/services/refunddomestic"
	"github.com/wechatpay-apiv3/wechatpay-go/utils"
)

// Config 微信支付配置
//
// Config 含商户私钥与 APIv3 密钥等敏感凭据。fmt 系列打印（%v / %+v / %s / %#v）
// 经 String / GoString 输出脱敏摘要；但 json.Marshal 与反射遍历仍会暴露
// 字段原文，请勿将 Config 序列化输出。
type Config struct { //nolint:recvcheck // String/GoString 需值接收者以覆盖值与指针两种打印形态，其余方法按惯例用指针
	AppID                    string            // 开放平台应用的 appid（微信开放平台注册的移动应用）
	MchID                    string            // 商户号
	MchCertSerialNumber      string            // 商户证书序列号
	MchAPIv3Key              string            // 商户 APIv3 密钥（用于回调解密）
	MchPrivateKeyPath        string            // 商户私钥文件路径（PEM 格式）
	MchPrivateKeyPEM         string            // 商户私钥 PEM 文本
	MchPrivateKey            *rsa.PrivateKey   // 商户私钥（直接提供则优先）
	WechatPayCertificatePath string            // 微信支付平台证书路径
	WechatPayCertificatePEM  string            // 微信支付平台证书 PEM 文本
	WechatPayCertificate     *x509.Certificate // 微信支付平台证书（直接提供则优先）

	// 微信支付公钥模式（2024 年起微信对新进件商户只下发公钥，不再签发平台证书）。
	// 配置了 WechatPayPublicKeyID 且提供公钥来源之一时，自动启用公钥验签，
	// 不再加载平台证书。商户私钥与商户证书序列号在公钥模式下仍必填（用于请求签名）。
	WechatPayPublicKeyID   string         // 微信支付公钥 ID（形如 PUB_KEY_ID_xxx）
	WechatPayPublicKeyPath string         // 微信支付公钥文件路径（PEM 格式）
	WechatPayPublicKeyPEM  string         // 微信支付公钥 PEM 文本
	WechatPayPublicKey     *rsa.PublicKey // 微信支付公钥（直接提供则优先）
}

// Option 用于函数选项模式配置微信 Provider。
//
// *Config 也实现了该接口，因此旧的结构体配置调用方式仍可继续使用：
//
//	wechat.NewProvider(ctx, &wechat.Config{...})
type Option interface {
	apply(*Config) error
}

type optionFunc func(*Config) error

func (f optionFunc) apply(cfg *Config) error {
	return f(cfg)
}

func (c *Config) apply(dst *Config) error {
	if c == nil {
		return errors.New("wechat: config is required")
	}
	*dst = *c
	return nil
}

// Provider 微信支付提供者（以 APP 支付为主）.
//
// Provider 满足 paymgr.Provider 的并发契约：构造完成后内部状态只读，
// 所有方法可被多个 goroutine 并发调用（平台证书轮换由 SDK 下载器内部加锁管理）。
type Provider struct {
	cfg           *Config
	client        *core.Client
	privateKey    *rsa.PrivateKey
	notifyHandler *notify.Handler
}

// Validate 校验配置完整性.
func (c *Config) Validate() error {
	if c.AppID == "" {
		return errors.New("wechat: app_id is required")
	}
	if c.MchID == "" {
		return errors.New("wechat: mch_id is required")
	}
	if c.MchCertSerialNumber == "" {
		return errors.New("wechat: mch_cert_serial_number is required")
	}
	if c.MchAPIv3Key == "" {
		return errors.New("wechat: mch_apiv3_key is required")
	}
	if len(c.MchAPIv3Key) != 32 {
		return fmt.Errorf("wechat: mch_apiv3_key must be exactly 32 bytes, got %d", len(c.MchAPIv3Key))
	}
	if c.MchPrivateKey == nil && c.MchPrivateKeyPEM == "" && c.MchPrivateKeyPath == "" {
		return errors.New("wechat: mch_private_key, mch_private_key_pem or mch_private_key_path is required")
	}
	hasCert := c.hasPlatformCertSource()
	hasPublicKey := c.hasPublicKeySource()
	if hasPublicKey && c.WechatPayPublicKeyID == "" {
		return errors.New("wechat: wechat_pay_public_key_id is required when a wechat pay public key is provided")
	}
	if !hasCert && !hasPublicKey {
		return errors.New("wechat: platform certificate (wechatpay_certificate/_pem/_path) " +
			"or wechat pay public key (wechat_pay_public_key/_pem/_path) is required")
	}
	return nil
}

// String 实现 fmt.Stringer，输出脱敏后的配置摘要：密钥显示 "****"，
// 证书与已解析密钥等大块内容仅标注 <set>，路径与 ID 原样输出。
//
// 脱敏仅对 fmt 系列打印生效，json.Marshal 与反射遍历仍会暴露原文；
// Config 新增字段时需同步维护本方法。
func (c Config) String() string {
	return fmt.Sprintf("wechat.Config{AppID:%q, MchID:%q, MchCertSerialNumber:%q, MchAPIv3Key:%s, "+
		"MchPrivateKeyPath:%q, MchPrivateKeyPEM:%s, MchPrivateKey:%s, "+
		"WechatPayCertificatePath:%q, WechatPayCertificatePEM:%s, WechatPayCertificate:%s, "+
		"WechatPayPublicKeyID:%q, WechatPayPublicKeyPath:%q, WechatPayPublicKeyPEM:%s, WechatPayPublicKey:%s}",
		c.AppID, c.MchID, c.MchCertSerialNumber, redact(c.MchAPIv3Key),
		c.MchPrivateKeyPath, redact(c.MchPrivateKeyPEM), presence(c.MchPrivateKey != nil),
		c.WechatPayCertificatePath, presence(c.WechatPayCertificatePEM != ""), presence(c.WechatPayCertificate != nil),
		c.WechatPayPublicKeyID, c.WechatPayPublicKeyPath, presence(c.WechatPayPublicKeyPEM != ""), presence(c.WechatPayPublicKey != nil))
}

// GoString 实现 fmt.GoStringer，%#v 同样输出脱敏摘要。
func (c Config) GoString() string { return c.String() }

// redact 敏感字段脱敏：空值显示 ""，非空显示 "****"。
func redact(s string) string {
	if s == "" {
		return `""`
	}
	return `"****"`
}

// presence 大块内容仅标注是否已配置。
func presence(set bool) string {
	if set {
		return "<set>"
	}
	return "<nil>"
}

// hasPublicKeySource 报告是否提供了微信支付公钥来源（对象 / PEM / 路径任一）。
func (c *Config) hasPublicKeySource() bool {
	return c.WechatPayPublicKey != nil || c.WechatPayPublicKeyPEM != "" || c.WechatPayPublicKeyPath != ""
}

// hasPlatformCertSource 报告是否提供了平台证书来源（对象 / PEM / 路径任一）。
func (c *Config) hasPlatformCertSource() bool {
	return c.WechatPayCertificate != nil || c.WechatPayCertificatePEM != "" || c.WechatPayCertificatePath != ""
}

// usePublicKey 报告是否启用微信支付公钥验签模式。
//
// 配置了公钥 ID 且提供了公钥来源之一时返回 true，否则沿用平台证书模式。
func (c *Config) usePublicKey() bool {
	return c.WechatPayPublicKeyID != "" && c.hasPublicKeySource()
}

// WithAppID 设置微信应用 AppID。
func WithAppID(appID string) Option {
	return optionFunc(func(cfg *Config) error {
		cfg.AppID = appID
		return nil
	})
}

// WithMerchant 设置微信商户信息。
func WithMerchant(mchID, certSerialNumber, apiV3Key string) Option {
	return optionFunc(func(cfg *Config) error {
		cfg.MchID = mchID
		cfg.MchCertSerialNumber = certSerialNumber
		cfg.MchAPIv3Key = apiV3Key
		return nil
	})
}

// WithMerchantPrivateKeyPath 通过文件路径设置商户私钥。
func WithMerchantPrivateKeyPath(path string) Option {
	return optionFunc(func(cfg *Config) error {
		cfg.MchPrivateKeyPath = path
		return nil
	})
}

// WithMerchantPrivateKeyPEM 通过 PEM 文本设置商户私钥。
func WithMerchantPrivateKeyPEM(privateKeyPEM string) Option {
	return optionFunc(func(cfg *Config) error {
		cfg.MchPrivateKeyPEM = privateKeyPEM
		return nil
	})
}

// WithMerchantPrivateKey 直接设置已解析的商户私钥。
func WithMerchantPrivateKey(privateKey *rsa.PrivateKey) Option {
	return optionFunc(func(cfg *Config) error {
		cfg.MchPrivateKey = privateKey
		return nil
	})
}

// WithPlatformCertificatePath 通过文件路径设置微信支付平台证书。
func WithPlatformCertificatePath(path string) Option {
	return optionFunc(func(cfg *Config) error {
		cfg.WechatPayCertificatePath = path
		return nil
	})
}

// WithPlatformCertificatePEM 通过 PEM 文本设置微信支付平台证书。
func WithPlatformCertificatePEM(certificatePEM string) Option {
	return optionFunc(func(cfg *Config) error {
		cfg.WechatPayCertificatePEM = certificatePEM
		return nil
	})
}

// WithPlatformCertificate 直接设置已解析的平台证书。
func WithPlatformCertificate(certificate *x509.Certificate) Option {
	return optionFunc(func(cfg *Config) error {
		cfg.WechatPayCertificate = certificate
		return nil
	})
}

// WithPublicKeyID 设置微信支付公钥 ID（形如 PUB_KEY_ID_xxx）。
//
// 与 WithPublicKey/WithPublicKeyPEM/WithPublicKeyPath 配合使用以启用公钥验签模式。
func WithPublicKeyID(keyID string) Option {
	return optionFunc(func(cfg *Config) error {
		cfg.WechatPayPublicKeyID = keyID
		return nil
	})
}

// WithPublicKeyPath 通过文件路径设置微信支付公钥。
func WithPublicKeyPath(path string) Option {
	return optionFunc(func(cfg *Config) error {
		cfg.WechatPayPublicKeyPath = path
		return nil
	})
}

// WithPublicKeyPEM 通过 PEM 文本设置微信支付公钥。
func WithPublicKeyPEM(publicKeyPEM string) Option {
	return optionFunc(func(cfg *Config) error {
		cfg.WechatPayPublicKeyPEM = publicKeyPEM
		return nil
	})
}

// WithPublicKey 直接设置已解析的微信支付公钥。
func WithPublicKey(publicKey *rsa.PublicKey) Option {
	return optionFunc(func(cfg *Config) error {
		cfg.WechatPayPublicKey = publicKey
		return nil
	})
}

// NewProvider 创建微信支付提供者.
//
// 初始化时会自动注册平台证书下载器，后续自动轮转平台证书。
func NewProvider(ctx context.Context, opts ...Option) (*Provider, error) {
	cfg := &Config{}
	for _, opt := range opts {
		if opt == nil {
			continue
		}
		if err := opt.apply(cfg); err != nil {
			return nil, err
		}
	}
	return NewProviderWithConfig(ctx, cfg)
}

// NewProviderWithConfig 使用结构体配置创建微信支付提供者。
//
// 传入的 cfg 会被值拷贝，Provider 构造后修改原 Config 的字段不影响其行为；
// 指针字段（私钥、证书、公钥）指向的对象仍与调用方共享，构造后请勿原地修改。
//
// 平台证书模式（含公钥+平台证书的迁移期配置）依赖 SDK 的证书下载器，
// 下载器在进程内按商户号全局复用：同一商户号重复创建 Provider 时沿用
// 首次注册的商户私钥与 APIv3 密钥。更换 MchAPIv3Key、商户私钥或商户
// 证书序列号后必须重启进程，否则证书下载与回调解密仍使用旧凭据。
func NewProviderWithConfig(ctx context.Context, cfg *Config) (*Provider, error) {
	if cfg == nil {
		return nil, errors.New("wechat: config is required")
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	cfgCopy := *cfg
	cfg = &cfgCopy

	// 加载商户私钥
	privateKey, err := resolvePrivateKey(cfg)
	if err != nil {
		return nil, fmt.Errorf("wechat: load private key: %w", err)
	}

	// 根据配置自动选择验签模式：配置了微信支付公钥则走公钥模式，否则走平台证书模式。
	// 两种 AuthCipher 都一次性完成请求签名、应答验签与敏感信息加解密的注册。
	clientOption, verifier, err := buildAuthCipher(ctx, cfg, privateKey)
	if err != nil {
		return nil, err
	}

	client, err := core.NewClient(ctx, clientOption)
	if err != nil {
		return nil, fmt.Errorf("wechat: init client: %w", err)
	}

	p := &Provider{
		cfg:        cfg,
		client:     client,
		privateKey: privateKey,
	}

	// 回调通知处理器：使用与请求验签一致的 verifier。
	p.notifyHandler, err = notify.NewRSANotifyHandler(cfg.MchAPIv3Key, verifier)
	if err != nil {
		return nil, fmt.Errorf("wechat: init notify handler: %w", err)
	}

	return p, nil
}

// buildAuthCipher 按配置选择验签模式，返回 Client 初始化选项与回调验签器。
//
// 公钥模式使用 option.WithWechatPayPublicKeyAuthCipher + NewSHA256WithRSAPubkeyVerifier；
// 若同时配置了平台证书（灰度迁移期），回调验签器改用组合验签器，平台证书
// 签名的存量回调与公钥签名的新回调均可通过；完全切换后移除平台证书配置
// 即回到纯公钥路径。
// 平台证书模式使用 option.WithWechatPayAutoAuthCipher（自动下载并轮转平台证书），
// 回调验签器复用其注册的证书下载器的动态证书源，与 API 应答验签共享同一来源，
// 平台证书轮换后新序列号证书无需重建 Provider 即可生效。
func buildAuthCipher(ctx context.Context, cfg *Config, privateKey *rsa.PrivateKey) (core.ClientOption, auth.Verifier, error) {
	if cfg.usePublicKey() { //nolint:nestif // 顺序加载/透传链，嵌套即业务步骤，拆分徒增跳转
		publicKey, err := resolvePublicKey(cfg)
		if err != nil {
			return nil, nil, fmt.Errorf("wechat: load public key: %w", err)
		}
		opt := option.WithWechatPayPublicKeyAuthCipher(
			cfg.MchID,
			cfg.MchCertSerialNumber,
			privateKey,
			cfg.WechatPayPublicKeyID,
			publicKey,
		)
		if cfg.hasPlatformCertSource() {
			// 平台证书→公钥灰度迁移期：微信侧回调可能仍由平台证书签名，
			// 通知验签需同时支持两种签名。证书侧使用下载器动态证书源，
			// 避免迁移期间证书轮换导致的静态快照失效。
			if _, err := resolvePlatformCertificate(cfg); err != nil {
				return nil, nil, fmt.Errorf("wechat: load platform cert: %w", err)
			}
			mgr := downloader.MgrInstance()
			if !mgr.HasDownloader(ctx, cfg.MchID) {
				if err := mgr.RegisterDownloaderWithPrivateKey(
					ctx, privateKey, cfg.MchCertSerialNumber, cfg.MchID, cfg.MchAPIv3Key,
				); err != nil {
					return nil, nil, fmt.Errorf("wechat: register cert downloader for migration: %w", err)
				}
			}
			combined := verifiers.NewSHA256WithRSACombinedVerifier(
				mgr.GetCertificateVisitor(cfg.MchID), cfg.WechatPayPublicKeyID, *publicKey,
			)
			return opt, combined, nil
		}
		return opt, verifiers.NewSHA256WithRSAPubkeyVerifier(cfg.WechatPayPublicKeyID, *publicKey), nil
	}

	// 本地平台证书仅做配置解析校验，不作为验签依据：启动时快照无法覆盖
	// 微信轮换后的新序列号证书，会导致轮换后回调验签持续失败。
	if _, err := resolvePlatformCertificate(cfg); err != nil {
		return nil, nil, fmt.Errorf("wechat: load platform cert: %w", err)
	}
	opt := option.WithWechatPayAutoAuthCipher(
		cfg.MchID,
		cfg.MchCertSerialNumber,
		privateKey,
		cfg.MchAPIv3Key,
	)
	certificateVisitor := downloader.MgrInstance().GetCertificateVisitor(cfg.MchID)
	return opt, verifiers.NewSHA256WithRSAVerifier(certificateVisitor), nil
}

// Channel 实现 paymgr.Provider 接口.
func (p *Provider) Channel() paymgr.Channel {
	return paymgr.ChannelWechat
}

// UnifiedOrder 统一下单
//
// 当前支持 APP、JSAPI、小程序/公众号、Native 扫码和 H5 支付。
func (p *Provider) UnifiedOrder(ctx context.Context, req *paymgr.UnifiedOrderRequest) (*paymgr.UnifiedOrderResponse, error) { //nolint:cyclop,gocognit // 渠道适配为平铺顺序分支，属本质复杂度，拆分徒增跳转
	if err := req.Validate(); err != nil {
		return nil, err
	}
	resp := &paymgr.UnifiedOrderResponse{
		Channel: paymgr.ChannelWechat,
	}

	// 过期时间
	var timeExpire *time.Time
	if !req.ExpireAt.IsZero() {
		timeExpire = &req.ExpireAt
	}

	// 附加数据（JSON 序列化后存入 attach 字段，回调时原样返回）
	var attach *string
	if len(req.Metadata) > 0 {
		data, err := json.Marshal(req.Metadata)
		if err != nil {
			return nil, fmt.Errorf("wechat: marshal metadata: %w", err)
		}
		attach = core.String(string(data))
	}

	switch req.TradeType {
	case paymgr.TradeTypeApp:
		svc := app.AppApiService{Client: p.client}

		result, _, err := svc.Prepay(ctx, app.PrepayRequest{
			Appid:       core.String(p.cfg.AppID),
			Mchid:       core.String(p.cfg.MchID),
			Description: core.String(req.Subject),
			OutTradeNo:  core.String(req.OutTradeNo),
			TimeExpire:  timeExpire,
			Attach:      attach,
			NotifyUrl:   core.String(req.NotifyURL),
			Amount: &app.Amount{
				Total:    core.Int64(req.TotalAmount),
				Currency: core.String("CNY"),
			},
		})
		if err != nil {
			return nil, wrapWechatError(err)
		}
		resp.PrepayID = derefString(result.PrepayId)

		// 生成 APP 调起支付的签名参数；prepay_id 缺失时不签名，
		// 避免下发一份签了名但必然调起失败的空参数
		if resp.PrepayID != "" {
			appParams, err := p.buildAppPayParams(resp.PrepayID)
			if err != nil {
				return nil, fmt.Errorf("wechat: build app pay params: %w", err)
			}
			resp.AppParams = appParams
		}

	case paymgr.TradeTypeJSAPI:
		if req.OpenID == "" {
			return nil, fmt.Errorf("%w: openid is required for wechat jsapi", paymgr.ErrInvalidParam)
		}

		svc := jsapi.JsapiApiService{Client: p.client}
		result, _, err := svc.Prepay(ctx, jsapi.PrepayRequest{
			Appid:       core.String(p.cfg.AppID),
			Mchid:       core.String(p.cfg.MchID),
			Description: core.String(req.Subject),
			OutTradeNo:  core.String(req.OutTradeNo),
			TimeExpire:  timeExpire,
			Attach:      attach,
			NotifyUrl:   core.String(req.NotifyURL),
			Amount: &jsapi.Amount{
				Total:    core.Int64(req.TotalAmount),
				Currency: core.String("CNY"),
			},
			Payer: &jsapi.Payer{
				Openid: core.String(req.OpenID),
			},
		})
		if err != nil {
			return nil, wrapWechatError(err)
		}
		resp.PrepayID = derefString(result.PrepayId)

		if resp.PrepayID != "" {
			jsapiParams, err := p.buildJSAPIPayParams(resp.PrepayID)
			if err != nil {
				return nil, fmt.Errorf("wechat: build jsapi pay params: %w", err)
			}
			resp.JSAPIParams = jsapiParams
		}

	case paymgr.TradeTypeNative:
		svc := native.NativeApiService{Client: p.client}
		result, _, err := svc.Prepay(ctx, native.PrepayRequest{
			Appid:       core.String(p.cfg.AppID),
			Mchid:       core.String(p.cfg.MchID),
			Description: core.String(req.Subject),
			OutTradeNo:  core.String(req.OutTradeNo),
			TimeExpire:  timeExpire,
			Attach:      attach,
			NotifyUrl:   core.String(req.NotifyURL),
			Amount: &native.Amount{
				Total:    core.Int64(req.TotalAmount),
				Currency: core.String("CNY"),
			},
		})
		if err != nil {
			return nil, wrapWechatError(err)
		}
		resp.CodeURL = derefString(result.CodeUrl)

	case paymgr.TradeTypeH5:
		if req.ClientIP == "" {
			return nil, fmt.Errorf("%w: client_ip is required for wechat h5", paymgr.ErrInvalidParam)
		}

		svc := h5.H5ApiService{Client: p.client}
		result, _, err := svc.Prepay(ctx, h5.PrepayRequest{
			Appid:       core.String(p.cfg.AppID),
			Mchid:       core.String(p.cfg.MchID),
			Description: core.String(req.Subject),
			OutTradeNo:  core.String(req.OutTradeNo),
			TimeExpire:  timeExpire,
			Attach:      attach,
			NotifyUrl:   core.String(req.NotifyURL),
			Amount: &h5.Amount{
				Total:    core.Int64(req.TotalAmount),
				Currency: core.String("CNY"),
			},
			SceneInfo: buildH5SceneInfo(req),
		})
		if err != nil {
			return nil, wrapWechatError(err)
		}
		resp.H5URL = derefString(result.H5Url)

	default:
		return nil, fmt.Errorf("%w: wechat provider supports app, jsapi, native and h5, got %s",
			paymgr.ErrUnsupportedType, req.TradeType)
	}

	return resp, nil
}

// QueryOrder 查询订单
//
// 使用 app.AppApiService 查询，返回通用 pays.Transaction。
// 微信支付的查询 API 与支付方式无关，底层调用相同的 endpoint。
func (p *Provider) QueryOrder(ctx context.Context, req *paymgr.QueryOrderRequest) (*paymgr.QueryOrderResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	svc := app.AppApiService{Client: p.client}

	var (
		result *payments.Transaction
		err    error
	)

	if req.TransactionID != "" {
		result, _, err = svc.QueryOrderById(ctx, app.QueryOrderByIdRequest{
			Mchid:         core.String(p.cfg.MchID),
			TransactionId: core.String(req.TransactionID),
		})
	} else {
		result, _, err = svc.QueryOrderByOutTradeNo(ctx, app.QueryOrderByOutTradeNoRequest{
			Mchid:      core.String(p.cfg.MchID),
			OutTradeNo: core.String(req.OutTradeNo),
		})
	}
	if err != nil {
		return nil, wrapWechatError(err)
	}

	resp := &paymgr.QueryOrderResponse{
		Channel:       paymgr.ChannelWechat,
		OutTradeNo:    derefString(result.OutTradeNo),
		TransactionID: derefString(result.TransactionId),
		TradeStatus:   mapWechatTradeState(derefString(result.TradeState)),
	}

	if result.Amount != nil {
		resp.TotalAmount = derefInt64(result.Amount.Total)
	}

	if result.SuccessTime != nil {
		t, err := parseTime(*result.SuccessTime)
		if err != nil {
			return nil, fmt.Errorf("wechat: parse success_time: %v", err)
		}
		resp.PaidAt = t
	}

	// APP 支付场景下 Payer 中的 openid 是用户在开放平台下的 openid
	if result.Payer != nil && result.Payer.Openid != nil {
		resp.BuyerID = *result.Payer.Openid
	}

	return resp, nil
}

// CloseOrder 关闭订单.
func (p *Provider) CloseOrder(ctx context.Context, req *paymgr.CloseOrderRequest) error {
	if err := req.Validate(); err != nil {
		return err
	}
	svc := app.AppApiService{Client: p.client}
	_, err := svc.CloseOrder(ctx, app.CloseOrderRequest{
		Mchid:      core.String(p.cfg.MchID),
		OutTradeNo: core.String(req.OutTradeNo),
	})
	if err != nil {
		return wrapWechatError(err)
	}

	return nil
}

// Refund 申请退款
//
// 退款接口与支付方式无关，使用 refunddomestic 包。
func (p *Provider) Refund(ctx context.Context, req *paymgr.RefundRequest) (*paymgr.RefundResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	svc := refunddomestic.RefundsApiService{Client: p.client}

	createReq := refunddomestic.CreateRequest{
		OutRefundNo: core.String(req.OutRefundNo),
		Reason:      core.String(req.Reason),
		NotifyUrl:   core.String(req.NotifyURL),
		Amount: &refunddomestic.AmountReq{
			Refund:   core.Int64(req.RefundAmount),
			Total:    core.Int64(req.TotalAmount),
			Currency: core.String("CNY"),
		},
	}

	if req.TransactionID != "" {
		createReq.TransactionId = core.String(req.TransactionID)
	} else {
		createReq.OutTradeNo = core.String(req.OutTradeNo)
	}

	result, _, err := svc.Create(ctx, createReq)
	if err != nil {
		return nil, wrapWechatError(err)
	}

	resp := &paymgr.RefundResponse{
		Channel:     paymgr.ChannelWechat,
		OutRefundNo: derefString(result.OutRefundNo),
		RefundID:    derefString(result.RefundId),
	}
	if result.Amount != nil {
		resp.RefundAmount = derefInt64(result.Amount.Refund)
	}
	return resp, nil
}

// QueryRefund 查询退款
//
// 通过商户退款单号查询退款状态，调用 refunddomestic.QueryByOutRefundNo。
func (p *Provider) QueryRefund(ctx context.Context, req *paymgr.QueryRefundRequest) (*paymgr.QueryRefundResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	svc := refunddomestic.RefundsApiService{Client: p.client}

	result, _, err := svc.QueryByOutRefundNo(ctx, refunddomestic.QueryByOutRefundNoRequest{
		OutRefundNo: core.String(req.OutRefundNo),
	})
	if err != nil {
		return nil, wrapWechatError(err)
	}

	resp := &paymgr.QueryRefundResponse{
		Channel:       paymgr.ChannelWechat,
		OutRefundNo:   derefString(result.OutRefundNo),
		OutTradeNo:    derefString(result.OutTradeNo),
		TransactionID: derefString(result.TransactionId),
		RefundID:      derefString(result.RefundId),
		RefundStatus:  mapWechatRefundStatus(result.Status),
	}
	if result.Amount != nil {
		resp.RefundAmount = derefInt64(result.Amount.Refund)
		resp.TotalAmount = derefInt64(result.Amount.Total)
	}
	if result.SuccessTime != nil {
		resp.RefundedAt = *result.SuccessTime
	}
	return resp, nil
}

// maxNotifyBytes 限制单次通知请求体读取上限，防止异常请求耗尽内存。
const maxNotifyBytes = 1 << 20 // 1 MiB

// ParseNotify 解析异步通知
//
// 回调通知的 Transaction 结构与支付方式无关（APP/JSAPI/Native 共用同一格式），
// 使用 pays.Transaction 通用结构体。
func (p *Provider) ParseNotify(ctx context.Context, r *http.Request) (*paymgr.NotifyResult, error) { //nolint:cyclop // 渠道适配为平铺顺序分支，属本质复杂度，拆分徒增跳转
	if p.notifyHandler == nil {
		return nil, errors.New("wechat: notify handler not initialized")
	}
	if r == nil || r.Body == nil {
		return nil, fmt.Errorf("%w: nil request", paymgr.ErrInvalidNotify)
	}
	r.Body = http.MaxBytesReader(nil, r.Body, maxNotifyBytes)

	// 解析并验签回调通知，解密后反序列化为 payments.Transaction
	var transaction payments.Transaction
	notifyReq, err := p.notifyHandler.ParseNotifyRequest(ctx, r, &transaction)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", paymgr.ErrInvalidNotify, err)
	}

	// 验签只证明通知出自微信支付；还需确认事件类型与商户/应用身份，
	// 防止退款通知错投支付端点、或同商户号下其它应用的通知被错误接受。
	if !strings.HasPrefix(notifyReq.EventType, "TRANSACTION.") {
		return nil, fmt.Errorf("%w: unexpected event_type %q for payment notify", paymgr.ErrInvalidNotify, notifyReq.EventType)
	}
	if mchID := derefString(transaction.Mchid); mchID == "" {
		return nil, fmt.Errorf("%w: missing mchid", paymgr.ErrInvalidNotify)
	} else if mchID != p.cfg.MchID {
		return nil, fmt.Errorf("%w: mchid mismatch, got %q", paymgr.ErrInvalidNotify, mchID)
	}
	if appID := derefString(transaction.Appid); appID == "" {
		return nil, fmt.Errorf("%w: missing appid", paymgr.ErrInvalidNotify)
	} else if appID != p.cfg.AppID {
		return nil, fmt.Errorf("%w: appid mismatch, got %q", paymgr.ErrInvalidNotify, appID)
	}

	result := &paymgr.NotifyResult{
		Channel:       paymgr.ChannelWechat,
		OutTradeNo:    derefString(transaction.OutTradeNo),
		TransactionID: derefString(transaction.TransactionId),
		TradeStatus:   mapWechatTradeState(derefString(transaction.TradeState)),
	}

	if transaction.Amount != nil {
		result.TotalAmount = derefInt64(transaction.Amount.Total)
	}

	// 商户订单号为通知必返字段；交易成功时渠道交易号与正金额缺一不可，
	// 缺失说明报文异常，不得作为入账依据。
	if result.OutTradeNo == "" {
		return nil, fmt.Errorf("%w: missing out_trade_no", paymgr.ErrInvalidNotify)
	}
	if result.TradeStatus == paymgr.TradeStatusPaid {
		if result.TransactionID == "" {
			return nil, fmt.Errorf("%w: missing transaction_id on success notify", paymgr.ErrInvalidNotify)
		}
		if result.TotalAmount <= 0 {
			return nil, fmt.Errorf("%w: missing or non-positive amount.total on success notify", paymgr.ErrInvalidNotify)
		}
	}

	if transaction.SuccessTime != nil {
		t, err := parseTime(*transaction.SuccessTime)
		if err != nil {
			return nil, fmt.Errorf("%w: parse success_time: %v", paymgr.ErrInvalidNotify, err)
		}
		result.PaidAt = t
	}

	if transaction.Payer != nil && transaction.Payer.Openid != nil {
		result.BuyerID = *transaction.Payer.Openid
	}

	// 解析附加数据
	if transaction.Attach != nil && *transaction.Attach != "" {
		metadata := make(map[string]string)
		if err := json.Unmarshal([]byte(*transaction.Attach), &metadata); err == nil {
			result.Metadata = metadata
		}
	}

	return result, nil
}

// refundNotifyResource 微信退款异步通知解密后的业务数据体。
//
// 官方字段定义参考 https://pay.weixin.qq.com/doc/v3/merchant/4012791449。
// 注意退款通知中状态字段名为 refund_status，与 QueryRefund 响应中的
// status 字段不同，因此不能直接复用 refunddomestic.Refund。
type refundNotifyResource struct {
	Mchid               string `json:"mchid"`
	OutTradeNo          string `json:"out_trade_no"`
	TransactionID       string `json:"transaction_id"`
	OutRefundNo         string `json:"out_refund_no"`
	RefundID            string `json:"refund_id"`
	RefundStatus        string `json:"refund_status"`
	SuccessTime         string `json:"success_time"`
	UserReceivedAccount string `json:"user_received_account"`
	Amount              struct {
		Total       int64 `json:"total"`
		Refund      int64 `json:"refund"`
		PayerTotal  int64 `json:"payer_total"`
		PayerRefund int64 `json:"payer_refund"`
	} `json:"amount"`
}

// ParseRefundNotify 解析退款异步通知
//
// 微信退款通知的 event_type 为 REFUND.SUCCESS / REFUND.ABNORMAL / REFUND.CLOSED，
// resource 解密后的 JSON 字段与支付通知不同（状态字段名为 refund_status）。
func (p *Provider) ParseRefundNotify(ctx context.Context, r *http.Request) (*paymgr.RefundNotifyResult, error) {
	if p.notifyHandler == nil {
		return nil, errors.New("wechat: notify handler not initialized")
	}
	if r == nil || r.Body == nil {
		return nil, fmt.Errorf("%w: nil request", paymgr.ErrInvalidNotify)
	}
	r.Body = http.MaxBytesReader(nil, r.Body, maxNotifyBytes)

	var res refundNotifyResource
	notifyReq, err := p.notifyHandler.ParseNotifyRequest(ctx, r, &res)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", paymgr.ErrInvalidNotify, err)
	}

	// 校验事件类型与商户身份，防止支付通知错投退款端点或跨商户通知被接受。
	if !strings.HasPrefix(notifyReq.EventType, "REFUND.") {
		return nil, fmt.Errorf("%w: unexpected event_type %q for refund notify", paymgr.ErrInvalidNotify, notifyReq.EventType)
	}
	if res.Mchid == "" {
		return nil, fmt.Errorf("%w: missing mchid", paymgr.ErrInvalidNotify)
	}
	if res.Mchid != p.cfg.MchID {
		return nil, fmt.Errorf("%w: mchid mismatch, got %q", paymgr.ErrInvalidNotify, res.Mchid)
	}

	// 解密成功不代表报文完整：退款单定位字段与正金额缺一不可，
	// 缺失说明报文异常，不得作为退款入账依据。
	if res.OutTradeNo == "" {
		return nil, fmt.Errorf("%w: missing out_trade_no", paymgr.ErrInvalidNotify)
	}
	if res.OutRefundNo == "" {
		return nil, fmt.Errorf("%w: missing out_refund_no", paymgr.ErrInvalidNotify)
	}
	if res.RefundStatus == "" {
		return nil, fmt.Errorf("%w: missing refund_status", paymgr.ErrInvalidNotify)
	}
	if res.Amount.Refund <= 0 {
		return nil, fmt.Errorf("%w: missing or non-positive amount.refund", paymgr.ErrInvalidNotify)
	}

	result := &paymgr.RefundNotifyResult{
		Channel:             paymgr.ChannelWechat,
		OutTradeNo:          res.OutTradeNo,
		TransactionID:       res.TransactionID,
		OutRefundNo:         res.OutRefundNo,
		RefundID:            res.RefundID,
		RefundStatus:        mapWechatRefundStatusString(res.RefundStatus),
		RefundAmount:        res.Amount.Refund,
		TotalAmount:         res.Amount.Total,
		UserReceivedAccount: res.UserReceivedAccount,
	}
	if res.SuccessTime != "" {
		t, err := parseTime(res.SuccessTime)
		if err != nil {
			return nil, fmt.Errorf("%w: parse success_time: %v", paymgr.ErrInvalidNotify, err)
		}
		result.RefundedAt = t
	}
	return result, nil
}

// ACKNotify 回写成功响应
//
// 微信支付回调需返回 HTTP 200 + JSON body:
//
//	{"code":"SUCCESS","message":"OK"}
func (p *Provider) ACKNotify(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`{"code":"SUCCESS","message":"OK"}`))
}

// --- APP 调起支付参数构建 ---

// buildAppPayParams 生成 APP 调起微信支付所需的完整签名参数
//
// APP 端 SDK 需要以下字段:
//   - appid:     应用ID
//   - partnerid: 商户号
//   - prepayid:  预支付交易会话ID
//   - package:   固定值 "Sign=WXPay"
//   - noncestr:  随机字符串
//   - timestamp: 时间戳（秒级）
//   - sign:      SHA256withRSA 签名
//
// 签名串拼接格式（每行一个字段，以 \n 结尾）:
//
//	appid\ntimestamp\nnoncestr\nprepayid\n
//
// 参考文档: https://pay.weixin.qq.com/doc/v3/merchant/4012791455
func (p *Provider) buildAppPayParams(prepayID string) (string, error) {
	timestamp := strconv.FormatInt(time.Now().Unix(), 10)
	nonceStr, err := generateNonceStr()
	if err != nil {
		return "", fmt.Errorf("generate nonce: %w", err)
	}

	// 构造待签名字符串
	message := p.cfg.AppID + "\n" + timestamp + "\n" + nonceStr + "\n" + prepayID + "\n"

	// 使用商户私钥进行 SHA256withRSA 签名
	hashed := sha256.Sum256([]byte(message))
	signature, err := rsa.SignPKCS1v15(rand.Reader, p.privateKey, crypto.SHA256, hashed[:])
	if err != nil {
		return "", fmt.Errorf("rsa sign: %w", err)
	}
	sign := base64.StdEncoding.EncodeToString(signature)

	// 返回 JSON 格式，APP 端解析后直接传给微信 SDK
	params := map[string]string{
		"appid":     p.cfg.AppID,
		"partnerid": p.cfg.MchID,
		"prepayid":  prepayID,
		"package":   "Sign=WXPay",
		"noncestr":  nonceStr,
		"timestamp": timestamp,
		"sign":      sign,
	}

	data, err := json.Marshal(params)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

// buildJSAPIPayParams 生成 JSAPI 调起微信支付所需的签名参数。
func (p *Provider) buildJSAPIPayParams(prepayID string) (string, error) {
	timestamp := strconv.FormatInt(time.Now().Unix(), 10)
	nonceStr, err := generateNonceStr()
	if err != nil {
		return "", fmt.Errorf("generate nonce: %w", err)
	}

	packageValue := "prepay_id=" + prepayID
	message := p.cfg.AppID + "\n" + timestamp + "\n" + nonceStr + "\n" + packageValue + "\n"
	hashed := sha256.Sum256([]byte(message))
	signature, err := rsa.SignPKCS1v15(rand.Reader, p.privateKey, crypto.SHA256, hashed[:])
	if err != nil {
		return "", fmt.Errorf("rsa sign: %w", err)
	}

	params := map[string]string{
		"appId":     p.cfg.AppID,
		"timeStamp": timestamp,
		"nonceStr":  nonceStr,
		"package":   packageValue,
		"signType":  "RSA",
		"paySign":   base64.StdEncoding.EncodeToString(signature),
	}

	data, err := json.Marshal(params)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

// --- 内部辅助函数 ---

func buildH5SceneInfo(req *paymgr.UnifiedOrderRequest) *h5.SceneInfo {
	return &h5.SceneInfo{
		PayerClientIp: core.String(req.ClientIP),
		H5Info: &h5.H5Info{
			Type: core.String("Wap"),
		},
	}
}

// generateNonceStr 生成 32 位随机字符串.
func generateNonceStr() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// mapWechatRefundStatus 将 QueryRefund 返回的 Status 指针映射为统一退款状态.
func mapWechatRefundStatus(s *refunddomestic.Status) paymgr.RefundStatus {
	if s == nil {
		return paymgr.RefundStatusError
	}
	return mapWechatRefundStatusString(string(*s))
}

// mapWechatRefundStatusString 将微信退款状态字符串映射为统一退款状态.
//
// 同时覆盖 QueryRefund 响应中的 status 字段和退款异步通知中的 refund_status 字段，
// 两者取值相同：SUCCESS / CLOSED / PROCESSING / ABNORMAL。
func mapWechatRefundStatusString(state string) paymgr.RefundStatus {
	switch state {
	case "SUCCESS":
		return paymgr.RefundStatusSuccess
	case "CLOSED":
		return paymgr.RefundStatusClosed
	case "PROCESSING":
		return paymgr.RefundStatusProcessing
	case "ABNORMAL":
		return paymgr.RefundStatusAbnormal
	default:
		return paymgr.RefundStatusError
	}
}

// mapWechatTradeState 微信交易状态映射到统一状态.
func mapWechatTradeState(state string) paymgr.TradeStatus {
	switch state {
	case "SUCCESS":
		return paymgr.TradeStatusPaid
	case "NOTPAY", "USERPAYING":
		return paymgr.TradeStatusPending
	case "CLOSED", "REVOKED", "PAYERROR":
		return paymgr.TradeStatusClosed
	case "REFUND":
		return paymgr.TradeStatusRefunded
	default:
		return paymgr.TradeStatusError
	}
}

// wrapWechatError 包装微信 SDK 错误为统一错误类型.
func wrapWechatError(err error) error {
	if err == nil {
		return nil
	}
	if apiErr, ok := errors.AsType[*core.APIError](err); ok {
		code := apiErr.Code
		if code == "" {
			code = "API_ERROR"
		}
		message := apiErr.Message
		if message == "" {
			message = apiErr.Error()
		}
		return paymgr.NewChannelError(
			paymgr.ChannelWechat,
			code,
			message,
			err,
		)
	}
	return paymgr.NewChannelError(paymgr.ChannelWechat, "UNKNOWN", err.Error(), err)
}

// 指针解引用辅助函数，避免 nil panic.
func derefString(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func derefInt64(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}

// 转换时间字符串为 time.Time.
// parseTime 解析微信返回的时间字符串，兼容 RFC3339（含纳秒）与
// "2006-01-02 15:04:05"。时间是对账依据，非法值返回错误，不静默置零。
func parseTime(t string) (time.Time, error) {
	layouts := []string{
		time.RFC3339Nano,
		time.RFC3339,
		time.DateTime,
	}
	for _, layout := range layouts {
		if res, err := time.Parse(layout, t); err == nil {
			return res, nil
		}
	}
	return time.Time{}, fmt.Errorf("unsupported time %q", t)
}

func resolvePrivateKey(cfg *Config) (*rsa.PrivateKey, error) {
	switch {
	case cfg.MchPrivateKey != nil:
		return cfg.MchPrivateKey, nil
	case cfg.MchPrivateKeyPEM != "":
		return utils.LoadPrivateKey(cfg.MchPrivateKeyPEM)
	case cfg.MchPrivateKeyPath != "":
		return utils.LoadPrivateKeyWithPath(cfg.MchPrivateKeyPath)
	default:
		return nil, errors.New("missing merchant private key")
	}
}

func resolvePlatformCertificate(cfg *Config) (*x509.Certificate, error) {
	switch {
	case cfg.WechatPayCertificate != nil:
		return cfg.WechatPayCertificate, nil
	case cfg.WechatPayCertificatePEM != "":
		return utils.LoadCertificate(cfg.WechatPayCertificatePEM)
	case cfg.WechatPayCertificatePath != "":
		return utils.LoadCertificateWithPath(cfg.WechatPayCertificatePath)
	default:
		return nil, errors.New("missing platform certificate")
	}
}

func resolvePublicKey(cfg *Config) (*rsa.PublicKey, error) {
	switch {
	case cfg.WechatPayPublicKey != nil:
		return cfg.WechatPayPublicKey, nil
	case cfg.WechatPayPublicKeyPEM != "":
		return utils.LoadPublicKey(cfg.WechatPayPublicKeyPEM)
	case cfg.WechatPayPublicKeyPath != "":
		return utils.LoadPublicKeyWithPath(cfg.WechatPayPublicKeyPath)
	default:
		return nil, errors.New("missing wechat pay public key")
	}
}
