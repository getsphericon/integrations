package catalog

import (
	"reflect"
	"testing"
)

// Registration cannot tell a forgotten field from an operation the provider does not offer.
func TestNoBundledAdapterHasAnOperationItsProviderLeavesOut(t *testing.T) {
	deployment, err := parseDeploymentOptions("")
	if err != nil {
		t.Fatal(err)
	}
	for _, provider := range bundled(Options{}, deployment) {
		var adapters, empty []reflect.StructField
		fields := reflect.ValueOf(provider)
		for field, value := range fields.Fields() {
			switch {
			case field.Type.Kind() != reflect.Interface:
			case value.IsNil():
				empty = append(empty, field)
			default:
				adapters = append(adapters, field)
			}
		}
		for _, left := range empty {
			for _, filled := range adapters {
				adapter := fields.FieldByIndex(filled.Index).Elem().Type()
				if adapter.Implements(left.Type) {
					t.Errorf("%s: %v in %s has the methods of the empty %s", provider.Manifest.GetProviderId(), adapter, filled.Name, left.Name)
				}
			}
		}
	}
}
