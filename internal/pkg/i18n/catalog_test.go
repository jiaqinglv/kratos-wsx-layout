package i18n

import (
	"testing"

	v1 "kratos-wsx-layout/api/todo/v1"
)

func TestEmbeddedCatalogsConsistent(t *testing.T) {
	catalogs, err := loadCatalogs(localeFS, "locales")
	if err != nil {
		t.Fatalf("loadCatalogs() error = %v", err)
	}
	en, ok := catalogs["en"]
	if !ok {
		t.Fatal("embedded en catalog missing")
	}
	zh, ok := catalogs["zh-CN"]
	if !ok {
		t.Fatal("embedded zh-CN catalog missing")
	}
	for key := range en {
		if zh[key] == "" {
			t.Errorf("zh-CN missing key %q", key)
		}
	}
	for key := range zh {
		if en[key] == "" {
			t.Errorf("en missing key %q", key)
		}
	}
	for value, name := range v1.ErrorReason_name {
		if v1.ErrorReason(value) == v1.ErrorReason_TODO_UNSPECIFIED {
			continue
		}
		if en[name] == "" {
			t.Errorf("en missing ErrorReason %q", name)
		}
		if zh[name] == "" {
			t.Errorf("zh-CN missing ErrorReason %q", name)
		}
	}
}
