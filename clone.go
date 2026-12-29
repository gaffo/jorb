package jorb

import (
	"encoding/json"
	"reflect"
	"sync"
)

// cloneContext copies a job context, so a full write can save the copy while Exec changes the original.
// Unexported fields and fields tagged json:"-" are not copied: whatever they point to is shared with the
// original. A MarshalJSON that reads them can crash the program if Exec changes them at the same time, unless
// the type guards them with its own lock.
func cloneContext[JC any](c JC) JC {
	v := reflect.ValueOf(&c).Elem()
	v.Set(cloneValue(v, map[cloneKey]reflect.Value{}))
	return c
}

type cloneKey struct {
	ptr uintptr
	typ reflect.Type
}

// cloneValue returns a deep copy of v. seen records the pointers and maps already copied, so two fields that
// point to the same thing still do in the copy, and a pointer or map that leads back to itself does not loop
// forever. A slice that contains itself does; JSON can't save one either.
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
			if locksItself(v.Type().Elem()) {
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
		out := reflect.New(v.Type()).Elem()
		out.Set(v)
		cloneFields(out, seen)
		return out
	}
	return v
}

// cloneFields replaces the fields of the struct v that are written to JSON with copies.
func cloneFields(v reflect.Value, seen map[cloneKey]reflect.Value) {
	for i := 0; i < v.NumField(); i++ {
		f := v.Type().Field(i)
		switch {
		case f.Tag.Get("json") == "-":
		case f.IsExported():
			v.Field(i).Set(cloneValue(v.Field(i), seen))
		case f.Anonymous && f.Type.Kind() == reflect.Struct:
			// JSON writes the exported fields of an embedded struct even if its type name is not exported.
			// Go doesn't allow setting the struct as a whole, only the fields inside it.
			cloneFields(v.Field(i), seen)
		}
	}
}

func cloneElems(v reflect.Value, seen map[cloneKey]reflect.Value) {
	switch v.Type().Elem().Kind() {
	case reflect.Interface, reflect.Pointer, reflect.Map, reflect.Slice, reflect.Array, reflect.Struct:
		for i := 0; i < v.Len(); i++ {
			v.Index(i).Set(cloneValue(v.Index(i), seen))
		}
	}
}

var (
	jsonMarshalerType = reflect.TypeOf((*json.Marshaler)(nil)).Elem()
	lockerType        = reflect.TypeOf((*sync.Locker)(nil)).Elem()
)

// locksItself reports whether t is a struct with its own MarshalJSON and a lock. It is safe to write while Exec
// changes it, but a copy would have a different lock for the same unexported data.
func locksItself(t reflect.Type) bool {
	if t.Kind() != reflect.Struct || !reflect.PointerTo(t).Implements(jsonMarshalerType) {
		return false
	}
	for i := 0; i < t.NumField(); i++ {
		if f := t.Field(i).Type; f.Implements(lockerType) || reflect.PointerTo(f).Implements(lockerType) {
			return true
		}
	}
	return false
}
