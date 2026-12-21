package pluginhost

import (
	"reflect"
	"strings"
	"testing"
)

func TestV2ExportedFields(t *testing.T) {
	for k, m := range binaryMethods {
		for _, v := range []any{m.request(), m.result()} {
			seen := map[string]bool{}
			if !binaryFields(v, func(name string, _ any) {
				if seen[name] {
					t.Fatal(k, name)
				}
				seen[name] = true
			}) {
				t.Fatal(k)
			}
			for _, f := range reflect.VisibleFields(reflect.TypeOf(v).Elem()) {
				name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
				if name == "" {
					name = f.Name
				}
				if f.IsExported() && !f.Anonymous && name != "-" && f.Name != "Handler" && !seen[name] {
					t.Errorf("%s missing %s", k.Name(), name)
				}
			}
		}
	}
}
