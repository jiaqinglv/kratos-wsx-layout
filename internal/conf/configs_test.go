package conf_test

import (
	"path/filepath"
	"testing"

	"kratos-wsx-layout/internal/conf"
	"kratos-wsx-layout/internal/pkg/configx"

	"github.com/go-kratos/kratos/v3/config"
)

func TestConfigsLoadAndValidate(t *testing.T) {
	configsDir := filepath.Join("..", "..", "configs")
	for _, envName := range []string{"dev", "test", "prod"} {
		t.Run(envName, func(t *testing.T) {
			if envName == "prod" {
				t.Setenv("JWT_SECRET", "test-secret")
			}
			sources, err := configx.Sources(configsDir, envName)
			if err != nil {
				t.Fatalf("configx.Sources() error = %v", err)
			}
			c := config.New(
				config.WithSource(sources...),
				config.WithResolver(configx.Resolver),
			)
			defer c.Close()
			if err := c.Load(); err != nil {
				t.Fatalf("Load() error = %v", err)
			}
			var bc conf.Bootstrap
			if err := c.Scan(&bc); err != nil {
				t.Fatalf("Scan() error = %v", err)
			}
			if err := conf.Validate(&bc); err != nil {
				t.Fatalf("Validate() error = %v", err)
			}
			if envName == "dev" && !bc.GetServer().GetPprof() {
				t.Fatal("dev pprof should be enabled")
			}
			if envName == "prod" && !bc.GetAuth().GetEnabled() {
				t.Fatal("prod auth should be enabled")
			}
		})
	}
}
