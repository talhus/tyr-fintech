package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

var allConfigEnvKeys = []string{
	"ENV",
	"ENABLE_DEMO_SEED",
	"DATABASE_URL",
	"REDIS_URL",
	"REDIS_ADDR",
	"RABBITMQ_URL",
	"JWT_SECRET",
	"API_HOST",
	"PORT",
	"API_PORT",
	"CARD_ENCRYPTION_KEY",
	"FRONTEND_URL",
	"ALLOWED_ORIGINS",
}

func unsetEnv(t *testing.T, key string) {
	t.Helper()
	prev, existed := os.LookupEnv(key)
	if err := os.Unsetenv(key); err != nil {
		t.Fatalf("failed to unset env %q: %v", key, err)
	}
	t.Cleanup(func() {
		if existed {
			_ = os.Setenv(key, prev)
		} else {
			_ = os.Unsetenv(key)
		}
	})
}

func clearAllConfigEnv(t *testing.T) {
	t.Helper()
	t.Chdir(t.TempDir())
	for _, key := range allConfigEnvKeys {
		unsetEnv(t, key)
	}
}

func TestNew_Defaults(t *testing.T) {
	clearAllConfigEnv(t)

	cfg := New()
	if cfg == nil {
		t.Fatal("New() returned nil")
	}

	want := &Config{
		Env:               "development",
		EnableDemoSeed:    false,
		DatabaseURL:       "postgres://admin:secretpassword@localhost:5432/fintech?sslmode=disable",
		RedisURL:          "redis:6379",
		RabbitmqURL:       "amqp://guest:guest@localhost:5672/",
		JWTSecret:         "my_secret_key",
		APIHost:           "localhost",
		APIPort:           "8081",
		CardEncryptionKey: "12345678901234567890123456789012",
		FrontendURL:       "http://localhost:3005",
		AllowedOrigins:    []string{"http://localhost:3005", "http://localhost:3000"},
	}

	if !reflect.DeepEqual(cfg, want) {
		t.Errorf("New() defaults mismatch:\ngot:  %+v\nwant: %+v", cfg, want)
	}
}

func TestNew_EnvOverrides(t *testing.T) {
	clearAllConfigEnv(t)

	t.Setenv("ENV", "production")
	t.Setenv("ENABLE_DEMO_SEED", "true")
	t.Setenv("DATABASE_URL", "postgres://prod:pass@db.internal:5432/tyr?sslmode=require")
	t.Setenv("REDIS_URL", "redis://redis.internal:6379/1")
	t.Setenv("RABBITMQ_URL", "amqp://prod:pass@mq.internal:5672/vhost")
	t.Setenv("JWT_SECRET", "prod-jwt-secret-should-be-very-long")
	t.Setenv("CARD_ENCRYPTION_KEY", "abcdefghijklmnopqrstuvwxyz012345")
	t.Setenv("FRONTEND_URL", "https://app.tyrfintech.example")
	t.Setenv("API_HOST", "0.0.0.0")
	t.Setenv("PORT", "9000")
	t.Setenv("ALLOWED_ORIGINS", "https://app.tyrfintech.example, https://admin.tyrfintech.example")

	cfg := New()
	if cfg == nil {
		t.Fatal("New() returned nil")
	}

	want := &Config{
		Env:               "production",
		EnableDemoSeed:    true,
		DatabaseURL:       "postgres://prod:pass@db.internal:5432/tyr?sslmode=require",
		RedisURL:          "redis://redis.internal:6379/1",
		RabbitmqURL:       "amqp://prod:pass@mq.internal:5672/vhost",
		JWTSecret:         "prod-jwt-secret-should-be-very-long",
		APIHost:           "0.0.0.0",
		APIPort:           "9000",
		CardEncryptionKey: "abcdefghijklmnopqrstuvwxyz012345",
		FrontendURL:       "https://app.tyrfintech.example",
		AllowedOrigins:    []string{"https://app.tyrfintech.example", "https://admin.tyrfintech.example"},
	}

	if !reflect.DeepEqual(cfg, want) {
		t.Errorf("New() overrides mismatch:\ngot:  %+v\nwant: %+v", cfg, want)
	}
}

func TestNew_PortPrecedence(t *testing.T) {
	cases := []struct {
		name       string
		setPort    bool
		portVal    string
		setAPIPort bool
		apiPortVal string
		want       string
	}{
		{
			name: "both unset uses default 8081",
			want: "8081",
		},
		{
			name:       "only API_PORT set",
			setAPIPort: true,
			apiPortVal: "8082",
			want:       "8082",
		},
		{
			name:    "only PORT set",
			setPort: true,
			portVal: "9090",
			want:    "9090",
		},
		{
			name:       "PORT takes precedence over API_PORT",
			setPort:    true,
			portVal:    "9090",
			setAPIPort: true,
			apiPortVal: "8082",
			want:       "9090",
		},
		{
			name:       "empty PORT does not fall back to API_PORT due to LookupEnv",
			setPort:    true,
			portVal:    "",
			setAPIPort: true,
			apiPortVal: "8082",
			want:       "",
		},
		{
			name:       "empty API_PORT does not fall back to default due to LookupEnv",
			setAPIPort: true,
			apiPortVal: "",
			want:       "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clearAllConfigEnv(t)
			if tc.setPort {
				t.Setenv("PORT", tc.portVal)
			}
			if tc.setAPIPort {
				t.Setenv("API_PORT", tc.apiPortVal)
			}

			cfg := New()
			if cfg.APIPort != tc.want {
				t.Errorf("cfg.APIPort = %q, want %q", cfg.APIPort, tc.want)
			}
		})
	}
}

func TestNew_RedisPrecedence(t *testing.T) {
	cases := []struct {
		name         string
		setRedisURL  bool
		redisURLVal  string
		setRedisAddr bool
		redisAddrVal string
		want         string
	}{
		{
			name: "both unset uses default redis:6379",
			want: "redis:6379",
		},
		{
			name:         "only REDIS_ADDR set",
			setRedisAddr: true,
			redisAddrVal: "localhost:6380",
			want:         "localhost:6380",
		},
		{
			name:        "only REDIS_URL set",
			setRedisURL: true,
			redisURLVal: "redis://cache.internal:6379/2",
			want:        "redis://cache.internal:6379/2",
		},
		{
			name:         "REDIS_URL takes precedence over REDIS_ADDR",
			setRedisURL:  true,
			redisURLVal:  "redis://cache.internal:6379/2",
			setRedisAddr: true,
			redisAddrVal: "localhost:6380",
			want:         "redis://cache.internal:6379/2",
		},
		{
			name:         "empty REDIS_URL does not fall back to REDIS_ADDR due to LookupEnv",
			setRedisURL:  true,
			redisURLVal:  "",
			setRedisAddr: true,
			redisAddrVal: "localhost:6380",
			want:         "",
		},
		{
			name:         "empty REDIS_ADDR does not fall back to default due to LookupEnv",
			setRedisAddr: true,
			redisAddrVal: "",
			want:         "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clearAllConfigEnv(t)
			if tc.setRedisURL {
				t.Setenv("REDIS_URL", tc.redisURLVal)
			}
			if tc.setRedisAddr {
				t.Setenv("REDIS_ADDR", tc.redisAddrVal)
			}

			cfg := New()
			if cfg.RedisURL != tc.want {
				t.Errorf("cfg.RedisURL = %q, want %q", cfg.RedisURL, tc.want)
			}
		})
	}
}

func TestNew_EnableDemoSeed(t *testing.T) {
	cases := []struct {
		name string
		set  bool
		val  string
		want bool
	}{
		{name: "unset defaults to false", set: false, want: false},
		{name: "true", set: true, val: "true", want: true},
		{name: "TRUE uppercase with whitespace", set: true, val: "  TRUE ", want: true},
		{name: "1", set: true, val: "1", want: true},
		{name: "yes", set: true, val: "yes", want: true},
		{name: "false", set: true, val: "false", want: false},
		{name: "0", set: true, val: "0", want: false},
		{name: "empty string", set: true, val: "", want: false},
		{name: "invalid falls back to false", set: true, val: "invalid", want: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clearAllConfigEnv(t)
			if tc.set {
				t.Setenv("ENABLE_DEMO_SEED", tc.val)
			}

			cfg := New()
			if cfg.EnableDemoSeed != tc.want {
				t.Errorf("cfg.EnableDemoSeed = %v, want %v", cfg.EnableDemoSeed, tc.want)
			}
		})
	}
}

func TestNew_AllowedOrigins(t *testing.T) {
	cases := []struct {
		name string
		set  bool
		val  string
		want []string
	}{
		{
			name: "unset uses defaults",
			set:  false,
			want: []string{"http://localhost:3005", "http://localhost:3000"},
		},
		{
			name: "single origin",
			set:  true,
			val:  "https://single.example",
			want: []string{"https://single.example"},
		},
		{
			name: "multiple origins with whitespace and trailing comma",
			set:  true,
			val:  "  https://a.example , \thttps://b.example\n, , https://c.example, ",
			want: []string{"https://a.example", "https://b.example", "https://c.example"},
		},
		{
			name: "empty string returns nil slice (LookupEnv behavior)",
			set:  true,
			val:  "",
			want: nil,
		},
		{
			name: "whitespace only returns nil slice",
			set:  true,
			val:  "   ,  ,  ",
			want: nil,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clearAllConfigEnv(t)
			if tc.set {
				t.Setenv("ALLOWED_ORIGINS", tc.val)
			}

			cfg := New()
			if !reflect.DeepEqual(cfg.AllowedOrigins, tc.want) {
				t.Errorf("cfg.AllowedOrigins = %#v, want %#v", cfg.AllowedOrigins, tc.want)
			}
		})
	}
}

func TestParseCommaSeparated(t *testing.T) {
	cases := []struct {
		name  string
		input string
		want  []string
	}{
		{
			name:  "empty string",
			input: "",
			want:  nil,
		},
		{
			name:  "whitespace only",
			input: "   \t\n  ",
			want:  nil,
		},
		{
			name:  "commas only",
			input: ",,,",
			want:  nil,
		},
		{
			name:  "commas and whitespace only",
			input: " , \t , \n , ",
			want:  nil,
		},
		{
			name:  "single origin",
			input: "http://localhost:3000",
			want:  []string{"http://localhost:3000"},
		},
		{
			name:  "single origin with surrounding whitespace",
			input: "  \thttp://localhost:3000\n ",
			want:  []string{"http://localhost:3000"},
		},
		{
			name:  "multiple origins trimmed",
			input: " https://a.example , https://b.example ",
			want:  []string{"https://a.example", "https://b.example"},
		},
		{
			name:  "empty segments ignored",
			input: "https://a.example,,   ,https://b.example",
			want:  []string{"https://a.example", "https://b.example"},
		},
		{
			name:  "trailing comma",
			input: "https://a.example,https://b.example,",
			want:  []string{"https://a.example", "https://b.example"},
		},
		{
			name:  "leading comma",
			input: ",https://a.example",
			want:  []string{"https://a.example"},
		},
		{
			name:  "leading and trailing commas",
			input: ",https://a.example,https://b.example,",
			want:  []string{"https://a.example", "https://b.example"},
		},
		{
			name:  "preserves order and duplicates",
			input: "https://a.example,https://b.example,https://a.example",
			want:  []string{"https://a.example", "https://b.example", "https://a.example"},
		},
		{
			name:  "preserves ports and paths",
			input: "http://localhost:3005, https://api.example.com:8443/v1",
			want:  []string{"http://localhost:3005", "https://api.example.com:8443/v1"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := parseCommaSeparated(tc.input)
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("parseCommaSeparated(%q) = %#v, want %#v", tc.input, got, tc.want)
			}
		})
	}

	t.Run("large list with empty gaps", func(t *testing.T) {
		const count = 100
		items := make([]string, count)
		for i := range count {
			items[i] = "https://origin.example"
		}
		input := strings.Join(items, " , , ") + ","
		got := parseCommaSeparated(input)
		if !reflect.DeepEqual(got, items) {
			t.Errorf("parseCommaSeparated(large list) len = %d, want %d", len(got), len(items))
		}
	})
}

func TestGetEnv(t *testing.T) {
	const key = "TYR_FINTECH_TEST_GET_ENV_KEY"

	t.Run("unset returns fallback", func(t *testing.T) {
		unsetEnv(t, key)
		if got := getEnv(key, "fallback"); got != "fallback" {
			t.Errorf("getEnv = %q, want %q", got, "fallback")
		}
	})

	t.Run("set returns value", func(t *testing.T) {
		t.Setenv(key, "configured")
		if got := getEnv(key, "fallback"); got != "configured" {
			t.Errorf("getEnv = %q, want %q", got, "configured")
		}
	})

	t.Run("set to empty string returns empty string", func(t *testing.T) {
		t.Setenv(key, "")
		if got := getEnv(key, "fallback"); got != "" {
			t.Errorf("getEnv = %q, want %q", got, "")
		}
	})

	t.Run("set to whitespace returns whitespace", func(t *testing.T) {
		t.Setenv(key, "  ")
		if got := getEnv(key, "fallback"); got != "  " {
			t.Errorf("getEnv = %q, want %q", got, "  ")
		}
	})
}

func TestNew_DotEnvLoadsUnsetAndDoesNotOverride(t *testing.T) {
	tempDir := t.TempDir()
	t.Chdir(tempDir)
	for _, key := range allConfigEnvKeys {
		unsetEnv(t, key)
	}

	dotenvContent := strings.Join([]string{
		"ENV=staging",
		"API_HOST=dotenv.local",
		"PORT=7070",
	}, "\n")
	if err := os.WriteFile(filepath.Join(tempDir, ".env"), []byte(dotenvContent), 0o600); err != nil {
		t.Fatalf("failed to write temp .env file: %v", err)
	}

	t.Setenv("ENV", "production")

	cfg := New()
	if cfg.Env != "production" {
		t.Errorf("cfg.Env = %q, want %q (process env should override .env)", cfg.Env, "production")
	}
	if cfg.APIHost != "dotenv.local" {
		t.Errorf("cfg.APIHost = %q, want %q (should load from .env)", cfg.APIHost, "dotenv.local")
	}
	if cfg.APIPort != "7070" {
		t.Errorf("cfg.APIPort = %q, want %q (should load from .env)", cfg.APIPort, "7070")
	}
	if cfg.RedisURL != "redis:6379" {
		t.Errorf("cfg.RedisURL = %q, want %q (should remain default)", cfg.RedisURL, "redis:6379")
	}
}
