//go:build integration

package service

import (
	"database/sql"
	"regexp"
	"strconv"
	"testing"

	"github.com/lib/pq"
	"github.com/stretchr/testify/require"

	"git.aegis-hq.xyz/coldforge/cloistr-blossom/db"
)

// A password may hold any character: the server must reach a real Postgres
// with it, and the setting after an empty one must survive.
func TestPostgresPasswordMayHoldAnyCharacter(t *testing.T) {
	setting := func(name string) string {
		m := regexp.MustCompile(`\b` + name + `=(\S+)`).FindStringSubmatch(integrationDSN)
		require.NotNil(t, m, name)
		return m[1]
	}
	port, err := strconv.Atoi(setting("port"))
	require.NoError(t, err)

	admin, err := sql.Open("postgres", integrationDSN)
	require.NoError(t, err)
	defer admin.Close()

	for i, password := range []string{`two words`, `it's`, `back\slash`, `ends in \`, `a=b host=elsewhere`} {
		t.Run(password, func(t *testing.T) {
			role := "odd_password_" + strconv.Itoa(i)
			_, err := admin.Exec("CREATE ROLE " + role + " LOGIN PASSWORD " + pq.QuoteLiteral(password))
			require.NoError(t, err)
			_, err = admin.Exec("CREATE SCHEMA " + role + " AUTHORIZATION " + role)
			require.NoError(t, err)
			_, err = admin.Exec("ALTER ROLE " + role + " SET search_path = " + role)
			require.NoError(t, err)

			conf := db.DBConfig{Driver: "postgres", Host: setting("host"), Port: port, User: role,
				Password: password, Database: setting("dbname"), SSLMode: "disable"}
			database, err := db.NewDBWithConfig(conf, "../../db/migrations")
			require.NoError(t, err)
			defer database.Close()
			var user string
			require.NoError(t, database.QueryRow("SELECT current_user").Scan(&user))
			require.Equal(t, role, user)

			conf.Password = password + "x"
			_, err = db.NewDBWithConfig(conf, "../../db/migrations")
			require.ErrorContains(t, err, "password authentication failed")
		})
	}
}
