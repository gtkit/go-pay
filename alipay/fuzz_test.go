package alipay

// 回调报文中的金额与时间字段来自外部不可信输入，解析函数是安全边界，
// 用 Fuzz 验证任意输入下不 panic 且错误语义自洽。

import (
	"testing"
)

func FuzzYuanToCent(f *testing.F) {
	for _, seed := range []string{
		"0.29", "33.33", "56.43", " 1.20 ", ".99", "-1.05", "+2.00",
		"0.100", "1.234", "12.3.4", "abc", "", "-", "1.2a",
		"92233720368547758.07", "92233720368547758.08", "9999999999999999999999",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, s string) {
		cent, err := yuanToCent(s)
		if err != nil {
			if cent != 0 {
				t.Errorf("yuanToCent(%q) 错误路径必须返回 0，得到 %d", s, cent)
			}
			return
		}
		// 往返性质：解析成功的值经 centToYuan 规范化后必可重解析且值不变
		normalized := centToYuan(cent)
		round, err2 := yuanToCent(normalized)
		if err2 != nil {
			t.Errorf("yuanToCent(%q)=%d，规范化 %q 重解析失败: %v", s, cent, normalized, err2)
			return
		}
		if round != cent {
			t.Errorf("往返不一致: yuanToCent(%q)=%d，重解析 %q 得 %d", s, cent, normalized, round)
		}
	})
}

func FuzzParseCNTime(f *testing.F) {
	for _, seed := range []string{
		"2026-07-20 12:00:00", "0001-01-01 00:00:00", "9999-12-31 23:59:59",
		"not-a-time", "2026-13-40 25:61:61", "", "2026-07-20T12:00:00Z",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, s string) {
		tm, err := parseCNTime(s)
		if err == nil && tm.Location() != cnLocation {
			t.Errorf("parseCNTime(%q) 成功时时区必须为 UTC+8，得到 %v", s, tm.Location())
		}
	})
}
