package jorb

import (
	"encoding/json"
	"reflect"
)

// cloneContext copies a job context so a full write can save the job while Exec is changing it.
// Anything that isn't written to JSON is not copied, nor are types with their own MarshalJSON.
func cloneContext[JC any](c JC) JC {
	v := reflect.ValueOf(&c).Elem()
	v.Set(cloneValue(v, map[cloneKey]reflect.Value{}))
	return c
}

type cloneKey struct {
	ptr uintptr
	typ reflect.Type
}

var jsonMarshalerType = reflect.TypeOf((*json.Marshaler)(nil)).Elem()

// cloneValue returns a deep copy of v. seen records the pointers and maps already copied, so two fields that
// point to the same thing still do in the copy, and a value that points to itself does not loop forever.
func cloneValue(v reflect.Value, seen map[cloneKey]reflect.Value) reflect.Value {
	switch v.Kind() {
	case reflect.Interface:
		if v.IsNil() {
			return v
		}
		out := reflect.New(v.Type()).Elem()
		out.Set(cloneValue(v.Elem(), seen))
		return out
	case reflect.Pointer, reflect.Map:
		if v.IsNil() {
			return v
		}
		key := cloneKey{v.Pointer(), v.Type()}
		if out, ok := seen[key]; ok {
			return out
		}
		if v.Kind() == reflect.Pointer {
			if isOpaque(v.Type().Elem()) {
				return v
			}
			out := reflect.New(v.Type().Elem())
			if out.Type() != v.Type() {
				out = out.Convert(v.Type())
			}
			seen[key] = out
			out.Elem().Set(cloneValue(v.Elem(), seen))
			return out
		}
		out := reflect.MakeMapWithSize(v.Type(), v.Len())
		seen[key] = out
		for it := v.MapRange(); it.Next(); {
			out.SetMapIndex(it.Key(), cloneValue(it.Value(), seen))
		}
		return out
	case reflect.Slice:
		if v.IsNil() {
			return v
		}
		out := reflect.MakeSlice(v.Type(), v.Len(), v.Len())
		reflect.Copy(out, v)
		cloneElems(out, seen)
		return out
	case reflect.Array:
		out := reflect.New(v.Type()).Elem()
		out.Set(v)
		cloneElems(out, seen)
		return out
	case reflect.Struct:
		if isOpaque(v.Type()) {
			return v
		}
		out := reflect.New(v.Type()).Elem()
		out.Set(v)
		for i := 0; i < v.NumField(); i++ {
			f := v.Type().Field(i)
			if f.IsExported() && f.Tag.Get("json") != "-" {
				out.Field(i).Set(cloneValue(out.Field(i), seen))
			}
		}
		return out
	}
	return v
}

func cloneElems(v reflect.Value, seen map[cloneKey]reflect.Value) {
	switch v.Type().Elem().Kind() {
	case reflect.Interface, reflect.Pointer, reflect.Map, reflect.Slice, reflect.Array, reflect.Struct:
		for i := 0; i < v.Len(); i++ {
			v.Index(i).Set(cloneValue(v.Index(i), seen))
		}
	}
}

// isOpaque reports whether t is a struct with its own MarshalJSON, which is kept as is.
func isOpaque(t reflect.Type) bool {
	return t.Kind() == reflect.Struct && (t.Implements(jsonMarshalerType) || reflect.PointerTo(t).Implements(jsonMarshalerType))
}
