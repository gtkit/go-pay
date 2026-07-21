package v2

// v2 回调链路直接消费外部不可信输入：XML 报文、AES-256-ECB 密文、
// 无时区时间串。用 Fuzz 验证任意输入下不 panic 且错误语义自洽。

import (
	"testing"
	"time"
)

func FuzzDecodeXML(f *testing.F) {
	for _, seed := range [][]byte{
		[]byte("<xml><return_code>SUCCESS</return_code></xml>"),
		[]byte("<xml><a><![CDATA[v]]></a></xml>"),
		[]byte("<xml>"), []byte(""), []byte("plain text"), []byte("<xml><a>1</a><a>2</a></xml>"),
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		m, err := decodeXML(data)
		if err == nil && m == nil {
			t.Errorf("decodeXML 成功时必须返回非 nil 参数表，输入 %q", data)
		}
	})
}

func FuzzDecryptRefundReqInfo(f *testing.F) {
	f.Add("!!!not-base64!!!")
	f.Add("aGVsbG8=") // 合法 base64 但长度不是块大小整数倍
	f.Add("")
	f.Fuzz(func(t *testing.T, reqInfo string) {
		plain, err := decryptRefundReqInfo(reqInfo, officialKey)
		if err == nil && plain == nil {
			t.Errorf("decryptRefundReqInfo 成功时必须返回非 nil 明文，输入 %q", reqInfo)
		}
	})
}

func FuzzParseV2Time(f *testing.F) {
	for _, seed := range []string{
		"20180608103454", "2018-06-08 10:34:54", "", "not-a-time", "20181332256161",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, s string) {
		tm, err := parseV2Time(s)
		if s == "" {
			if err != nil || !tm.IsZero() {
				t.Errorf("parseV2Time(\"\") 空串必须返回零值且无错误，得到 %v, %v", tm, err)
			}
			return
		}
		if err == nil && tm.Location() != beijing && !tm.Equal(time.Time{}) {
			t.Errorf("parseV2Time(%q) 成功时时区必须为北京时间，得到 %v", s, tm.Location())
		}
	})
}
