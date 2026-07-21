package wechat

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/gtkit/go-pay/paymgr"
	"github.com/wechatpay-apiv3/wechatpay-go/core"
	"github.com/wechatpay-apiv3/wechatpay-go/services/payments/h5"
	"github.com/wechatpay-apiv3/wechatpay-go/services/refunddomestic"
)

var _ paymgr.Provider = (*Provider)(nil)

func TestParseTimeRFC3339(t *testing.T) {
	input := "2023-06-08T10:34:56+08:00"
	want, err := time.Parse(time.RFC3339, input)
	if err != nil {
		t.Fatalf("parse expected time: %v", err)
	}

	got, err := parseTime(input)
	if err != nil {
		t.Fatalf("parseTime(%q) error = %v", input, err)
	}
	if !got.Equal(want) {
		t.Fatalf("parseTime(%q) = %v, want %v", input, got, want)
	}
}

func TestParseTimeInvalidReturnsError(t *testing.T) {
	if got, err := parseTime("not-a-time"); err == nil {
		t.Fatalf("parseTime(\"not-a-time\") = %v, want error", got)
	}
}

func TestMapWechatRefundStatus(t *testing.T) {
	success := refunddomestic.STATUS_SUCCESS
	closed := refunddomestic.STATUS_CLOSED
	processing := refunddomestic.STATUS_PROCESSING
	abnormal := refunddomestic.STATUS_ABNORMAL

	tests := []struct {
		name string
		in   *refunddomestic.Status
		want paymgr.RefundStatus
	}{
		{name: "nil", in: nil, want: paymgr.RefundStatusError},
		{name: "success", in: &success, want: paymgr.RefundStatusSuccess},
		{name: "closed", in: &closed, want: paymgr.RefundStatusClosed},
		{name: "processing", in: &processing, want: paymgr.RefundStatusProcessing},
		{name: "abnormal", in: &abnormal, want: paymgr.RefundStatusAbnormal},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := mapWechatRefundStatus(tt.in); got != tt.want {
				t.Fatalf("mapWechatRefundStatus(%v) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestMapWechatRefundStatusString(t *testing.T) {
	tests := map[string]paymgr.RefundStatus{
		"SUCCESS":    paymgr.RefundStatusSuccess,
		"CLOSED":     paymgr.RefundStatusClosed,
		"PROCESSING": paymgr.RefundStatusProcessing,
		"ABNORMAL":   paymgr.RefundStatusAbnormal,
		"":           paymgr.RefundStatusError,
		"UNKNOWN":    paymgr.RefundStatusError,
	}
	for in, want := range tests {
		if got := mapWechatRefundStatusString(in); got != want {
			t.Fatalf("mapWechatRefundStatusString(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestWrapWechatErrorPreservesAPIErrorCode(t *testing.T) {
	err := &core.APIError{
		Code:    "ORDERNOTEXIST",
		Message: "order does not exist",
	}

	wrapped := wrapWechatError(err)

	chErr, ok := errors.AsType[*paymgr.ChannelError](wrapped)
	if !ok {
		t.Fatalf("wrapWechatError(%v) did not return ChannelError", err)
	}
	if chErr.Code != "ORDERNOTEXIST" {
		t.Fatalf("ChannelError.Code = %q, want %q", chErr.Code, "ORDERNOTEXIST")
	}
	if chErr.Message != "order does not exist" {
		t.Fatalf("ChannelError.Message = %q, want %q", chErr.Message, "order does not exist")
	}
}

func TestUnifiedOrderRequiresOpenIDForJSAPI(t *testing.T) {
	p := &Provider{}

	_, err := p.UnifiedOrder(t.Context(), &paymgr.UnifiedOrderRequest{
		OutTradeNo:  "ORD-1",
		TotalAmount: 100,
		Subject:     "demo",
		TradeType:   paymgr.TradeTypeJSAPI,
		NotifyURL:   "https://example.com/notify",
	})
	if err == nil {
		t.Fatal("UnifiedOrder() error = nil, want error")
	}
	if !errors.Is(err, paymgr.ErrInvalidParam) {
		t.Fatalf("UnifiedOrder() error = %v, want wrapped ErrInvalidParam", err)
	}
	if !strings.Contains(err.Error(), "openid is required") {
		t.Fatalf("UnifiedOrder() error = %v, want openid validation message", err)
	}
}

func TestUnifiedOrderRequiresClientIPForH5(t *testing.T) {
	p := &Provider{}

	_, err := p.UnifiedOrder(t.Context(), &paymgr.UnifiedOrderRequest{
		OutTradeNo:  "ORD-2",
		TotalAmount: 100,
		Subject:     "demo",
		TradeType:   paymgr.TradeTypeH5,
		NotifyURL:   "https://example.com/notify",
	})
	if err == nil {
		t.Fatal("UnifiedOrder() error = nil, want error")
	}
	if !errors.Is(err, paymgr.ErrInvalidParam) {
		t.Fatalf("UnifiedOrder() error = %v, want wrapped ErrInvalidParam", err)
	}
	if !strings.Contains(err.Error(), "client_ip is required") {
		t.Fatalf("UnifiedOrder() error = %v, want client_ip validation message", err)
	}
}

func TestProviderRequestValidation(t *testing.T) {
	// 空 Provider 的 client 为 nil：若校验未短路、请求触达 SDK 会直接 panic，
	// 因此本测试同时验证"返回 ErrInvalidParam"与"不触达渠道 SDK"。
	p := &Provider{}

	tests := []struct {
		name string
		call func(ctx context.Context) error
	}{
		{"unified_order_nil_request", func(ctx context.Context) error {
			_, err := p.UnifiedOrder(ctx, nil)
			return err
		}},
		{"unified_order_invalid_amount", func(ctx context.Context) error {
			_, err := p.UnifiedOrder(ctx, &paymgr.UnifiedOrderRequest{
				OutTradeNo: "ORD-1", TotalAmount: 0, Subject: "demo",
				NotifyURL: "https://example.com/notify",
			})
			return err
		}},
		{"query_order_nil_request", func(ctx context.Context) error {
			_, err := p.QueryOrder(ctx, nil)
			return err
		}},
		{"query_order_missing_keys", func(ctx context.Context) error {
			_, err := p.QueryOrder(ctx, &paymgr.QueryOrderRequest{})
			return err
		}},
		{"close_order_nil_request", func(ctx context.Context) error {
			return p.CloseOrder(ctx, nil)
		}},
		{"close_order_missing_out_trade_no", func(ctx context.Context) error {
			return p.CloseOrder(ctx, &paymgr.CloseOrderRequest{})
		}},
		{"refund_nil_request", func(ctx context.Context) error {
			_, err := p.Refund(ctx, nil)
			return err
		}},
		{"refund_amount_exceeds_total", func(ctx context.Context) error {
			_, err := p.Refund(ctx, &paymgr.RefundRequest{
				OutTradeNo: "ORD-1", OutRefundNo: "R-1",
				RefundAmount: 200, TotalAmount: 100,
			})
			return err
		}},
		{"query_refund_nil_request", func(ctx context.Context) error {
			_, err := p.QueryRefund(ctx, nil)
			return err
		}},
		{"query_refund_missing_out_refund_no", func(ctx context.Context) error {
			_, err := p.QueryRefund(ctx, &paymgr.QueryRefundRequest{})
			return err
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.call(t.Context())
			if !errors.Is(err, paymgr.ErrInvalidParam) {
				t.Fatalf("err = %v, want wrapped ErrInvalidParam", err)
			}
		})
	}
}

func TestBuildJSAPIPayParams(t *testing.T) {
	privateKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("GenerateKey() error = %v", err)
	}
	p := &Provider{
		cfg:        &Config{AppID: "wx1234567890"},
		privateKey: privateKey,
	}

	got, err := p.buildJSAPIPayParams("prepay-id")
	if err != nil {
		t.Fatalf("buildJSAPIPayParams() error = %v", err)
	}

	var params struct {
		AppID     string `json:"appId"`
		TimeStamp string `json:"timeStamp"`
		NonceStr  string `json:"nonceStr"`
		Package   string `json:"package"`
		SignType  string `json:"signType"`
		PaySign   string `json:"paySign"`
	}
	if decErr := json.Unmarshal([]byte(got), &params); decErr != nil {
		t.Fatalf("json.Unmarshal() error = %v", decErr)
	}

	if params.AppID != "wx1234567890" {
		t.Fatalf("appId = %q, want %q", params.AppID, "wx1234567890")
	}
	if params.Package != "prepay_id=prepay-id" {
		t.Fatalf("package = %q, want %q", params.Package, "prepay_id=prepay-id")
	}
	if params.SignType != "RSA" {
		t.Fatalf("signType = %q, want %q", params.SignType, "RSA")
	}
	if params.TimeStamp == "" || params.NonceStr == "" || params.PaySign == "" {
		t.Fatalf("unexpected empty jsapi params: %+v", params)
	}

	signature, err := base64.StdEncoding.DecodeString(params.PaySign)
	if err != nil {
		t.Fatalf("DecodeString() error = %v", err)
	}
	message := params.AppID + "\n" + params.TimeStamp + "\n" + params.NonceStr + "\n" + params.Package + "\n"
	sum := sha256.Sum256([]byte(message))
	if err := rsa.VerifyPKCS1v15(&privateKey.PublicKey, crypto.SHA256, sum[:], signature); err != nil {
		t.Fatalf("VerifyPKCS1v15() error = %v", err)
	}
}

func TestBuildH5SceneInfo(t *testing.T) {
	sceneInfo := buildH5SceneInfo(&paymgr.UnifiedOrderRequest{
		ClientIP: "10.20.30.40",
	})
	if sceneInfo == nil {
		t.Fatal("buildH5SceneInfo() = nil")
	}
	if sceneInfo.PayerClientIp == nil || *sceneInfo.PayerClientIp != "10.20.30.40" {
		t.Fatalf("PayerClientIp = %v, want %q", sceneInfo.PayerClientIp, "10.20.30.40")
	}
	if sceneInfo.H5Info == nil {
		t.Fatal("H5Info = nil")
	}
	if sceneInfo.H5Info.Type == nil || *sceneInfo.H5Info.Type != "Wap" {
		t.Fatalf("H5Info.Type = %v, want %q", sceneInfo.H5Info.Type, "Wap")
	}
}

func TestBuildH5SceneInfoReturnsRequiredShape(t *testing.T) {
	sceneInfo := buildH5SceneInfo(&paymgr.UnifiedOrderRequest{
		ClientIP: "10.20.30.40",
	})

	if _, err := sceneInfo.MarshalJSON(); err != nil {
		t.Fatalf("SceneInfo.MarshalJSON() error = %v", err)
	}
}

var _ = h5.SceneInfo{}
