package config

import (
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"testing"
)

// Matches config fields that must stay hidden from aliases
var secretFieldPattern = regexp.MustCompile(`(?i)(secret|token|password|api_?key)`)

func TestSecretConfigFieldsCarrySecretTag(t *testing.T) {
	assertSecretTags(t, reflect.TypeOf(Config{}), "Config")
}

func assertSecretTags(t *testing.T, typ reflect.Type, path string) {
	t.Helper()
	for i := 0; i < typ.NumField(); i++ {
		field := typ.Field(i)
		fieldPath := path + "." + field.Name
		ft := field.Type
		for ft.Kind() == reflect.Pointer {
			ft = ft.Elem()
		}
		if ft.Kind() == reflect.Struct {
			assertSecretTags(t, ft, fieldPath)
			continue
		}
		if secretFieldPattern.MatchString(field.Name) && field.Tag.Get("alias") != "secret" {
			t.Errorf("field %s matches secret pattern without alias secret tag", fieldPath)
		}
	}
}
func TestAsyncCommands(t *testing.T) {
	for _, tt := range []struct {
		name, yaml, env string
		want            []string
	}{
		{"defaults", "{}", "", []string{"spark", "spark:spark"}},
		{"replace", "minecraft:\n  async_commands: [plugin report]", "", []string{"plugin report"}},
		{"disable", "minecraft:\n  async_commands: []", "", []string{}},
		{"env", "minecraft:\n  async_commands: [other]", "spark,plugin report", []string{"spark", "plugin report"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("DISCOPANEL_MINECRAFT_ASYNC_COMMANDS", tt.env)
			path := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(path, []byte(tt.yaml), 0600); err != nil {
				t.Fatal(err)
			}
			cfg, err := Load(path)
			if err != nil {
				t.Fatal(err)
			}
			if got := cfg.Minecraft.AsyncCommands; !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("got %#v, want %#v", got, tt.want)
			}
		})
	}
}
