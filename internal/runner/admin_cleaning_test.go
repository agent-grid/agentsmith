package runner

import (
	"reflect"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"
)

// Walk the exported reply schema, not a second hand-maintained field list.
// Adding a public string field without cleaning it must break this test.
func TestCleanAdminReplyEveryString(t *testing.T) {
	var reply adminReply
	payload := "\x1b]52;clipboard\a\n\u202e" + strings.Repeat("界", 700)
	walkReplyStrings(reflect.ValueOf(&reply), true, func(v reflect.Value) { v.SetString(payload) })
	cleanAdminReply(&reply)
	count := 0
	walkReplyStrings(reflect.ValueOf(&reply), false, func(v reflect.Value) {
		count++
		s := v.String()
		if len(s) > 1024 || !utf8.ValidString(s) || strings.IndexFunc(s, func(r rune) bool { return unicode.IsControl(r) || !unicode.IsPrint(r) }) >= 0 {
			t.Errorf("unclean reply string: length %d", len(s))
		}
	})
	if count < 10 {
		t.Fatalf("reflection did not visit reply schema: %d strings", count)
	}
}

func walkReplyStrings(v reflect.Value, fill bool, visit func(reflect.Value)) {
	switch v.Kind() {
	case reflect.String:
		visit(v)
	case reflect.Pointer:
		if fill && v.IsNil() {
			v.Set(reflect.New(v.Type().Elem()))
		}
		if !v.IsNil() {
			walkReplyStrings(v.Elem(), fill, visit)
		}
	case reflect.Struct:
		for i := 0; i < v.NumField(); i++ {
			if v.Type().Field(i).PkgPath == "" {
				walkReplyStrings(v.Field(i), fill, visit)
			}
		}
	case reflect.Slice, reflect.Array:
		if fill && v.Kind() == reflect.Slice {
			v.Set(reflect.MakeSlice(v.Type(), 1, 1))
		}
		for i := 0; i < v.Len(); i++ {
			walkReplyStrings(v.Index(i), fill, visit)
		}
	case reflect.Map:
		if fill {
			key, value := reflect.New(v.Type().Key()).Elem(), reflect.New(v.Type().Elem()).Elem()
			walkReplyStrings(key, true, visit)
			walkReplyStrings(value, true, visit)
			v.Set(reflect.MakeMap(v.Type()))
			v.SetMapIndex(key, value)
		} else {
			iter := v.MapRange()
			for iter.Next() {
				walkReplyStrings(iter.Key(), false, visit)
				walkReplyStrings(iter.Value(), false, visit)
			}
		}
	}
}
