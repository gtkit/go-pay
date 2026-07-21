package alipay

import (
	"testing"
)

// 金额转换位于每次下单、查询与回调的必经路径。

func BenchmarkYuanToCent(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		if _, err := yuanToCent("1234.56"); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkCentToYuan(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		_ = centToYuan(123456)
	}
}
