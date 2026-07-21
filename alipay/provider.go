// Package alipay 实现支付宝渠道的统一支付接口。
//
// 它以 paymgr.ChannelAlipay 渠道实现 paymgr.Provider，覆盖统一下单
// （APP / 手机网站 / 电脑网站支付）、订单查询、关单、退款、退款查询
// 与异步通知解析。支持证书模式与普通公钥模式，底层基于
// github.com/smartwalle/alipay/v3。
//
// 注意：支付宝没有独立的退款通知端点，退款结果经支付通知端点回调，
// 使用 ParseNotify 并检查 TradeStatus == paymgr.TradeStatusRefunded 识别。
package alipay

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"

	"strconv"
	"time"

	"github.com/gtkit/go-pay/paymgr"
	"github.com/smartwalle/alipay/v3"
)

// Config 支付宝配置.
//
// Config 含应用私钥等敏感凭据。fmt 系列打印（%v / %+v / %s / %#v）经
// String / GoString 输出脱敏摘要；但 json.Marshal 与反射遍历仍会暴露
// 字段原文，请勿将 Config 序列化输出。
type Config struct { //nolint:recvcheck // String/GoString 需值接收者以覆盖值与指针两种打印形态，其余方法按惯例用指针
	AppID          string // 支付宝应用 ID
	PrivateKey     string // 应用私钥内容
	PrivateKeyPath string // 应用私钥路径
	IsProduction   bool   // true=生产环境, false=沙箱环境

	// 证书模式（推荐）—— 以下三项全部填写则启用证书模式
	AppCertPublicKey        string // 应用公钥证书内容
	AppCertPublicKeyPath    string // 应用公钥证书路径
	AlipayRootCert          string // 支付宝根证书内容
	AlipayRootCertPath      string // 支付宝根证书路径
	AlipayCertPublicKey     string // 支付宝公钥证书内容
	AlipayCertPublicKeyPath string // 支付宝公钥证书路径

	// 普通公钥模式 —— 仅当证书路径全部为空时使用
	AlipayPublicKey string // 支付宝公钥
}

// Option 用于函数选项模式配置支付宝 Provider。
//
// *Config 也实现了该接口，因此旧的结构体配置调用方式仍可继续使用：
//
//	alipay.NewProvider(&alipay.Config{...})
type Option interface {
	apply(*Config) error
}

type optionFunc func(*Config) error

func (f optionFunc) apply(cfg *Config) error {
	return f(cfg)
}

func (c *Config) apply(dst *Config) error {
	if c == nil {
		return errors.New("alipay: config is required")
	}
	*dst = *c
	return nil
}

// Validate 校验配置完整性.
func (c *Config) Validate() error {
	if c.AppID == "" {
		return errors.New("alipay: app_id is required")
	}
	if c.PrivateKey == "" && c.PrivateKeyPath == "" {
		return errors.New("alipay: private_key or private_key_path is required")
	}
	// 证书模式三项必须全部提供或全部为空
	hasCert := c.hasAppCert() || c.hasRootCert() || c.hasAlipayCert()
	allCert := c.hasAppCert() && c.hasRootCert() && c.hasAlipayCert()
	if hasCert && !allCert {
		return errors.New("alipay: cert mode requires app cert, root cert and alipay cert")
	}
	if !hasCert && c.AlipayPublicKey == "" {
		return errors.New("alipay: either cert paths or alipay_public_key is required")
	}
	return nil
}

// UseCertMode 是否使用证书模式.
func (c *Config) UseCertMode() bool {
	return c.hasAppCert() && c.hasRootCert() && c.hasAlipayCert()
}

// String 实现 fmt.Stringer，输出脱敏后的配置摘要：私钥显示 "****"，
// 证书等大块内容仅标注 <set>，路径与 ID 原样输出。
//
// 脱敏仅对 fmt 系列打印生效，json.Marshal 与反射遍历仍会暴露原文；
// Config 新增字段时需同步维护本方法。
func (c Config) String() string {
	return fmt.Sprintf("alipay.Config{AppID:%q, IsProduction:%t, PrivateKey:%s, PrivateKeyPath:%q, "+
		"AppCertPublicKey:%s, AppCertPublicKeyPath:%q, AlipayRootCert:%s, AlipayRootCertPath:%q, "+
		"AlipayCertPublicKey:%s, AlipayCertPublicKeyPath:%q, AlipayPublicKey:%s}",
		c.AppID, c.IsProduction, redact(c.PrivateKey), c.PrivateKeyPath,
		presence(c.AppCertPublicKey != ""), c.AppCertPublicKeyPath,
		presence(c.AlipayRootCert != ""), c.AlipayRootCertPath,
		presence(c.AlipayCertPublicKey != ""), c.AlipayCertPublicKeyPath,
		presence(c.AlipayPublicKey != ""))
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

// Provider 支付宝支付提供者.
//
// Provider 满足 paymgr.Provider 的并发契约：构造完成后内部状态只读，
// 所有方法可被多个 goroutine 并发调用。
type Provider struct {
	cfg    *Config
	client *alipay.Client
}

// WithAppID 设置支付宝应用 ID。
func WithAppID(appID string) Option {
	return optionFunc(func(cfg *Config) error {
		cfg.AppID = appID
		return nil
	})
}

// WithProduction 设置运行环境。
func WithProduction(isProduction bool) Option {
	return optionFunc(func(cfg *Config) error {
		cfg.IsProduction = isProduction
		return nil
	})
}

// WithPrivateKey 设置应用私钥内容。
func WithPrivateKey(privateKey string) Option {
	return optionFunc(func(cfg *Config) error {
		cfg.PrivateKey = privateKey
		return nil
	})
}

// WithPrivateKeyPath 通过文件路径设置应用私钥。
func WithPrivateKeyPath(path string) Option {
	return optionFunc(func(cfg *Config) error {
		cfg.PrivateKeyPath = path
		return nil
	})
}

// WithCertMode 使用证书模式配置支付宝。
func WithCertMode(appCert, rootCert, alipayCert string) Option {
	return optionFunc(func(cfg *Config) error {
		cfg.AppCertPublicKey = appCert
		cfg.AlipayRootCert = rootCert
		cfg.AlipayCertPublicKey = alipayCert
		return nil
	})
}

// WithCertModePaths 使用证书文件路径配置支付宝。
func WithCertModePaths(appCertPath, rootCertPath, alipayCertPath string) Option {
	return optionFunc(func(cfg *Config) error {
		cfg.AppCertPublicKeyPath = appCertPath
		cfg.AlipayRootCertPath = rootCertPath
		cfg.AlipayCertPublicKeyPath = alipayCertPath
		return nil
	})
}

// WithAlipayPublicKey 使用普通公钥模式配置支付宝。
func WithAlipayPublicKey(publicKey string) Option {
	return optionFunc(func(cfg *Config) error {
		cfg.AlipayPublicKey = publicKey
		return nil
	})
}

// NewProvider 创建支付宝支付提供者.
func NewProvider(opts ...Option) (*Provider, error) {
	cfg := &Config{}
	for _, opt := range opts {
		if opt == nil {
			continue
		}
		if err := opt.apply(cfg); err != nil {
			return nil, err
		}
	}
	return NewProviderWithConfig(cfg)
}

// NewProviderWithConfig 使用结构体配置创建支付宝支付提供者。
//
// 传入的 cfg 会被值拷贝，Provider 构造后修改原 Config 不影响其行为。
func NewProviderWithConfig(cfg *Config) (*Provider, error) {
	if cfg == nil {
		return nil, errors.New("alipay: config is required")
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	cfgCopy := *cfg
	cfg = &cfgCopy

	privateKey, err := resolvePrivateKey(cfg)
	if err != nil {
		return nil, fmt.Errorf("alipay: load private key: %w", err)
	}

	// 显式注入带超时的 HTTP 客户端：SDK 默认使用无超时的 http.DefaultClient，
	// 网关挂起时调用方 goroutine 会永久阻塞。30 秒与微信侧默认值一致。
	client, err := alipay.New(cfg.AppID, privateKey, cfg.IsProduction,
		alipay.WithHTTPClient(&http.Client{Timeout: 30 * time.Second}))
	if err != nil {
		return nil, fmt.Errorf("alipay: init client: %w", err)
	}

	// 根据配置选择签名验签方式
	if cfg.UseCertMode() { //nolint:nestif // 顺序加载/透传链，嵌套即业务步骤，拆分徒增跳转
		// 证书模式（推荐，安全性更高，支持证书自动续期）
		appCert, err := resolveSource(cfg.AppCertPublicKey, cfg.AppCertPublicKeyPath)
		if err != nil {
			return nil, fmt.Errorf("alipay: load app cert: %w", err)
		}
		if err = client.LoadAppCertPublicKey(appCert); err != nil {
			return nil, fmt.Errorf("alipay: load app cert: %w", err)
		}
		rootCert, err := resolveSource(cfg.AlipayRootCert, cfg.AlipayRootCertPath)
		if err != nil {
			return nil, fmt.Errorf("alipay: load root cert: %w", err)
		}
		if err = client.LoadAliPayRootCert(rootCert); err != nil {
			return nil, fmt.Errorf("alipay: load root cert: %w", err)
		}
		alipayCert, err := resolveSource(cfg.AlipayCertPublicKey, cfg.AlipayCertPublicKeyPath)
		if err != nil {
			return nil, fmt.Errorf("alipay: load alipay cert: %w", err)
		}
		if err = client.LoadAlipayCertPublicKey(alipayCert); err != nil {
			return nil, fmt.Errorf("alipay: load alipay cert: %w", err)
		}
	} else {
		// 普通公钥模式
		if err := client.LoadAliPayPublicKey(cfg.AlipayPublicKey); err != nil {
			return nil, fmt.Errorf("alipay: load alipay public key: %w", err)
		}
	}

	return &Provider{
		cfg:    cfg,
		client: client,
	}, nil
}

// Channel 实现 paymgr.Provider 接口.
func (p *Provider) Channel() paymgr.Channel {
	return paymgr.ChannelAlipay
}

// UnifiedOrder 统一下单.
func (p *Provider) UnifiedOrder(ctx context.Context, req *paymgr.UnifiedOrderRequest) (*paymgr.UnifiedOrderResponse, error) { //nolint:cyclop,gocognit // 渠道适配为平铺顺序分支，属本质复杂度，拆分徒增跳转
	if err := req.Validate(); err != nil {
		return nil, err
	}
	resp := &paymgr.UnifiedOrderResponse{
		Channel: paymgr.ChannelAlipay,
	}

	// 金额转换：分 -> 元（支付宝金额单位为元，保留两位小数）
	amount := centToYuan(req.TotalAmount)

	// 过期时间处理：timeout_express 合法下限为 1m，已过期或不足 1 分钟时
	// 静默忽略或生成 "0m" 都会掩盖调用方错误，直接报参数错误。
	// 边界留 1 秒容差，调用方传"正好 1 分钟"不会因校验前的微秒流逝被误杀；
	// 分钟数向下取整（不足整分钟按短算），订单存活期不会超过调用方要求。
	var timeoutExpress string
	if !req.ExpireAt.IsZero() {
		remaining := time.Until(req.ExpireAt)
		if remaining < time.Minute-time.Second {
			return nil, fmt.Errorf("%w: expire_at must be at least 1 minute in the future", paymgr.ErrInvalidParam)
		}
		timeoutExpress = strconv.Itoa(max(int(remaining.Minutes()), 1)) + "m"
	}

	// 附加数据
	passbackParams := encodePassbackParams(req.Metadata)

	switch req.TradeType {
	case paymgr.TradeTypeNative:
		// 当面付 —— 生成二维码
		trade := alipay.TradePreCreate{}
		trade.OutTradeNo = req.OutTradeNo
		trade.TotalAmount = amount
		trade.Subject = req.Subject
		trade.NotifyURL = req.NotifyURL
		if timeoutExpress != "" {
			trade.TimeoutExpress = timeoutExpress
		}
		if passbackParams != "" {
			trade.PassbackParams = passbackParams
		}

		result, err := p.client.TradePreCreate(ctx, trade)
		if err != nil {
			return nil, wrapAlipayError(err)
		}
		if !result.IsSuccess() {
			return nil, paymgr.NewChannelError(
				paymgr.ChannelAlipay,
				result.SubCode,
				result.SubMsg,
				nil,
			)
		}
		resp.CodeURL = result.QRCode

	case paymgr.TradeTypeJSAPI:
		// 支付宝小程序支付 —— 使用 alipay.trade.create
		trade := alipay.TradeCreate{}
		trade.OutTradeNo = req.OutTradeNo
		trade.TotalAmount = amount
		trade.Subject = req.Subject
		trade.NotifyURL = req.NotifyURL
		// product_code=JSAPI_PAY 标识小程序支付场景；OpAppId 是实际操作的小程序 ID，
		// 单应用场景下与主 AppID 一致——若未来出现「一个商户主体下多个小程序」场景，
		// 可给 paymgr.UnifiedOrderRequest 新增可选字段覆盖此处默认值。
		trade.ProductCode = "JSAPI_PAY"
		trade.OpAppId = p.cfg.AppID
		// 支付宝 JSAPI 场景下使用 buyer_id
		if req.OpenID != "" {
			trade.BuyerId = req.OpenID
		}
		if timeoutExpress != "" {
			trade.TimeoutExpress = timeoutExpress
		}
		if passbackParams != "" {
			trade.PassbackParams = passbackParams
		}

		result, err := p.client.TradeCreate(ctx, trade)
		if err != nil {
			return nil, wrapAlipayError(err)
		}
		if !result.IsSuccess() {
			return nil, paymgr.NewChannelError(
				paymgr.ChannelAlipay,
				result.SubCode,
				result.SubMsg,
				nil,
			)
		}
		resp.PrepayID = result.TradeNo

	case paymgr.TradeTypeApp:
		// APP 支付 —— 返回签名后的订单字符串
		trade := alipay.TradeAppPay{}
		trade.OutTradeNo = req.OutTradeNo
		trade.TotalAmount = amount
		trade.Subject = req.Subject
		trade.ProductCode = "QUICK_MSECURITY_PAY"
		trade.NotifyURL = req.NotifyURL
		if timeoutExpress != "" {
			trade.TimeoutExpress = timeoutExpress
		}
		if passbackParams != "" {
			trade.PassbackParams = passbackParams
		}

		result, err := p.client.TradeAppPay(trade)
		if err != nil {
			return nil, wrapAlipayError(err)
		}
		// TradeAppPay 返回的是签名后的完整参数字符串，APP 端直接调起
		resp.AppParams = result

	case paymgr.TradeTypeH5:
		// 手机网站支付
		trade := alipay.TradeWapPay{}
		trade.OutTradeNo = req.OutTradeNo
		trade.TotalAmount = amount
		trade.Subject = req.Subject
		trade.ProductCode = "QUICK_WAP_WAY"
		trade.NotifyURL = req.NotifyURL
		if req.ReturnURL != "" {
			trade.ReturnURL = req.ReturnURL
		}
		if timeoutExpress != "" {
			trade.TimeoutExpress = timeoutExpress
		}
		if passbackParams != "" {
			trade.PassbackParams = passbackParams
		}

		result, err := p.client.TradeWapPay(trade)
		if err != nil {
			return nil, wrapAlipayError(err)
		}
		// TradeWapPay 返回跳转 URL
		resp.PayURL = result.String()

	case paymgr.TradeTypePage:
		trade := buildTradePagePay(req, amount, timeoutExpress, passbackParams)
		result, err := p.client.TradePagePay(trade)
		if err != nil {
			return nil, wrapAlipayError(err)
		}
		resp.PayURL = result.String()

	default:
		return nil, fmt.Errorf("%w: %s", paymgr.ErrUnsupportedType, req.TradeType)
	}

	return resp, nil
}

// QueryOrder 查询订单.
func (p *Provider) QueryOrder(ctx context.Context, req *paymgr.QueryOrderRequest) (*paymgr.QueryOrderResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	trade := alipay.TradeQuery{}
	if req.TransactionID != "" {
		trade.TradeNo = req.TransactionID
	} else {
		trade.OutTradeNo = req.OutTradeNo
	}

	result, err := p.client.TradeQuery(ctx, trade)
	if err != nil {
		return nil, wrapAlipayError(err)
	}
	if !result.IsSuccess() {
		// 特殊处理：订单不存在
		if result.SubCode == "ACQ.TRADE_NOT_EXIST" {
			return nil, paymgr.ErrOrderNotFound
		}
		return nil, paymgr.NewChannelError(
			paymgr.ChannelAlipay,
			result.SubCode,
			result.SubMsg,
			nil,
		)
	}

	resp := &paymgr.QueryOrderResponse{
		Channel:       paymgr.ChannelAlipay,
		OutTradeNo:    result.OutTradeNo,
		TransactionID: result.TradeNo,
		TradeStatus:   mapAlipayTradeStatus(result.TradeStatus),
		BuyerID:       result.BuyerUserId,
	}

	// 金额转换：元 -> 分
	if result.TotalAmount != "" {
		cent, err := yuanToCent(result.TotalAmount)
		if err != nil {
			return nil, fmt.Errorf("alipay: parse total_amount %q: %v", result.TotalAmount, err)
		}
		resp.TotalAmount = cent
	}

	// 支付时间解析
	if result.SendPayDate != "" {
		t, err := parseCNTime(result.SendPayDate)
		if err != nil {
			return nil, fmt.Errorf("alipay: parse send_pay_date %q: %v", result.SendPayDate, err)
		}
		resp.PaidAt = t
	}

	return resp, nil
}

// CloseOrder 关闭订单.
func (p *Provider) CloseOrder(ctx context.Context, req *paymgr.CloseOrderRequest) error {
	if err := req.Validate(); err != nil {
		return err
	}
	trade := alipay.TradeClose{}
	trade.OutTradeNo = req.OutTradeNo

	result, err := p.client.TradeClose(ctx, trade)
	if err != nil {
		return wrapAlipayError(err)
	}
	if !result.IsSuccess() {
		// 已关闭的订单重复关闭不算错误
		if result.SubCode == "ACQ.TRADE_HAS_CLOSE" {
			return nil
		}
		return paymgr.NewChannelError(
			paymgr.ChannelAlipay,
			result.SubCode,
			result.SubMsg,
			nil,
		)
	}
	return nil
}

// Refund 申请退款.
//
// 幂等语义：同一 OutRefundNo 重复调用时支付宝幂等返回成功（fund_change=N，
// 本次未发生资金变化），本方法不视为错误；响应中的 RefundAmount 为本次
// 请求的退款金额（支付宝返回的 refund_fee 是该笔交易的累计退款总额，
// 语义不符，不采用）。需要精确对账时请使用 QueryRefund。
func (p *Provider) Refund(ctx context.Context, req *paymgr.RefundRequest) (*paymgr.RefundResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	trade := alipay.TradeRefund{}
	trade.OutRequestNo = req.OutRefundNo
	trade.RefundAmount = centToYuan(req.RefundAmount)
	trade.RefundReason = req.Reason

	if req.TransactionID != "" {
		trade.TradeNo = req.TransactionID
	} else {
		trade.OutTradeNo = req.OutTradeNo
	}

	result, err := p.client.TradeRefund(ctx, trade)
	if err != nil {
		return nil, wrapAlipayError(err)
	}
	if !result.IsSuccess() {
		return nil, paymgr.NewChannelError(
			paymgr.ChannelAlipay,
			result.SubCode,
			result.SubMsg,
			nil,
		)
	}

	return &paymgr.RefundResponse{
		Channel:      paymgr.ChannelAlipay,
		OutRefundNo:  req.OutRefundNo,
		RefundID:     result.TradeNo, // 支付宝退款无单独退款号，使用交易号
		RefundAmount: req.RefundAmount,
	}, nil
}

// QueryRefund 查询退款.
//
// 调用 alipay.trade.fastpay.refund.query，按退款请求号（OutRequestNo 即商户退款单号）查询。
// 未查到退款记录时返回 ErrOrderNotFound。
func (p *Provider) QueryRefund(ctx context.Context, req *paymgr.QueryRefundRequest) (*paymgr.QueryRefundResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}

	trade := alipay.TradeFastPayRefundQuery{}
	trade.OutRequestNo = req.OutRefundNo
	if req.TransactionID != "" {
		trade.TradeNo = req.TransactionID
	} else {
		trade.OutTradeNo = req.OutTradeNo
	}

	result, err := p.client.TradeFastPayRefundQuery(ctx, trade)
	if err != nil {
		return nil, wrapAlipayError(err)
	}
	if !result.IsSuccess() {
		if result.SubCode == "ACQ.TRADE_NOT_EXIST" {
			return nil, paymgr.ErrOrderNotFound
		}
		return nil, paymgr.NewChannelError(
			paymgr.ChannelAlipay,
			result.SubCode,
			result.SubMsg,
			nil,
		)
	}

	// 支付宝对「不存在的退款单号」返回 IsSuccess()=true 但响应所有关键字段为空字符串，
	// 必须在此识别并返回 ErrOrderNotFound，否则下游会拿到空响应误判为成功。
	if result.OutRequestNo == "" {
		return nil, paymgr.ErrOrderNotFound
	}

	resp := &paymgr.QueryRefundResponse{
		Channel:       paymgr.ChannelAlipay,
		OutTradeNo:    result.OutTradeNo,
		TransactionID: result.TradeNo,
		OutRefundNo:   result.OutRequestNo,
		RefundID:      result.TradeNo, // 支付宝无独立退款号，退款单通过交易号 + 退款请求号联合定位
		RefundStatus:  mapAlipayRefundStatus(result.RefundStatus),
	}
	if result.RefundAmount != "" {
		cent, err := yuanToCent(result.RefundAmount)
		if err != nil {
			return nil, fmt.Errorf("alipay: parse refund_amount %q: %v", result.RefundAmount, err)
		}
		resp.RefundAmount = cent
	}
	if result.TotalAmount != "" {
		cent, err := yuanToCent(result.TotalAmount)
		if err != nil {
			return nil, fmt.Errorf("alipay: parse total_amount %q: %v", result.TotalAmount, err)
		}
		resp.TotalAmount = cent
	}
	if result.GMTRefundPay != "" {
		t, err := parseCNTime(result.GMTRefundPay)
		if err != nil {
			return nil, fmt.Errorf("alipay: parse gmt_refund_pay %q: %v", result.GMTRefundPay, err)
		}
		resp.RefundedAt = t
	}
	return resp, nil
}

// maxNotifyBytes 限制单次通知请求体读取上限，防止异常请求耗尽内存。
const maxNotifyBytes = 1 << 20 // 1 MiB

// ParseNotify 解析异步通知.
//
// smartwalle/alipay 的 DecodeNotification 内部已完成验签。
//
// 支付宝退款事件与支付事件共用本通知端点：TradeStatus 为 Refunded 时，
// 结构化的退款单定位信息在 NotifyResult.Refund 字段（推荐消费方式）；
// Metadata 中的 out_biz_no / refund_fee / gmt_refund 三键为 v1.7.0 的
// 兼容透传。两者均仅用于定位退款单：refund_fee 是累计总退款金额，
// 本次退款金额与最终退款状态必须以 QueryRefund 主动查询结果为准。
func (p *Provider) ParseNotify(ctx context.Context, r *http.Request) (*paymgr.NotifyResult, error) { //nolint:cyclop,gocognit // 渠道适配为平铺顺序分支，属本质复杂度，拆分徒增跳转
	if r == nil || r.Body == nil {
		return nil, fmt.Errorf("%w: nil request", paymgr.ErrInvalidNotify)
	}
	r.Body = http.MaxBytesReader(nil, r.Body, maxNotifyBytes)
	if err := r.ParseForm(); err != nil {
		return nil, fmt.Errorf("%w: parse form: %v", paymgr.ErrInvalidNotify, err)
	}

	// DecodeNotification 内部调用 VerifySign 验签
	noti, err := p.client.DecodeNotification(ctx, r.Form)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", paymgr.ErrInvalidSign, err)
	}

	// 验签只证明通知出自支付宝；同一商户主体下多应用复用公钥时，
	// 还需核对 app_id 防止其它应用的通知被错误接受。
	// app_id 为通知必返字段，缺失视为非法通知拒绝。
	if noti.AppId == "" {
		return nil, fmt.Errorf("%w: missing app_id", paymgr.ErrInvalidNotify)
	}
	if noti.AppId != p.cfg.AppID {
		return nil, fmt.Errorf("%w: app_id mismatch, got %q", paymgr.ErrInvalidNotify, noti.AppId)
	}
	// 商户订单号为通知必返字段，缺失视为非法通知。
	if noti.OutTradeNo == "" {
		return nil, fmt.Errorf("%w: missing out_trade_no", paymgr.ErrInvalidNotify)
	}

	result := &paymgr.NotifyResult{
		Channel:       paymgr.ChannelAlipay,
		OutTradeNo:    noti.OutTradeNo,
		TransactionID: noti.TradeNo,
		TradeStatus:   mapAlipayTradeStatus(noti.TradeStatus),
		BuyerID:       noti.BuyerId,
	}

	// 退款事件识别：
	// 支付宝退款没有独立通知端点，退款结果与支付结果共用同一个 notify_url。
	// 当 GmtRefund 或 RefundFee 非空时，本次回调是退款事件；此时原始 trade_status
	// 在全额退款下为 TRADE_CLOSED、在部分退款下仍为 TRADE_SUCCESS，
	// 业务层无法仅凭交易状态区分，因此在此显式覆盖为 Refunded。
	if noti.GmtRefund != "" || noti.RefundFee != "" {
		result.TradeStatus = paymgr.TradeStatusRefunded
	}

	// 金额
	if noti.TotalAmount != "" {
		cent, err := yuanToCent(noti.TotalAmount)
		if err != nil {
			return nil, fmt.Errorf("%w: parse total_amount %q: %v", paymgr.ErrInvalidNotify, noti.TotalAmount, err)
		}
		result.TotalAmount = cent
	}

	// 支付时间
	if noti.GmtPayment != "" {
		t, err := parseCNTime(noti.GmtPayment)
		if err != nil {
			return nil, fmt.Errorf("%w: parse gmt_payment %q: %v", paymgr.ErrInvalidNotify, noti.GmtPayment, err)
		}
		result.PaidAt = t
	}

	// 交易成功的支付事件必须携带渠道交易号与正金额，缺失说明报文异常。
	if result.TradeStatus == paymgr.TradeStatusPaid {
		if result.TransactionID == "" {
			return nil, fmt.Errorf("%w: missing trade_no on success notify", paymgr.ErrInvalidNotify)
		}
		if result.TotalAmount <= 0 {
			return nil, fmt.Errorf("%w: missing or non-positive total_amount on success notify", paymgr.ErrInvalidNotify)
		}
	}

	// 附加数据
	if noti.PassbackParams != "" {
		metadata := decodePassbackParams(noti.PassbackParams)
		if len(metadata) > 0 {
			result.Metadata = metadata
		}
	}

	// 退款事件：填充结构化字段 Refund（推荐消费方式），并保留 v1.7.0 的
	// Metadata 三键透传（兼容既有下游）；与 passback 同名键冲突时以渠道字段为准。
	if result.TradeStatus == paymgr.TradeStatusRefunded { //nolint:nestif // 顺序加载/透传链，嵌套即业务步骤，拆分徒增跳转
		refund := &paymgr.RefundEvent{OutRefundNo: noti.OutBizNo}
		if result.Metadata == nil {
			result.Metadata = make(map[string]string, 3)
		}
		if noti.OutBizNo != "" {
			result.Metadata["out_biz_no"] = noti.OutBizNo
		}
		if noti.RefundFee != "" {
			cent, err := yuanToCent(noti.RefundFee)
			if err != nil {
				return nil, fmt.Errorf("%w: parse refund_fee %q: %v", paymgr.ErrInvalidNotify, noti.RefundFee, err)
			}
			refund.RefundedTotal = cent
			result.Metadata["refund_fee"] = strconv.FormatInt(cent, 10)
		}
		if noti.GmtRefund != "" {
			t, err := parseCNTime(noti.GmtRefund)
			if err != nil {
				return nil, fmt.Errorf("%w: parse gmt_refund %q: %v", paymgr.ErrInvalidNotify, noti.GmtRefund, err)
			}
			refund.RefundedAt = t
			result.Metadata["gmt_refund"] = noti.GmtRefund
		}
		result.Refund = refund
	}

	return result, nil
}

// ParseRefundNotify 解析退款异步通知.
//
// 支付宝没有独立的退款异步通知端点，退款结果通过与支付相同的 notify_url 回调。
// 请使用 ParseNotify 解析并检查 TradeStatus == TradeStatusRefunded。
func (p *Provider) ParseRefundNotify(_ context.Context, _ *http.Request) (*paymgr.RefundNotifyResult, error) {
	return nil, fmt.Errorf("%w: alipay refund result is delivered via the payment notify endpoint; "+
		"call ParseNotify and check TradeStatus==%s instead",
		paymgr.ErrNotSupported, paymgr.TradeStatusRefunded)
}

// ACKNotify 回写成功响应
//
// 支付宝需返回纯文本 "success".
func (p *Provider) ACKNotify(w http.ResponseWriter) {
	alipay.ACKNotification(w)
}

// --- 内部辅助函数 ---

// mapAlipayRefundStatus 支付宝退款状态映射.
//
// 支付宝文档: refund_status 仅在退款处理中/成功时返回具体值，未返回该字段表示
// 退款请求未收到或退款失败，统一归类为 Error。
func mapAlipayRefundStatus(status string) paymgr.RefundStatus {
	switch status {
	case "REFUND_SUCCESS":
		return paymgr.RefundStatusSuccess
	case "REFUND_PROCESSING":
		return paymgr.RefundStatusProcessing
	case "REFUND_FAIL":
		return paymgr.RefundStatusError
	default:
		return paymgr.RefundStatusError
	}
}

// mapAlipayTradeStatus 支付宝交易状态映射.
func mapAlipayTradeStatus(status alipay.TradeStatus) paymgr.TradeStatus {
	switch status {
	case alipay.TradeStatusWaitBuyerPay:
		return paymgr.TradeStatusPending
	case alipay.TradeStatusSuccess:
		return paymgr.TradeStatusPaid
	case alipay.TradeStatusFinished:
		return paymgr.TradeStatusPaid // TRADE_FINISHED 表示交易完结（不可退款），但属于已支付
	case alipay.TradeStatusClosed:
		return paymgr.TradeStatusClosed
	default:
		return paymgr.TradeStatusError
	}
}

// wrapAlipayError 包装支付宝 SDK 错误.
func wrapAlipayError(err error) error {
	if err == nil {
		return nil
	}
	return paymgr.NewChannelError(paymgr.ChannelAlipay, "SDK_ERROR", err.Error(), err)
}

func buildTradePagePay(req *paymgr.UnifiedOrderRequest, amount, timeoutExpress, passbackParams string) alipay.TradePagePay {
	trade := alipay.TradePagePay{}
	trade.OutTradeNo = req.OutTradeNo
	trade.TotalAmount = amount
	trade.Subject = req.Subject
	trade.ProductCode = "FAST_INSTANT_TRADE_PAY"
	trade.NotifyURL = req.NotifyURL
	if req.ReturnURL != "" {
		trade.ReturnURL = req.ReturnURL
	}
	if timeoutExpress != "" {
		trade.TimeoutExpress = timeoutExpress
	}
	if passbackParams != "" {
		trade.PassbackParams = passbackParams
	}
	return trade
}

// centToYuan 分转元，返回两位小数字符串.
func centToYuan(cent int64) string {
	sign := ""
	var abs uint64
	if cent < 0 {
		sign = "-"
		abs = uint64(-(cent + 1)) //nolint:gosec // G115: cent < 0 时 -(cent+1) 恒为非负，转换无溢出风险
		abs++
	} else {
		abs = uint64(cent)
	}
	return fmt.Sprintf("%s%d.%02d", sign, abs/100, abs%100)
}

// yuanToCent 元转分。
//
// 金额是回调与查询结果的资金核验依据，非法格式、超过两位小数或溢出
// MUST 返回错误，不得静默归零；空串视为字段未返回，返回 0 且无错误。
func yuanToCent(yuan string) (int64, error) { //nolint:cyclop // 渠道适配为平铺顺序分支，属本质复杂度，拆分徒增跳转
	const maxInt64 = int64(^uint64(0) >> 1)

	s := strings.TrimSpace(yuan)
	if s == "" {
		return 0, nil
	}

	negative := false
	switch s[0] {
	case '-':
		negative = true
		s = s[1:]
	case '+':
		s = s[1:]
	}
	if s == "" {
		return 0, errors.New("not a valid decimal")
	}

	parts := strings.SplitN(s, ".", 3)
	if len(parts) > 2 {
		return 0, errors.New("not a valid decimal")
	}

	wholePart := parts[0]
	if wholePart == "" {
		wholePart = "0"
	}

	fractionPart := "00"
	if len(parts) == 2 {
		fractionPart = parts[1]
		switch {
		case fractionPart == "":
			fractionPart = "00"
		case len(fractionPart) == 1:
			fractionPart += "0"
		case len(fractionPart) > 2:
			// 支付宝金额最多两位小数；第三位起全零可无损收窄，否则截断有损，视为非法。
			if strings.Trim(fractionPart[2:], "0") != "" {
				return 0, errors.New("more than 2 decimal places")
			}
			fractionPart = fractionPart[:2]
		}
	}

	whole, err := strconv.ParseInt(wholePart, 10, 64)
	if err != nil || whole < 0 {
		return 0, errors.New("not a valid decimal")
	}
	fraction, err := strconv.ParseInt(fractionPart, 10, 64)
	if err != nil || fraction < 0 {
		return 0, errors.New("not a valid decimal")
	}

	if whole > (maxInt64-fraction)/100 {
		return 0, errors.New("overflows int64 cents")
	}

	total := whole*100 + fraction
	if negative {
		return -total, nil
	}
	return total, nil
}

// cnLocation 支付宝时间字段的时区。支付宝返回的时间为北京时间且不带时区
// 标识，必须显式按 UTC+8 解析，避免 time.Parse 按 UTC 解释产生 8 小时偏差。
var cnLocation = time.FixedZone("CST", 8*60*60)

// parseCNTime 解析支付宝无时区时间字符串（北京时间钟面值）。
func parseCNTime(s string) (time.Time, error) {
	return time.ParseInLocation(time.DateTime, s, cnLocation)
}

func encodePassbackParams(metadata map[string]string) string {
	if len(metadata) == 0 {
		return ""
	}

	values := make(url.Values, len(metadata))
	for k, v := range metadata {
		values.Set(k, v)
	}
	return values.Encode()
}

func decodePassbackParams(raw string) map[string]string {
	if raw == "" {
		return nil
	}

	// 优先按标准 query string 解析
	if values, err := url.ParseQuery(raw); err == nil && len(values) > 0 && !hasEncodedSeparator(values) {
		return flattenValues(values)
	}

	// 兜底：兼容整串被 URL-encode 过一次的旧版格式（例如 "a%3D1%26b%3D2"）。
	// 这类输入里 & / = 都被转义过，ParseQuery 会把整串当成一个 key，
	// 需要先 QueryUnescape 再解析。
	if decoded, err := url.QueryUnescape(raw); err == nil && decoded != raw {
		if values, err := url.ParseQuery(decoded); err == nil && len(values) > 0 && !hasEncodedSeparator(values) {
			return flattenValues(values)
		}
	}

	return nil
}

// hasEncodedSeparator 判断 ParseQuery 的结果是否疑似"整串被 URL-encode 过"。
// 正常 query string 的 key 里不会出现 = 或 &，若出现则说明原始分隔符仍是转义态，
// 这次解析得到的 key 其实是未分隔的整串，需要走兜底路径。
func hasEncodedSeparator(values url.Values) bool {
	for k := range values {
		if strings.ContainsAny(k, "=&") {
			return true
		}
	}
	return false
}

func flattenValues(values url.Values) map[string]string {
	result := make(map[string]string, len(values))
	for k, v := range values {
		if len(v) == 0 {
			result[k] = ""
			continue
		}
		result[k] = v[0]
	}
	return result
}

func (c *Config) hasAppCert() bool {
	return c.AppCertPublicKey != "" || c.AppCertPublicKeyPath != ""
}

func (c *Config) hasRootCert() bool {
	return c.AlipayRootCert != "" || c.AlipayRootCertPath != ""
}

func (c *Config) hasAlipayCert() bool {
	return c.AlipayCertPublicKey != "" || c.AlipayCertPublicKeyPath != ""
}

func resolvePrivateKey(cfg *Config) (string, error) {
	return resolveSource(cfg.PrivateKey, cfg.PrivateKeyPath)
}

func resolveSource(value, path string) (string, error) {
	if value != "" {
		return value, nil
	}
	if path == "" {
		return "", errors.New("missing source value")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return string(data), nil
}
