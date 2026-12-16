package tools

import (
	"errors"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/sriharip316/mariadb-ops-mcp/internal/envelope"
)

func TestGetServerVariables(t *testing.T) {
	t.Run("validation errors", func(t *testing.T) {
		rig := newTestRig(t)

		_, env, _ := rig.runner.GetServerVariables(t.Context(), nil, GetServerVariablesInput{
			ServerName: "db-01",
			Groups:     []string{"bogus"},
		})
		if env.Error == nil || env.Error.Code != envelope.ErrInvalidArgument {
			t.Fatalf("expected INVALID_ARGUMENT for unknown group, got %+v", env)
		}

		_, env, _ = rig.runner.GetServerVariables(t.Context(), nil, GetServerVariablesInput{
			ServerName:  "db-01",
			NamePattern: "[unclosed",
		})
		if env.Error == nil || env.Error.Code != envelope.ErrInvalidArgument {
			t.Fatalf("expected INVALID_ARGUMENT for bad regex, got %+v", env)
		}
	})

	t.Run("groups query with regex filter", func(t *testing.T) {
		rig := newTestRig(t)
		rig.mock.ExpectQuery("FROM information_schema\\.GLOBAL_VARIABLES WHERE VARIABLE_NAME IN").
			WillReturnRows(sqlmock.NewRows([]string{"VARIABLE_NAME", "VARIABLE_VALUE"}).
				AddRow("innodb_buffer_pool_size", "1073741824").
				AddRow("tmp_table_size", "16777216"))

		res, env, err := rig.runner.GetServerVariables(t.Context(), nil, GetServerVariablesInput{
			ServerName:  "db-01",
			Groups:      []string{"MEMORY"},
			NamePattern: "^innodb_",
		})
		if err != nil || res.IsError {
			t.Fatalf("unexpected err: res=%+v err=%v", res, err)
		}
		out := decodeEnvelopeData[GetServerVariablesOutput](t, env)
		if out.Count != 1 || out.Variables["innodb_buffer_pool_size"] != "1073741824" {
			t.Fatalf("unexpected variables output: %+v", out)
		}
	})

	t.Run("name_pattern only queries all variables", func(t *testing.T) {
		rig := newTestRig(t)
		rig.mock.ExpectQuery("SELECT VARIABLE_NAME, VARIABLE_VALUE FROM information_schema\\.GLOBAL_VARIABLES ORDER BY").
			WillReturnRows(sqlmock.NewRows([]string{"VARIABLE_NAME", "VARIABLE_VALUE"}).
				AddRow("max_connections", "500").
				AddRow("version", "11.8.6-MariaDB"))

		res, env, _ := rig.runner.GetServerVariables(t.Context(), nil, GetServerVariablesInput{
			ServerName:  "db-01",
			NamePattern: "^max_",
		})
		if res.IsError {
			t.Fatalf("unexpected err: %+v", env)
		}
		out := decodeEnvelopeData[GetServerVariablesOutput](t, env)
		if out.Count != 1 || out.Variables["max_connections"] != "500" {
			t.Fatalf("unexpected output: %+v", out)
		}
	})

	t.Run("SQL query failure", func(t *testing.T) {
		rig := newTestRig(t)
		rig.mock.ExpectQuery("FROM information_schema\\.GLOBAL_VARIABLES").
			WillReturnError(errors.New("db failed"))

		res, env, _ := rig.runner.GetServerVariables(t.Context(), nil, GetServerVariablesInput{
			ServerName: "db-01",
			Groups:     []string{"innodb"},
		})
		if !res.IsError || env.Error == nil || env.Error.Code != envelope.ErrMariaDBError {
			t.Fatalf("expected MARIADB_ERROR, got %+v", env)
		}
	})
}
