package catalog

import (
	"bytes"
	"encoding/json"
)

// opt 是 PATCH 请求体里的可选字段：Set 表示请求里出现了这个字段，Null 表示显式传了 null（清空可空列）。
type opt[T any] struct {
	Set  bool
	Null bool
	V    T
}

func (o *opt[T]) UnmarshalJSON(b []byte) error {
	o.Set = true
	if bytes.Equal(bytes.TrimSpace(b), []byte("null")) {
		o.Null = true
		return nil
	}
	return json.Unmarshal(b, &o.V)
}

// ptr 返回 o 的值指针；未出现返回 cur，显式 null 返回 nil。
func (o opt[T]) ptr(cur *T) *T {
	if !o.Set {
		return cur
	}
	if o.Null {
		return nil
	}
	v := o.V
	return &v
}
