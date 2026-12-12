package wallet

import (
	"reflect"
	"time"
)

// UTC 返回 v 的一份拷贝，其中所有 time.Time / *time.Time 字段（含嵌入结构、切片元素）都换成 UTC。
//
// README「API 的 JSON 约定」要求时间以 UTC 的 RFC3339 输出，但 pgx 按进程本地时区返回 timestamptz（admin 已在「跨模块需求」提给底座）。
// 底座在 db.Open 统一处理之前，money 组（wallet、payment、billing）的响应在写出前过一遍这里。
func UTC(v any) any {
	if v == nil {
		return nil
	}
	p := reflect.New(reflect.TypeOf(v))
	p.Elem().Set(reflect.ValueOf(v))
	normalizeTimes(p)
	return p.Interface()
}

var timeType = reflect.TypeOf(time.Time{})

func normalizeTimes(rv reflect.Value) {
	switch rv.Kind() {
	case reflect.Pointer, reflect.Interface:
		if !rv.IsNil() {
			normalizeTimes(rv.Elem())
		}
	case reflect.Struct:
		if rv.Type() == timeType {
			if rv.CanSet() {
				rv.Set(reflect.ValueOf(rv.Interface().(time.Time).UTC()))
			}
			return
		}
		for i := 0; i < rv.NumField(); i++ {
			if f := rv.Field(i); f.CanSet() {
				normalizeTimes(f)
			}
		}
	case reflect.Slice, reflect.Array:
		for i := 0; i < rv.Len(); i++ {
			normalizeTimes(rv.Index(i))
		}
	}
}
