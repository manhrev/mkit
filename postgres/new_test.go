package postgres

import (
	"testing"

	"github.com/manhrev/mkit/config"
)

func TestBuildPoolConfigSchema(t *testing.T) {
	base := func(schema string) *config.Postgres {
		return &config.Postgres{
			ConnectionParams: &config.PostgresConnectionParams{
				Host:     "localhost",
				Port:     5432,
				User:     "postgres",
				Password: "secret",
				DBName:   "app",
				SSLMode:  "disable",
				Schema:   schema,
			},
			MaxOpenConn: 10,
			MaxIdleConn: 1,
		}
	}

	t.Run("empty schema leaves search_path unset", func(t *testing.T) {
		pc, err := buildPoolConfig(base(""))
		if err != nil {
			t.Fatalf("buildPoolConfig: %v", err)
		}
		if got, ok := pc.ConnConfig.RuntimeParams["search_path"]; ok {
			t.Fatalf("search_path = %q, want unset", got)
		}
	})

	t.Run("valid schema sets search_path", func(t *testing.T) {
		pc, err := buildPoolConfig(base("tnmove"))
		if err != nil {
			t.Fatalf("buildPoolConfig: %v", err)
		}
		if got := pc.ConnConfig.RuntimeParams["search_path"]; got != "tnmove" {
			t.Fatalf("search_path = %q, want tnmove", got)
		}
	})

	t.Run("invalid schema returns error", func(t *testing.T) {
		for _, bad := range []string{"1abc", "tn-move", "a.b", "tnmove; DROP TABLE users"} {
			if _, err := buildPoolConfig(base(bad)); err == nil {
				t.Errorf("buildPoolConfig(%q) = nil, want error", bad)
			}
		}
	})
}
