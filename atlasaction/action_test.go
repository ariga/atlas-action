// Copyright 2021-present The Atlas Authors. All rights reserved.
// This source code is licensed under the Apache 2.0 license found
// in the LICENSE file in the root directory of this source tree.

package atlasaction_test

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"ariga.io/atlas-action/atlasaction"
	"ariga.io/atlas-action/atlasaction/cloud"
	"ariga.io/atlas-action/internal/cmdapi"
	"ariga.io/atlas/atlasexec"
	"ariga.io/atlas/sql/migrate"
	"ariga.io/atlas/sql/sqlcheck"
	"github.com/hashicorp/hcl/v2/hclsimple"
	_ "github.com/mattn/go-sqlite3"
	"github.com/rogpeppe/go-internal/diff"
	"github.com/rogpeppe/go-internal/testscript"
	"github.com/stretchr/testify/require"
)

func TestCopilot(t *testing.T) {
	fn := func(prompt, id, answer string) atlasaction.AtlasExec {
		return &mockAtlas{
			copilotStream: func(ctx context.Context, params *atlasexec.CopilotParams) (atlasexec.Stream[*atlasexec.CopilotMessage], error) {
				return &mockStream{msg: &atlasexec.CopilotMessage{SessionID: id, Type: "message", Content: answer}}, nil
			},
		}
	}
	t.Run("copilot", func(t *testing.T) {
		var (
			p   = "/atlas What is the capital of France?"
			scm = &mockSCM{}
			cmd = &mockCmdExecutor{
				onCommand: func(ctx context.Context, name string, args ...string) *exec.Cmd {
					return exec.CommandContext(ctx, "echo")
				},
			}
		)
		err := (&atlasaction.Actions{
			Action: &mockAction{
				inputs: map[string]string{"prompt": p},
				trigger: &atlasaction.TriggerContext{
					SCMClient: func() (atlasaction.SCMClient, error) { return scm, nil },
					Comment:   &atlasaction.Comment{Body: p},
				},
			}, Atlas: fn(p, "", "Paris."),
			CmdExecutor: cmd.ExecCmd,
		}).Copilot(context.Background())
		require.NoError(t, err)
		require.Len(t, scm.comments, 1)
		m := slices.Collect(maps.Keys(scm.comments))[0]
		require.Contains(t, m, p)
	})
}

func TestMigrateApply(t *testing.T) {
	t.Run("local dir", func(t *testing.T) {
		tt := newT(t, nil)
		tt.setInput("url", "sqlite://"+tt.db)
		tt.setInput("dir", "file://testdata/migrations/")
		err := tt.newActs(t).MigrateApply(context.Background())
		require.NoError(t, err)

		c, err := os.ReadFile(tt.env["GITHUB_STEP_SUMMARY"])
		require.NoError(t, err)
		require.Contains(t, string(c), "<td>Migrate to Version</td>\n    <td>\n      <code>20230922132634</code>")
		require.Contains(t, string(c), "Migration Passed")
		require.Contains(t, string(c), "1 migration file, 1 statement passed")
	})
	t.Run("broken migration dir", func(t *testing.T) {
		tt := newT(t, nil)
		tt.setInput("url", "sqlite://"+tt.db)
		tt.setInput("dir", "file://testdata/broken/")
		err := tt.newActs(t).MigrateApply(context.Background())
		require.EqualError(t, err, "sql/migrate: executing statement \"CREATE TABLE OrderDetails (\\n    OrderDetailID INTEGER PRIMARY KEY AUTOINCREMENT,\\n    OrderID INTEGER-\\n);\" from version \"20240619073319\": near \"-\": syntax error")

		c, err := os.ReadFile(tt.env["GITHUB_STEP_SUMMARY"])
		require.NoError(t, err)
		require.Contains(t, string(c), "<td>Migrate to Version</td>\n    <td>\n      <code>20240619073319</code>")
		require.Contains(t, string(c), "Migration Failed")
		require.Contains(t, string(c), "2 migration files, 3 statements passed, 1 failed")

	})
	t.Run("dry-run", func(t *testing.T) {
		tt := newT(t, nil)
		tt.setInput("url", "sqlite://"+tt.db)
		tt.setInput("dir", "file://testdata/migrations/")
		tt.setInput("dry-run", "true")
		err := tt.newActs(t).MigrateApply(context.Background())
		require.NoError(t, err)
		stat, err := tt.cli.MigrateStatus(context.Background(), &atlasexec.MigrateStatusParams{
			URL:    "sqlite://" + tt.db,
			DirURL: "file://testdata/migrations/",
		})
		require.NoError(t, err)
		require.Empty(t, stat.Applied)
	})
	t.Run("dry-run false", func(t *testing.T) {
		tt := newT(t, nil)
		tt.setInput("url", "sqlite://"+tt.db)
		tt.setInput("dir", "file://testdata/migrations/")
		tt.setInput("dry-run", "false")
		err := tt.newActs(t).MigrateApply(context.Background())
		require.NoError(t, err)
		stat, err := tt.cli.MigrateStatus(context.Background(), &atlasexec.MigrateStatusParams{
			URL:    "sqlite://" + tt.db,
			DirURL: "file://testdata/migrations/",
		})
		require.NoError(t, err)
		require.Len(t, stat.Applied, 1)
	})
	t.Run("tx-mode", func(t *testing.T) {
		tt := newT(t, nil)
		tt.setInput("url", "sqlite://"+tt.db)
		tt.setInput("dir", "file://testdata/migrations/")
		tt.setInput("tx-mode", "fake")
		err := tt.newActs(t).MigrateApply(context.Background())

		// The error here proves that the tx-mode was passed to atlasexec, which
		// is what we want to test.
		exp := `unknown tx-mode "fake"`
		require.ErrorContains(t, err, exp)
		m, err := tt.outputs()
		require.NoError(t, err)
		require.Contains(t, m["error"], exp)
	})
	t.Run("baseline", func(t *testing.T) {
		tt := newT(t, nil)
		tt.setInput("url", "sqlite://"+tt.db)
		tt.setInput("dir", "file://testdata/migrations/")
		tt.setInput("baseline", "111_fake")
		err := tt.newActs(t).MigrateApply(context.Background())
		// The error here proves that the baseline was passed to atlasexec, which
		// is what we want to test.
		exp := `Error: baseline version "111_fake" not found`
		require.ErrorContains(t, err, exp)
		m, err := tt.outputs()
		require.NoError(t, err)
		require.EqualValues(t, map[string]string{
			"error": exp,
		}, m)
	})
	t.Run("config-broken", func(t *testing.T) {
		tt := newT(t, nil)
		tt.setInput("config", "file://testdata/config/broken.hcl")
		err := tt.newActs(t).MigrateApply(context.Background())
		require.ErrorContains(t, err, `"testdata/config/broken.hcl" was not found`)
	})
	t.Run("config", func(t *testing.T) {
		tt := newT(t, nil)
		tt.setInput("config", "file://testdata/config/atlas.hcl")
		tt.setInput("env", "test")
		err := tt.newActs(t).MigrateApply(context.Background())
		require.NoError(t, err)
	})
	t.Run("allow-dirty", func(t *testing.T) {
		tt := newT(t, nil)
		db, err := sql.Open("sqlite3", tt.db)
		require.NoError(t, err)
		_, err = db.Exec("CREATE TABLE dirty_table (id INTEGER PRIMARY KEY)")
		require.NoError(t, err)
		tt.setInput("url", "sqlite://"+tt.db)
		tt.setInput("dir", "file://testdata/migrations/")
		err = tt.newActs(t).MigrateApply(context.Background())
		require.EqualError(t, err, "Error: sql/migrate: connected database is not clean: found multiple tables: 2. baseline version or allow-dirty is required")

		tt.setInput("allow-dirty", "true")
		err = tt.newActs(t).MigrateApply(context.Background())
		require.NoError(t, err)
	})
	t.Run("amount", func(t *testing.T) {
		tt := newT(t, nil)
		tt.setInput("url", "sqlite://"+tt.db)
		tt.setInput("dir", "file://testdata/migrations_destructive")
		tt.setInput("amount", "1")
		err := tt.newActs(t).MigrateApply(context.Background())
		require.NoError(t, err)
		// Check only one file was applied.
		c, err := os.ReadFile(tt.env["GITHUB_STEP_SUMMARY"])
		require.NoError(t, err)
		require.Contains(t, string(c), "<td>Migrate to Version</td>\n    <td>\n      <code>20230922132634</code>")
		require.Contains(t, string(c), "Migration Passed")
		require.Contains(t, string(c), "1 migration file, 1 statement passed")
	})
}

func TestMigrateDown(t *testing.T) {
	setup := func(t *testing.T) *test {
		tt := newT(t, nil)
		tt.setInput("url", "sqlite://"+tt.db)
		tt.setInput("dir", "file://testdata/down/")
		// Ensure files are applied.
		err := tt.newActs(t).MigrateApply(context.Background())
		require.NoError(t, err)
		c, err := os.ReadFile(tt.env["GITHUB_STEP_SUMMARY"])
		require.NoError(t, err)
		require.Contains(t, string(c), "<td>Migrate to Version</td>\n    <td>\n      <code>3</code>")
		require.Contains(t, string(c), "Migration Passed")
		require.Contains(t, string(c), "3 migration files, 3 statements passed")
		tt.resetOut(t)
		tt.setInput("dev-url", "sqlite://dev?mode=memory")
		return tt
	}

	t.Run("down 1 file (default)", func(t *testing.T) {
		tt := setup(t)
		require.NoError(t, tt.newActs(t).MigrateDown(context.Background()))
		require.EqualValues(t, map[string]string{
			"current":        "3",
			"target":         "2",
			"planned_count":  "1",
			"reverted_count": "1",
		}, must(tt.outputs()))
	})

	t.Run("down two files", func(t *testing.T) {
		tt := setup(t)
		tt.setInput("amount", "2")
		require.NoError(t, tt.newActs(t).MigrateDown(context.Background()))
		require.EqualValues(t, map[string]string{
			"current":        "3",
			"target":         "1",
			"planned_count":  "1", // sqlite has transactional DDL -> one file to apply
			"reverted_count": "1",
		}, must(tt.outputs()))
	})

	t.Run("down to version", func(t *testing.T) {
		t.Run("1", func(t *testing.T) {
			tt := setup(t)
			tt.setInput("to-version", "1")
			require.NoError(t, tt.newActs(t).MigrateDown(context.Background()))
			require.EqualValues(t, map[string]string{
				"current":        "3",
				"target":         "1",
				"planned_count":  "1", // sqlite has transactional DDL -> one file to apply
				"reverted_count": "1",
			}, must(tt.outputs()))
		})
		t.Run("2", func(t *testing.T) {
			tt := setup(t)
			tt.setInput("to-version", "2")
			require.NoError(t, tt.newActs(t).MigrateDown(context.Background()))
			require.EqualValues(t, map[string]string{
				"current":        "3",
				"target":         "2",
				"planned_count":  "1", // sqlite has transactional DDL -> one file to apply
				"reverted_count": "1",
			}, must(tt.outputs()))
		})
	})

	t.Run("down approval pending", func(t *testing.T) {
		tt := setup(t)
		tt.cli = must(atlasexec.NewClient("", "./mock-atlas.sh"))
		tt.setupConfigWithLogin(t, "", "")
		st := must(json.Marshal(atlasexec.MigrateDown{
			URL:    "URL",
			Status: "PENDING_USER",
		}))
		t.Setenv("TEST_ARGS", fmt.Sprintf(`migrate down --format {{ json . }} --env test --config %s --dev-url sqlite://dev?mode=memory --context {"triggerType":"GITHUB_ACTION","triggerVersion":"v1.2.3"} --url sqlite://%s --dir file://testdata/down/`, tt.configUrl, tt.db))
		t.Setenv("TEST_STDOUT", string(st))
		tt.setInput("env", "test")
		require.EqualError(t, tt.newActs(t).MigrateDown(context.Background()), "plan approval pending, review here: URL")
		require.EqualValues(t, map[string]string{"url": "URL"}, must(tt.outputs()))
	})

	t.Run("aborted", func(t *testing.T) {
		tt := setup(t)
		tt.cli = must(atlasexec.NewClient("", "./mock-atlas.sh"))
		tt.setupConfigWithLogin(t, "", "")
		st := must(json.Marshal(atlasexec.MigrateDown{
			URL:    "URL",
			Status: "ABORTED",
		}))
		t.Setenv("TEST_ARGS", fmt.Sprintf(`migrate down --format {{ json . }} --env test --config %s --dev-url sqlite://dev?mode=memory --context {"triggerType":"GITHUB_ACTION","triggerVersion":"v1.2.3"} --url sqlite://%s --dir file://testdata/down/`, tt.configUrl, tt.db))
		t.Setenv("TEST_STDOUT", string(st))
		t.Setenv("TEST_EXIT_CODE", "1")
		tt.setInput("env", "test")
		require.EqualError(t, tt.newActs(t).MigrateDown(context.Background()), "plan rejected, review here: URL")
		require.EqualValues(t, map[string]string{"url": "URL"}, must(tt.outputs()))
	})

	t.Run("wait configuration", func(t *testing.T) {
		tt := setup(t)
		tt.setupConfigWithLogin(t, "", "")
		tt.setInput("env", "test")
		tt.setInput("wait-interval", "1s") // wait one second before next attempt
		tt.setInput("wait-timeout", "2s")  // stop waiting once one second has passed
		// Considering we are waiting 1 second between attempts (~0 seconds per attempt)
		// and a maximum of 2 second to wait, expect at least 3 retries (1 immediate, 2 retries).
		counter := 0
		actions, err := atlasaction.New(
			atlasaction.WithAction(tt.act),
			atlasaction.WithAtlas(&mockAtlas{
				migrateDown: func(ctx context.Context, params *atlasexec.MigrateDownParams) (*atlasexec.MigrateDown, error) {
					counter++
					return &atlasexec.MigrateDown{
						URL:    "URL",
						Status: "PENDING_USER",
					}, nil
				},
			}))
		require.NoError(t, err)
		require.EqualError(t, actions.MigrateDown(context.Background()), "plan approval pending, review here: URL")
		require.GreaterOrEqual(t, counter, 3)
	})
}

func TestSchemaApplyWithApproval(t *testing.T) {
	setup := func(t *testing.T) *test {
		tt := newT(t, nil)
		tt.setInput("url", "sqlite://"+tt.db)
		tt.setInput("dev-url", "sqlite://file?mode=memory")
		tt.cloud.AddSchema("example", `schema "main" {}
		table "t1" {
			schema = schema.main
			column "id" {
				type = int
				null = true
			}
		}`)
		httpMock := tt.cloud.Start(t, "token")
		tt.setupConfigWithLogin(t, httpMock.URL, "token")
		tt.cloudServer = httpMock
		return tt
	}
	summary := func(t *testing.T, tt *test) string {
		t.Helper()
		b, err := os.ReadFile(tt.env["GITHUB_STEP_SUMMARY"])
		require.NoError(t, err)
		return string(b)
	}
	const pending = "Schema Plan Pending Approval"

	t.Run("generate an approval plan on every schema changes", func(t *testing.T) {
		tt := setup(t)
		// A deployment on push, which names the plan after the commit.
		tt.env["GITHUB_EVENT_NAME"] = "push"
		tt.env["GITHUB_SHA"] = "c0ffee1234567890"
		tt.env["GITHUB_RUN_ID"] = "42"
		tt.setInput("lint-review", "ALWAYS")
		tt.setInput("to", "atlas://example")
		require.ErrorContains(t, tt.newActs(t).SchemaApply(context.Background()), "cannot apply a migration plan in a PENDING state")
		out, err := tt.outputs()
		require.NoError(t, err)
		plan := out["plan"]
		require.Regexp(t, `^atlas://example/plans/commit-c0ffee12-[0-9a-f]{8}$`, plan)
		require.Equal(t, "PENDING", out["plan-status"])
		name := strings.TrimPrefix(plan, "atlas://example/plans/")
		require.Contains(t, tt.out.String(), fmt.Sprintf("Created schema plan %q for this deployment: %s", name, plan))
		require.Contains(t, tt.out.String(), fmt.Sprintf("::warning::Schema plan %q is pending approval, review here: https://a8m.atlasgo.cloud/schemas/1/plans/1", name))
		s := summary(t, tt)
		for _, want := range []string{
			pending,
			"<td>Plan Name</td>\n    <td><code>" + name + "</code></td>",
			"<td>Created</td>\n    <td>by schema/apply for this deployment</td>",
			`<td><a href="https://a8m.atlasgo.cloud/schemas/1/plans/1" target="_blank"><code>` + plan + "</code></a></td>",
			"<td>Plan Status</td>\n    <td>PENDING</td>",
			"CREATE TABLE `t1`",
			"<h4>Atlas lint results</h4>",
			"```bash\natlas schema plan approve --url " + plan + "\n```",
			"```bash\ngh run rerun 42\n```",
		} {
			require.Contains(t, s, want)
		}
	})

	t.Run("generating an approval plan that have an existing pending plan", func(t *testing.T) {
		tt := setup(t)
		tt.setInput("lint-review", "ALWAYS")
		tt.setInput("to", "atlas://example")
		tt.cloud.AddPlan("pr-0-r1cgcsfo", "example", "PENDING", "R1cGcSfo1oWYK4dz+7WvgCtE/QppFo9lKFEqEDzoS4o=", "IILaNACeZkEfb09c0HSdi5lPLLrWf4PAo/KtDcMUxsk=")
		require.ErrorContains(t, tt.newActs(t).SchemaApply(context.Background()), "cannot apply a migration plan in a PENDING state")
		require.ErrorContains(t, tt.newActs(t).SchemaApply(context.Background()), "atlas schema plan approve --url atlas://repo/schema/example/plans/pr-0-r1cgcsfo")
		require.Contains(t, tt.out.String(), `Found schema plan "pr-0-r1cgcsfo", created in pull request #0: atlas://repo/schema/example/plans/pr-0-r1cgcsfo`)
		out, err := tt.outputs()
		require.NoError(t, err)
		require.Equal(t, "atlas://repo/schema/example/plans/pr-0-r1cgcsfo", out["plan"])
		require.Equal(t, "PENDING", out["plan-status"])
		s := summary(t, tt)
		require.Contains(t, s, "<td>Created</td>\n    <td>in pull request #0</td>")
		// Lint results are reported when the plan is created.
		require.NotContains(t, s, "Atlas lint results")
	})

	t.Run("generating an approval plan when having > 1 pending plan", func(t *testing.T) {
		tt := setup(t)
		tt.setInput("lint-review", "ALWAYS")
		tt.setInput("to", "atlas://example")
		const migration = `create table "t1" ("id" int null);`
		tt.cloud.AddPlanWithMigration("pr-0-r1cgcsfo", "example", "PENDING", "R1cGcSfo1oWYK4dz+7WvgCtE/QppFo9lKFEqEDzoS4o=", "IILaNACeZkEfb09c0HSdi5lPLLrWf4PAo/KtDcMUxsk=", migration)
		tt.cloud.AddPlanWithMigration("pr-0-r1cgcsfo-2", "example", "PENDING", "R1cGcSfo1oWYK4dz+7WvgCtE/QppFo9lKFEqEDzoS4o=", "IILaNACeZkEfb09c0HSdi5lPLLrWf4PAo/KtDcMUxsk=", migration)
		require.NoError(t, tt.newActs(t).SchemaApply(context.Background()))
	})

	t.Run("generating an approval plan when having > 1 pending plan with different migration content", func(t *testing.T) {
		tt := setup(t)
		tt.setInput("lint-review", "ALWAYS")
		tt.setInput("to", "atlas://example")
		tt.cloud.AddPlanWithMigration("pr-0-r1cgcsfo", "example", "PENDING", "R1cGcSfo1oWYK4dz+7WvgCtE/QppFo9lKFEqEDzoS4o=", "IILaNACeZkEfb09c0HSdi5lPLLrWf4PAo/KtDcMUxsk=", `create table "t1" ("id" int null);`)
		tt.cloud.AddPlanWithMigration("pr-0-r1cgcsfo-2", "example", "PENDING", "R1cGcSfo1oWYK4dz+7WvgCtE/QppFo9lKFEqEDzoS4o=", "IILaNACeZkEfb09c0HSdi5lPLLrWf4PAo/KtDcMUxsk=", `create table "t1" ("id" int not null);`)
		require.ErrorContains(t, tt.newActs(t).SchemaApply(context.Background()), "multiple pre-planned migrations were found in the registry for this schema transition")
		require.ErrorContains(t, tt.newActs(t).SchemaApply(context.Background()), "atlas://repo/schema/example/plans/pr-0-r1cgcsfo")
	})

	t.Run("generating an approval plan that have an existing approved plan", func(t *testing.T) {
		tt := setup(t)
		tt.setInput("lint-review", "ALWAYS")
		tt.setInput("to", "atlas://example")
		tt.cloud.AddPlan("pr-0-r1cgcsfo", "example", "APPROVED", "R1cGcSfo1oWYK4dz+7WvgCtE/QppFo9lKFEqEDzoS4o=", "IILaNACeZkEfb09c0HSdi5lPLLrWf4PAo/KtDcMUxsk=")
		require.NoError(t, tt.newActs(t).SchemaApply(context.Background()))
	})

	t.Run("generating an approval plan based on review policy with lint review = 'ALWAYS'", func(t *testing.T) {
		tt := setup(t)
		tt.setInput("lint-review", "ERROR")
		tt.setInput("to", "atlas://example")
		require.ErrorContains(t, tt.newActs(t).SchemaApply(context.Background()), "enabled when review policy is set to WARNING or ERROR")
	})

	t.Run("generating an approval plan with wait-timeout", func(t *testing.T) {
		tt := setup(t)
		tt.setInput("lint-review", "ALWAYS")
		tt.setInput("to", "atlas://example")
		tt.setInput("wait-timeout", "3s")
		tt.setInput("wait-interval", "1s")
		tt.cloud.ApproveAllPlanAfter(t, time.Second*2)
		require.NoError(t, tt.newActs(t).SchemaApply(context.Background()))
		out, err := tt.outputs()
		require.NoError(t, err)
		require.Equal(t, "APPROVED", out["plan-status"])
		require.NotContains(t, summary(t, tt), pending)
	})

	t.Run("approval plan without a link", func(t *testing.T) {
		tt := setup(t)
		tt.cloud.WithoutLinks()
		tt.setInput("lint-review", "ALWAYS")
		tt.setInput("to", "atlas://example")
		tt.setInput("wait-timeout", "1s")
		err := tt.newActs(t).SchemaApply(context.Background())
		require.Error(t, err)
		out, err2 := tt.outputs()
		require.NoError(t, err2)
		plan := out["plan"]
		require.Equal(t, "PENDING", out["plan-status"])
		name := strings.TrimPrefix(plan, "atlas://example/plans/")
		require.EqualError(t, err, fmt.Sprintf(`the schema plan %q was not approved within the specified waiting period. Please review the plan and re-run the action.
You can approve the plan by running: atlas schema plan approve --url %s`, name, plan))
		require.Contains(t, tt.out.String(), fmt.Sprintf("::warning::Schema plan %q is pending approval, approve it with: atlas schema plan approve --url %s", name, plan))
		s := summary(t, tt)
		require.Contains(t, s, "<td>Plan URL</td>\n    <td><code>"+plan+"</code></td>")
		require.Contains(t, s, "Approve the plan by running:\n\n```bash\natlas schema plan approve --url "+plan+"\n```")
		require.NotContains(t, s, "Atlas Cloud")
		require.NotContains(t, s, `href=""`)
	})

	t.Run("generating an approval plan and reaching wait timeout", func(t *testing.T) {
		tt := setup(t)
		tt.setInput("lint-review", "ALWAYS")
		tt.setInput("to", "atlas://example")
		tt.setInput("wait-timeout", "1s")
		require.ErrorContains(
			t,
			tt.newActs(t).SchemaApply(context.Background()),
			`was not approved within the specified waiting period. Please review the plan and re-run the action.
You can approve the plan by visiting: https://a8m.atlasgo.cloud/schemas/1/plans/1`,
		)
	})

	for _, review := range []string{"WARNING", "ERROR"} {
		t.Run("synced database with lint review = '"+review+"'", func(t *testing.T) {
			tt := setup(t)
			tt.setInput("lint-review", review)
			tt.setInput("to", "atlas://example")
			db, err := sql.Open("sqlite3", tt.db)
			require.NoError(t, err)
			_, err = db.Exec("CREATE TABLE t1 (id int NULL)")
			require.NoError(t, err)
			require.NoError(t, db.Close())
			// There is nothing to plan, approve or apply.
			require.NoError(t, tt.newActs(t).SchemaApply(context.Background()))
			require.Contains(t, tt.out.String(), "The current state is synced with the desired state, no changes to be made")
			out, err := tt.outputs()
			require.NoError(t, err)
			require.Empty(t, out)
		})
	}

	t.Run("generating an approval plan based on review policy with lint review = 'ERROR'", func(t *testing.T) {
		tt := setup(t)
		tt.setInput("lint-review", "ERROR")
		tt.setInput("to", "atlas://example")
		db, err := sql.Open("sqlite3", tt.db)
		require.NoError(t, err)
		_, err = db.Exec("CREATE TABLE t2 (id INTEGER PRIMARY KEY)")
		require.NoError(t, err)
		// Override the config to set the review policy to ERROR.
		config, err := url.Parse(tt.configUrl)
		require.NoError(t, err)
		file, err := os.OpenFile(config.Path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
		require.NoError(t, err)
		file.WriteString(`
		lint {
			destructive {
				error = true
			}
		}`)
		require.ErrorContains(t, tt.newActs(t).SchemaApply(context.Background()), "cannot apply a migration plan in a PENDING state")
	})

	for _, tc := range []struct{ to, repo string }{
		{to: "atlas://team/app?tag=x", repo: "atlas://team/app"},
		{to: "atlas://app?tag=x", repo: "atlas://app"},
	} {
		t.Run("repo of "+tc.to, func(t *testing.T) {
			var (
				calls []string
				plan  = &atlasexec.SchemaPlanFile{URL: tc.repo + "/plans/p"}
			)
			m := &mockAtlas{
				schemaPlanList: func(_ context.Context, p *atlasexec.SchemaPlanListParams) ([]atlasexec.SchemaPlanFile, error) {
					calls = append(calls, "list "+p.Repo)
					// No plan is pending before this deployment creates one.
					if len(calls) == 1 {
						return nil, nil
					}
					return []atlasexec.SchemaPlanFile{{URL: plan.URL, Status: "APPROVED"}}, nil
				},
				schemaPlan: func(_ context.Context, p *atlasexec.SchemaPlanParams) (*atlasexec.SchemaPlan, error) {
					calls = append(calls, "plan "+p.Repo)
					return &atlasexec.SchemaPlan{
						File: plan,
						Lint: &atlasexec.SummaryReport{Files: []*atlasexec.FileReport{{Error: "destructive changes detected"}}},
					}, nil
				},
				schemaApplySlice: func(_ context.Context, p *atlasexec.SchemaApplyParams) ([]*atlasexec.SchemaApply, error) {
					calls = append(calls, "apply "+p.PlanURL)
					return nil, nil
				},
			}
			act := &mockAction{
				inputs:  map[string]string{"lint-review": "ERROR", "to": tc.to},
				trigger: &atlasaction.TriggerContext{},
			}
			a, err := atlasaction.New(atlasaction.WithAction(act), atlasaction.WithAtlas(m))
			require.NoError(t, err)
			require.NoError(t, a.SchemaApply(context.Background()))
			require.Equal(t, []string{
				"list " + tc.repo,
				"plan " + tc.repo,
				"plan " + tc.repo,
				"list " + tc.repo,
				"apply " + plan.URL,
			}, calls)
		})
	}
}

type (
	mockAtlasCloud struct {
		schemas             map[string]Schema
		plans               map[string]Plan
		planFromHashes      map[string][]Plan
		planCount           int
		schemaCount         int
		approveAllPlanAfter time.Duration
		noLinks             bool

		mu sync.Mutex
	}
	Schema struct {
		ID  int
		HCL string
	}
	Plan struct {
		ID         int    `json:"id"`
		Name       string `json:"name"`
		SchemaSlug string `json:"schemaSlug"`
		Status     string `json:"status"`
		FromHash   string `json:"fromHash"`
		ToHash     string `json:"toHash"`
		Migration  string `json:"migration"`
		Link       string `json:"link"`
		URL        string `json:"url"`
	}
)

func NewMockAtlasCloud() *mockAtlasCloud {
	return &mockAtlasCloud{
		schemas:        make(map[string]Schema),
		plans:          make(map[string]Plan),
		planFromHashes: make(map[string][]Plan),
	}
}

func (m *mockAtlasCloud) AddSchema(name, schema string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.schemaCount++
	m.schemas[name] = Schema{
		ID:  m.schemaCount,
		HCL: schema,
	}
}

func (m *mockAtlasCloud) AddPlan(name, schemaSlug, status, fromHash, toHash string) {
	m.AddPlanWithMigration(name, schemaSlug, status, fromHash, toHash, "")
}

func (m *mockAtlasCloud) AddPlanWithMigration(name, schemaSlug, status, fromHash, toHash, migration string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.planCount++
	link := fmt.Sprintf("https://a8m.atlasgo.cloud/schemas/%d/plans/%d", m.schemaCount, m.planCount)
	if m.noLinks {
		link = ""
	}
	url := fmt.Sprintf("atlas://repo/schema/%s/plans/%s", schemaSlug, name)
	plan := Plan{
		ID:         m.planCount,
		Name:       name,
		SchemaSlug: schemaSlug,
		Status:     status,
		FromHash:   fromHash,
		ToHash:     toHash,
		Migration:  migration,
		Link:       link,
		URL:        url,
	}
	m.plans[name] = plan
	hash := fmt.Sprintf("%s-%s", fromHash, toHash)
	m.planFromHashes[hash] = append(m.planFromHashes[hash], plan)
}

// WithoutLinks leaves out the links of the plans, as for a
// schema repository that is not in Atlas Cloud.
func (m *mockAtlasCloud) WithoutLinks() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.noLinks = true
}

func (m *mockAtlasCloud) ApproveAllPlanAfter(t *testing.T, after time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.approveAllPlanAfter = after
}

func (m *mockAtlasCloud) Start(t *testing.T, token string) *httptest.Server {
	type (
		SchemaStateInput struct {
			Slug string `json:"slug"`
		}
		DeclarativePlanByHashesInput struct {
			SchemaSlug string `json:"schemaSlug"`
			FromHash   string `json:"fromHash"`
			ToHash     string `json:"toHash"`
		}
		DeclarativePlanByNameInput struct {
			SchemaSlug string `json:"schemaSlug"`
			Name       string `json:"name"`
		}
		CreateDeclarativePlanInput struct {
			Name       string `json:"name"`
			SchemaSlug string `json:"schemaSlug"`
			Status     string `json:"status"`
			FromHash   string `json:"fromHash"`
			ToHash     string `json:"toHash"`
		}
		graphQLQuery struct {
			Query                string          `json:"query"`
			Variables            json.RawMessage `json:"variables"`
			SchemaStateVariables struct {
				SchemaStateInput SchemaStateInput `json:"input"`
			}
			DeclarativePlanByHashesVariables struct {
				DeclarativePlanByHashesInput DeclarativePlanByHashesInput `json:"input"`
			}
			DeclarativePlanByNameVariables struct {
				DeclarativePlanByNameInput DeclarativePlanByNameInput `json:"input"`
			}
			CreateDeclarativePlanVariables struct {
				CreateDeclarativePlanInput CreateDeclarativePlanInput `json:"input"`
			}
		}
	)
	now := time.Now()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.approveAllPlanAfter > 0 && time.Since(now) > m.approveAllPlanAfter {
			for name, plan := range m.plans {
				plan.Status = "APPROVED"
				m.plans[name] = plan
			}
			for hash, plans := range m.planFromHashes {
				for i, p := range plans {
					p.Status = "APPROVED"
					m.planFromHashes[hash][i] = p
				}
			}
		}
		require.Equal(t, "Bearer "+token, r.Header.Get("Authorization"))
		var query graphQLQuery
		require.NoError(t, json.NewDecoder(r.Body).Decode(&query))
		switch {
		case strings.Contains(query.Query, "schemaState"):
			require.NoError(t, json.Unmarshal(query.Variables, &query.SchemaStateVariables))
			schema, ok := m.schemas[query.SchemaStateVariables.SchemaStateInput.Slug]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			fmt.Fprintf(w, `{"data":{"schemaState": {"hcl": %q }}}`, schema.HCL)
		case strings.Contains(query.Query, "CreateDeclarativePlan"):
			require.NoError(t, json.Unmarshal(query.Variables, &query.CreateDeclarativePlanVariables))
			input := query.CreateDeclarativePlanVariables.CreateDeclarativePlanInput
			schema, ok := m.schemas[input.SchemaSlug]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			m.planCount++
			link := fmt.Sprintf("https://a8m.atlasgo.cloud/schemas/%d/plans/%d", schema.ID, m.planCount)
			if m.noLinks {
				link = ""
			}
			url := fmt.Sprintf("atlas://%s/plans/%s", input.SchemaSlug, input.Name)
			plan := Plan{
				ID:         m.planCount,
				Name:       input.Name,
				SchemaSlug: input.SchemaSlug,
				Status:     input.Status,
				FromHash:   input.FromHash,
				ToHash:     input.ToHash,
				Link:       link,
				URL:        url,
			}
			m.plans[input.Name] = plan
			hash := fmt.Sprintf("%s-%s", input.FromHash, input.ToHash)
			m.planFromHashes[hash] = append(m.planFromHashes[hash], plan)
			fmt.Fprintf(w, `{"data":{"CreateDeclarativePlan": {"link": %q, "url": %q}}}`, link, url)
		case strings.Contains(query.Query, "DeclarativePlanByHashes"):
			require.NoError(t, json.Unmarshal(query.Variables, &query.DeclarativePlanByHashesVariables))
			input := query.DeclarativePlanByHashesVariables.DeclarativePlanByHashesInput
			hash := fmt.Sprintf("%s-%s", input.FromHash, input.ToHash)
			plan, ok := m.planFromHashes[hash]
			if !ok {
				fmt.Fprintf(w, `{"data":{"DeclarativePlanByHashes": []}}`)
				return
			}
			fmt.Fprintf(w, `{"data":{"DeclarativePlanByHashes": %s}}`, must(json.Marshal(plan)))
		case strings.Contains(query.Query, "DeclarativePlanByName"):
			require.NoError(t, json.Unmarshal(query.Variables, &query.DeclarativePlanByNameVariables))
			input := query.DeclarativePlanByNameVariables.DeclarativePlanByNameInput
			plan, ok := m.plans[input.Name]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			fmt.Fprintf(w, `{"data":{"DeclarativePlanByName": %s}}`, must(json.Marshal(plan)))
		}
	}))

}

type mockAtlas struct {
	login             func(context.Context, *atlasexec.LoginParams) error
	copilotStream     func(context.Context, *atlasexec.CopilotParams) (atlasexec.Stream[*atlasexec.CopilotMessage], error)
	migrateDiff       func(context.Context, *atlasexec.MigrateDiffParams) (*atlasexec.MigrateDiff, error)
	migrateDown       func(context.Context, *atlasexec.MigrateDownParams) (*atlasexec.MigrateDown, error)
	migrateHash       func(context.Context, *atlasexec.MigrateHashParams) error
	migrateSet        func(context.Context, *atlasexec.MigrateSetParams) error
	migrateRebase     func(context.Context, *atlasexec.MigrateRebaseParams) error
	migrateLs         func(context.Context, *atlasexec.MigrateLsParams) (string, error)
	migrateLintError  func(context.Context, *atlasexec.MigrateLintParams) error
	schemaInspect     func(context.Context, *atlasexec.SchemaInspectParams) (string, error)
	schemaApplySlice  func(context.Context, *atlasexec.SchemaApplyParams) ([]*atlasexec.SchemaApply, error)
	schemaPush        func(context.Context, *atlasexec.SchemaPushParams) (*atlasexec.SchemaPush, error)
	schemaPlan        func(context.Context, *atlasexec.SchemaPlanParams) (*atlasexec.SchemaPlan, error)
	schemaPlanList    func(context.Context, *atlasexec.SchemaPlanListParams) ([]atlasexec.SchemaPlanFile, error)
	schemaPlanLint    func(context.Context, *atlasexec.SchemaPlanLintParams) (*atlasexec.SchemaPlan, error)
	schemaPlanPull    func(context.Context, *atlasexec.SchemaPlanPullParams) (string, error)
	schemaPlanPush    func(context.Context, *atlasexec.SchemaPlanPushParams) (string, error)
	schemaPlanApprove func(context.Context, *atlasexec.SchemaPlanApproveParams) (*atlasexec.SchemaPlanApprove, error)
	whoAmI            func(context.Context, *atlasexec.WhoAmIParams) (*atlasexec.WhoAmI, error)
	cloudRepoCreate   func(ctx context.Context, params *atlasexec.CloudRepoCreateParams) (*atlasexec.CloudRepo, error)
	schemaLint        func(context.Context, *atlasexec.SchemaLintParams) (*atlasexec.SchemaLintReport, error)
	scriptExec        func(context.Context, *atlasexec.ScriptExecParams) (*atlasexec.ScriptExec, error)
	scriptQuery       func(context.Context, *atlasexec.ScriptQueryParams) (*atlasexec.ScriptExec, error)
	scriptLoop        func(context.Context, *atlasexec.ScriptLoopParams) (*atlasexec.ScriptExec, error)
	scriptTest        func(context.Context, *atlasexec.ScriptTestParams) (string, error)
	scriptPush        func(context.Context, *atlasexec.ScriptPushParams) (*atlasexec.ScriptPush, error)
	securityScan      func(context.Context, *atlasexec.SecurityScanParams) (*atlasexec.SecurityScan, error)
	migrateDriftSlice func(context.Context, *atlasexec.MigrateDriftParams) ([]*atlasexec.MigrateDrift, error)
}

var _ atlasaction.AtlasExec = (*mockAtlas)(nil)

func (m *mockAtlas) SetStderr(io.Writer) {}

// Version implements AtlasExec.
func (m *mockAtlas) Version(context.Context) (*atlasexec.Version, error) {
	return &atlasexec.Version{Version: "v0.29.1", SHA: "bb8bf66", Canary: true}, nil
}

// Login implements AtlasExec.
func (m *mockAtlas) Login(ctx context.Context, params *atlasexec.LoginParams) error {
	return m.login(ctx, params)
}

// CopilotStream implements AtlasExec.CopilotStream.
func (m *mockAtlas) CopilotStream(ctx context.Context, p *atlasexec.CopilotParams) (atlasexec.Stream[*atlasexec.CopilotMessage], error) {
	return m.copilotStream(ctx, p)
}

// MigrateDiff implements AtlasExec.
func (m *mockAtlas) MigrateDiff(ctx context.Context, params *atlasexec.MigrateDiffParams) (*atlasexec.MigrateDiff, error) {
	return m.migrateDiff(ctx, params)
}

// MigrateStatus implements AtlasExec.
func (m *mockAtlas) MigrateStatus(context.Context, *atlasexec.MigrateStatusParams) (*atlasexec.MigrateStatus, error) {
	panic("unimplemented")
}

// MigrateHash implements AtlasExec.
func (m *mockAtlas) MigrateHash(ctx context.Context, params *atlasexec.MigrateHashParams) error {
	return m.migrateHash(ctx, params)
}

// MigrateSet implements AtlasExec.
func (m *mockAtlas) MigrateSet(ctx context.Context, params *atlasexec.MigrateSetParams) error {
	return m.migrateSet(ctx, params)
}

// MigrateInspect implements AtlasExec.
func (m *mockAtlas) MigrateRebase(ctx context.Context, params *atlasexec.MigrateRebaseParams) error {
	return m.migrateRebase(ctx, params)
}

// MigrateInspect implements AtlasExec.
func (m *mockAtlas) MigrateLs(ctx context.Context, params *atlasexec.MigrateLsParams) (string, error) {
	return m.migrateLs(ctx, params)
}

// MigrateApplySlice implements AtlasExec.
func (m *mockAtlas) MigrateApplySlice(context.Context, *atlasexec.MigrateApplyParams) ([]*atlasexec.MigrateApply, error) {
	panic("unimplemented")
}

// MigrateLintError implements AtlasExec.
func (m *mockAtlas) MigrateLintError(ctx context.Context, params *atlasexec.MigrateLintParams) error {
	return m.migrateLintError(ctx, params)
}

// MigratePush implements AtlasExec.
func (m *mockAtlas) MigratePush(context.Context, *atlasexec.MigratePushParams) (string, error) {
	panic("unimplemented")
}

// MigrateTest implements AtlasExec.
func (m *mockAtlas) MigrateTest(context.Context, *atlasexec.MigrateTestParams) (string, error) {
	panic("unimplemented")
}

func (m *mockAtlas) SchemaInspect(ctx context.Context, p *atlasexec.SchemaInspectParams) (string, error) {
	return m.schemaInspect(ctx, p)
}

// SchemaStatsInspect implements AtlasExec.
func (m *mockAtlas) SchemaStatsInspect(ctx context.Context, p *atlasexec.SchemaStatsInspectParams) (string, error) {
	panic("unimplemented")
}

// SchemaPush implements AtlasExec.
func (m *mockAtlas) SchemaPush(ctx context.Context, p *atlasexec.SchemaPushParams) (*atlasexec.SchemaPush, error) {
	return m.schemaPush(ctx, p)
}

// SchemaTest implements AtlasExec.
func (m *mockAtlas) SchemaTest(context.Context, *atlasexec.SchemaTestParams) (string, error) {
	panic("unimplemented")
}

// SchemaPlan implements AtlasExec.
func (m *mockAtlas) SchemaPlan(ctx context.Context, p *atlasexec.SchemaPlanParams) (*atlasexec.SchemaPlan, error) {
	return m.schemaPlan(ctx, p)
}

// SchemaPlanList implements AtlasExec.
func (m *mockAtlas) SchemaPlanList(ctx context.Context, p *atlasexec.SchemaPlanListParams) ([]atlasexec.SchemaPlanFile, error) {
	return m.schemaPlanList(ctx, p)
}

// SchemaPlanApprove implements AtlasExec.
func (m *mockAtlas) SchemaPlanApprove(ctx context.Context, p *atlasexec.SchemaPlanApproveParams) (*atlasexec.SchemaPlanApprove, error) {
	return m.schemaPlanApprove(ctx, p)
}

// SchemaPlanLint implements AtlasExec.
func (m *mockAtlas) SchemaPlanLint(ctx context.Context, p *atlasexec.SchemaPlanLintParams) (*atlasexec.SchemaPlan, error) {
	return m.schemaPlanLint(ctx, p)
}

// SchemaPlanPull implements AtlasExec.
func (m *mockAtlas) SchemaPlanPull(ctx context.Context, p *atlasexec.SchemaPlanPullParams) (string, error) {
	return m.schemaPlanPull(ctx, p)
}

// SchemaPlanPush implements AtlasExec.
func (m *mockAtlas) SchemaPlanPush(ctx context.Context, p *atlasexec.SchemaPlanPushParams) (string, error) {
	return m.schemaPlanPush(ctx, p)
}

// SchemaApplySlice implements AtlasExec.
func (m *mockAtlas) SchemaApplySlice(ctx context.Context, p *atlasexec.SchemaApplyParams) ([]*atlasexec.SchemaApply, error) {
	return m.schemaApplySlice(ctx, p)
}

// MigrateDown implements AtlasExec.
func (m *mockAtlas) MigrateDown(ctx context.Context, params *atlasexec.MigrateDownParams) (*atlasexec.MigrateDown, error) {
	return m.migrateDown(ctx, params)
}

// WhoAmI implements AtlasExec.
func (m *mockAtlas) WhoAmI(ctx context.Context, params *atlasexec.WhoAmIParams) (*atlasexec.WhoAmI, error) {
	return m.whoAmI(ctx, params)
}

// CloudRepoCreate implements AtlasExec.
func (m *mockAtlas) CloudRepoCreate(ctx context.Context, params *atlasexec.CloudRepoCreateParams) (*atlasexec.CloudRepo, error) {
	return m.cloudRepoCreate(ctx, params)
}

// ScriptExec implements AtlasExec.
func (m *mockAtlas) ScriptExec(ctx context.Context, params *atlasexec.ScriptExecParams) (*atlasexec.ScriptExec, error) {
	return m.scriptExec(ctx, params)
}

// ScriptQuery implements AtlasExec.
func (m *mockAtlas) ScriptQuery(ctx context.Context, params *atlasexec.ScriptQueryParams) (*atlasexec.ScriptExec, error) {
	return m.scriptQuery(ctx, params)
}

// ScriptLoop implements AtlasExec.
func (m *mockAtlas) ScriptLoop(ctx context.Context, params *atlasexec.ScriptLoopParams) (*atlasexec.ScriptExec, error) {
	return m.scriptLoop(ctx, params)
}

// ScriptTest implements AtlasExec.
func (m *mockAtlas) ScriptTest(ctx context.Context, params *atlasexec.ScriptTestParams) (string, error) {
	return m.scriptTest(ctx, params)
}

// ScriptPush implements AtlasExec.
func (m *mockAtlas) ScriptPush(ctx context.Context, params *atlasexec.ScriptPushParams) (*atlasexec.ScriptPush, error) {
	return m.scriptPush(ctx, params)
}

// SecurityScan implements AtlasExec.
func (m *mockAtlas) SecurityScan(ctx context.Context, params *atlasexec.SecurityScanParams) (*atlasexec.SecurityScan, error) {
	return m.securityScan(ctx, params)
}

// MigrateDriftSlice implements AtlasExec.
func (m *mockAtlas) MigrateDriftSlice(ctx context.Context, params *atlasexec.MigrateDriftParams) ([]*atlasexec.MigrateDrift, error) {
	return m.migrateDriftSlice(ctx, params)
}

func TestMigratePush(t *testing.T) {
	t.Run("config-broken", func(t *testing.T) {
		tt := newT(t, nil)
		tt.setInput("config", "file://testdata/config/broken.hcl")
		tt.setInput("dir", "file://testdata/migrations")
		tt.setInput("dir-name", "test-dir")
		err := tt.newActs(t).MigratePush(context.Background())
		require.ErrorContains(t, err, `"testdata/config/broken.hcl" was not found`)
	})
	t.Run("env-broken", func(t *testing.T) {
		tt := newT(t, nil)
		tt.setInput("config", "file://testdata/config/atlas.hcl")
		tt.setInput("env", "broken-env")
		tt.setInput("dir-name", "test-dir")
		err := tt.newActs(t).MigratePush(context.Background())
		require.ErrorContains(t, err, `env "broken-env" not defined in config file`)
	})
	t.Run("broken dir", func(t *testing.T) {
		tt := newT(t, nil)
		tt.setInput("dir", "file://some_broken_dir")
		tt.setInput("dir-name", "test-dir")
		tt.setInput("dev-url", "sqlite://file?mode=memory")
		err := tt.newActs(t).MigratePush(context.Background())
		require.ErrorContains(t, err, `sql/migrate: stat some_broken_dir: no such file or directory`)
	})
	t.Run("broken latest", func(t *testing.T) {
		if os.Getenv("BE_CRASHER") == "1" {
			// Reset the output to stdout
			tt := newT(t, os.Stdout)
			tt.setInput("dir", "file://testdata/migrations")
			tt.setInput("dir-name", "test-dir")
			tt.setInput("latest", "foo")
			tt.setInput("dev-url", "sqlite://file?mode=memory")
			_ = tt.newActs(t).MigratePush(context.Background())
			return
		}
		var out bytes.Buffer
		// Run the test command with the BE_CRASHER environment variable set to cause a crash.
		// https://stackoverflow.com/a/33404435
		cmd := exec.Command(os.Args[0], "-test.v", "-test.run="+t.Name())
		cmd.Env = append(os.Environ(), "BE_CRASHER=1")
		cmd.Stdout = &out
		err := cmd.Run()
		require.Error(t, err)
		require.Contains(t, out.String(), `::error::the input "latest" got invalid value for boolean`)
	})
}

func TestMigratePushWithCloud(t *testing.T) {
	token := "123456789"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "Bearer "+token, r.Header.Get("Authorization"))
	}))
	t.Cleanup(srv.Close)
	t.Run("dev-url broken", func(t *testing.T) {
		tt := newT(t, nil)
		tt.setupConfigWithLogin(t, srv.URL, token)
		tt.setInput("dir", "file://testdata/migrations")
		tt.setInput("dir-name", "test-dir")
		tt.setInput("dev-url", "broken-driver://")
		err := tt.newActs(t).MigratePush(context.Background())
		require.ErrorContains(t, err, `unknown driver "broken-driver"`)
	})
	t.Run("invalid tag", func(t *testing.T) {
		tt := newT(t, nil)
		tt.setupConfigWithLogin(t, srv.URL, token)
		tt.setInput("dir", "file://testdata/migrations")
		tt.setInput("dir-name", "test-dir")
		tt.setInput("dev-url", "sqlite://file?mode=memory")
		tt.setInput("tag", "invalid-character@")
		err := tt.newActs(t).MigratePush(context.Background())
		require.ErrorContains(t, err, `tag must be lowercase alphanumeric`)
	})
	t.Run("tag", func(t *testing.T) {
		c, err := atlasexec.NewClient("", "./mock-atlas.sh")
		require.NoError(t, err)
		tt := newT(t, nil)
		tt.cli = c
		tt.setupConfigWithLogin(t, srv.URL, token)

		dir := t.TempDir()
		require.NoError(t, c.SetEnv(map[string]string{"TEST_BATCH": dir}))
		require.NoError(t, os.MkdirAll(filepath.Join(dir, "1"), 0755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "1", "args"), []byte(fmt.Sprintf(`migrate push --dev-url sqlite://file?mode=memory --dir file://testdata/migrations --context {"path":"file://testdata/migrations","scmType":"GITHUB"} --config %s test-dir`, tt.configUrl)), 0644))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "1", "stdout"), []byte("LINK1"), 0644))
		require.NoError(t, os.MkdirAll(filepath.Join(dir, "2"), 0755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "2", "args"), []byte(fmt.Sprintf(`migrate push --dev-url sqlite://file?mode=memory --dir file://testdata/migrations --context {"path":"file://testdata/migrations","scmType":"GITHUB"} --config %s test-dir:valid-tag-123`, tt.configUrl)), 0644))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "2", "stdout"), []byte("LINK2"), 0644))

		tt.setInput("dir", "file://testdata/migrations")
		tt.setInput("dir-name", "test-dir")
		tt.setInput("dev-url", "sqlite://file?mode=memory")
		tt.setInput("tag", "valid-tag-123")
		tt.setInput("latest", "true")
		require.NoError(t, tt.newActs(t).MigratePush(context.Background()))

		b, err := os.ReadFile(filepath.Join(dir, "counter"))
		require.NoError(t, err)
		require.Equal(t, "2", string(b))
	})
	t.Run("no latest", func(t *testing.T) {
		c, err := atlasexec.NewClient("", "./mock-atlas.sh")
		require.NoError(t, err)
		tt := newT(t, nil)
		tt.cli = c
		tt.setupConfigWithLogin(t, srv.URL, token)

		dir := t.TempDir()
		require.NoError(t, c.SetEnv(map[string]string{"TEST_BATCH": dir}))
		require.NoError(t, os.MkdirAll(filepath.Join(dir, "1"), 0755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "1", "args"), []byte(fmt.Sprintf(`migrate push --dev-url sqlite://file?mode=memory --dir file://testdata/migrations --context {"path":"file://testdata/migrations","scmType":"GITHUB"} --config %s test-dir:valid-tag-123`, tt.configUrl)), 0644))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "1", "stdout"), []byte("LINK2"), 0644))

		tt.setInput("dir", "file://testdata/migrations")
		tt.setInput("dir-name", "test-dir")
		tt.setInput("dev-url", "sqlite://file?mode=memory")
		tt.setInput("tag", "valid-tag-123")
		tt.setInput("latest", "false")
		require.NoError(t, tt.newActs(t).MigratePush(context.Background()))

		b, err := os.ReadFile(filepath.Join(dir, "counter"))
		require.NoError(t, err)
		require.Equal(t, "1", string(b))
	})
	t.Run("config", func(t *testing.T) {
		tt := newT(t, nil)
		tt.setupConfigWithLogin(t, srv.URL, token)
		tt.setInput("env", "test")
		tt.setInput("dir", "file://testdata/migrations")
		tt.setInput("dev-url", "sqlite://file?mode=memory")
		tt.setInput("dir-name", "test-dir")
		err := tt.newActs(t).MigratePush(context.Background())
		require.NoError(t, err)
	})
	t.Run("dir-name invalid characters", func(t *testing.T) {
		tt := newT(t, nil)
		tt.setupConfigWithLogin(t, srv.URL, token)
		tt.setInput("dir", "file://testdata/migrations")
		tt.setInput("dir-name", "test-#dir")
		tt.setInput("dev-url", "sqlite://file?mode=memory")
		err := tt.newActs(t).MigratePush(context.Background())
		require.ErrorContains(t, err, "slug must be lowercase alphanumeric")
	})
}

func TestMigrateTest(t *testing.T) {
	t.Run("all inputs", func(t *testing.T) {
		c, err := atlasexec.NewClient("", "./mock-atlas.sh")
		require.NoError(t, err)
		require.NoError(t, c.SetEnv(map[string]string{
			"TEST_ARGS":   "migrate test --env test --config file://testdata/config/atlas.hcl --dir file://testdata/migrations --dev-url sqlite://file?mode=memory --run example --var var1=value1 --var var2=value2",
			"TEST_STDOUT": `No errors found`,
		}))
		tt := newT(t, nil)
		tt.cli = c
		tt.setInput("dir", "file://testdata/migrations")
		tt.setInput("dev-url", "sqlite://file?mode=memory")
		tt.setInput("run", "example")
		tt.setInput("config", "file://testdata/config/atlas.hcl")
		tt.setInput("env", "test")
		tt.setInput("vars", `{"var1": "value1", "var2": "value2"}`)
		require.NoError(t, tt.newActs(t).MigrateTest(context.Background()))
	})
}

type mockCmdExecutor struct {
	ran []struct {
		name string
		args []string
	}
	onCommand func(ctx context.Context, name string, args ...string) *exec.Cmd
}

// ExecCmd is the mocked function compatible with your CmdExecutor.
func (m *mockCmdExecutor) ExecCmd(ctx context.Context, name string, args ...string) *exec.Cmd {
	m.ran = append(m.ran, struct {
		name string
		args []string
	}{name: name, args: args})
	return m.onCommand(ctx, name, args...)
}

// TestOutOfOrderMigrationsWorkflow tests using atlas actions to solve out-of-order
// migrations as described in https://atlasgo.io/faq/out-of-order-migrations.
//
// (1) merge main into develop and resolve conflicts (manually by dev, shell action)
// (2) apply --non-linear
// (3) run migrate/autorebase action with force-rebase (rebase without requiring merge conflict)
// (4) run migrate/set action with step 3's output
func TestOutOfOrderMigrationsWorkflow(t *testing.T) {
	if _, err := exec.LookPath("atlas"); err != nil {
		t.Skip("atlas CLI not in PATH, skipping integration test")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not in PATH, skipping integration test")
	}

	ctx := context.Background()
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "remote"), 0755))

	remotePath := filepath.Join(root, "remote")
	runCmd(t, root, "git", "init", "--bare", "remote")

	// Main and develop must diverge so "git merge origin/main" can conflict. So: main has 001 then 003;
	// develop has 001 then 002,004 (no 003). Same 001 content on both.
	initialSQL := "create table t1 ( c int );\n"
	mainRepo := filepath.Join(root, "main-repo")
	runCmd(t, root, "git", "clone", remotePath, "main-repo")
	runCmd(t, mainRepo, "git", "config", "user.email", "test@example.com")
	runCmd(t, mainRepo, "git", "config", "user.name", "Test User")
	migrationsMain := filepath.Join(mainRepo, "migrations")
	require.NoError(t, os.MkdirAll(migrationsMain, 0755))
	writeFile(t, filepath.Join(migrationsMain, "001_initial.sql"), initialSQL)
	runCmd(t, mainRepo, "atlas", "migrate", "hash", "--dir", "file://migrations")
	runCmd(t, mainRepo, "git", "add", "migrations")
	runCmd(t, mainRepo, "git", "commit", "-m", "main: 001")
	runCmd(t, mainRepo, "git", "push", "origin", "HEAD:main")

	// Develop: 001, 002, 004 (branch from main when it only had 001)
	devRepo := filepath.Join(root, "dev-repo")
	runCmd(t, root, "git", "clone", remotePath, "dev-repo")
	runCmd(t, devRepo, "git", "config", "user.email", "test@example.com")
	runCmd(t, devRepo, "git", "config", "user.name", "Test User")
	// Always branch from origin/main to avoid relying on remote default branch.
	runCmd(t, devRepo, "git", "checkout", "-b", "develop", "origin/main")
	migrationsDev := filepath.Join(devRepo, "migrations")
	require.NoError(t, os.MkdirAll(migrationsDev, 0755))
	writeFile(t, filepath.Join(migrationsDev, "002_add_posts.sql"), "create table posts ( id integer primary key );\n")
	writeFile(t, filepath.Join(migrationsDev, "004_add_index.sql"), "create index idx_t1_c on t1(c);\n")
	runCmd(t, devRepo, "atlas", "migrate", "hash", "--dir", "file://migrations")
	runCmd(t, devRepo, "git", "add", "migrations")
	runCmd(t, devRepo, "git", "commit", "-m", "develop: 002, 004")
	runCmd(t, devRepo, "git", "push", "-u", "origin", "develop")

	// Add hotfix 003 on main so main = 001 -> 003, develop = 001 -> 002,004 (diverged)
	writeFile(t, filepath.Join(mainRepo, "migrations", "003_hotfix_add_email.sql"), "alter table t1 add column email text;\n")
	runCmd(t, mainRepo, "atlas", "migrate", "hash", "--dir", "file://migrations")
	runCmd(t, mainRepo, "git", "add", "migrations")
	runCmd(t, mainRepo, "git", "commit", "-m", "main: 003 hotfix")
	runCmd(t, mainRepo, "git", "push", "origin", "HEAD:main")

	// Dev DB: 001, 002, 004 applied (develop state without hotfix)
	devDB := filepath.Join(root, "dev.db")
	runCmd(t, devRepo, "atlas", "migrate", "apply", "--url", "sqlite://"+devDB, "--dir", "file://migrations")

	cli, err := atlasexec.NewClient("", "atlas")
	require.NoError(t, err)
	workDir := devRepo
	origWd, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir(workDir))
	defer func() { _ = os.Chdir(origWd) }()
	cmdExec := func(ctx context.Context, name string, args ...string) *exec.Cmd {
		cmd := exec.CommandContext(ctx, name, args...)
		cmd.Dir = workDir
		return cmd
	}
	act := &mockAction{
		inputs: map[string]string{
			"dir":          "file://migrations",
			"url":          "sqlite://" + devDB,
			"exec-order":   "non-linear",
			"base-branch":  "main",
			"remote":       "origin",
			"force-rebase": "true",
		},
		trigger: &atlasaction.TriggerContext{
			Branch:        "develop",
			DefaultBranch: "main",
		},
		logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	actions, err := atlasaction.New(
		atlasaction.WithAction(act),
		atlasaction.WithAtlas(cli),
		atlasaction.WithCmdExecutor(cmdExec),
		atlasaction.WithVersion("v1.0.0"),
	)
	require.NoError(t, err)

	// Step 1: Merge main into develop and resolve conflicts (developer step).
	// Bring hotfix from main and re-hash (no merge commit so step 3's merge will conflict in atlas.sum).
	runCmd(t, workDir, "git", "fetch", "origin", "main")
	runCmd(t, workDir, "git", "checkout", "origin/main", "--", "migrations/003_hotfix_add_email.sql")
	runCmd(t, workDir, "atlas", "migrate", "hash", "--dir", "file://migrations")
	runCmd(t, workDir, "git", "add", "migrations")
	runCmd(t, workDir, "git", "commit", "-m", "merge main: bring in hotfix, resolve atlas.sum")
	runCmd(t, workDir, "git", "push", "origin", "develop")

	// Step 2: Apply --non-linear to apply the missing hotfix (003) to dev DB.
	require.NoError(t, actions.MigrateApply(ctx))

	// Step 3: Run migrate/autorebase with base-sha (commit at origin/main) to verify SHA path with local remote.
	mainSHA := runCmdOut(t, workDir, "git", "rev-parse", "origin/main")
	act.inputs["base-sha"] = strings.TrimSpace(mainSHA)
	delete(act.inputs, "base-branch")
	require.NoError(t, actions.MigrateAutoRebase(ctx))
	require.Equal(t, "true", act.output["rebased"], "autorebase must have rebased")
	latestVer := act.output["latest_version"]
	require.NotEmpty(t, latestVer, "autorebase must set latest_version output")

	// Step 4: Run migrate/set action with the version from step 3.
	act.inputs["version"] = latestVer
	require.NoError(t, actions.MigrateSet(ctx))

	// Verify: migration dir has 001, 003, and rebased 002->005, 004->006 (or similar timestamps).
	entries, err := os.ReadDir(filepath.Join(workDir, "migrations"))
	require.NoError(t, err)
	require.Len(t, entries, 5) // 4 migrations + atlas.sum
	expected := []string{"initial", "hotfix_add_email", "add_posts", "add_index", "atlas.sum"}
	found := make(map[string]bool)
	for _, e := range entries {
		for _, desc := range expected {
			if strings.Contains(e.Name(), desc) {
				found[desc] = true
				break
			}
		}
	}
	for _, desc := range expected {
		require.True(t, found[desc], "migration dir should contain a file matching %q", desc)
	}

	// Verify DB: all migrations applied and current is the latest (timestamp or full name)
	status, err := cli.MigrateStatus(ctx, &atlasexec.MigrateStatusParams{
		URL:    "sqlite://" + devDB,
		DirURL: "file://" + filepath.Join(workDir, "migrations"),
	})
	require.NoError(t, err)
	require.NotEmpty(t, status.Applied, "migrations should be applied")
	require.True(t, status.Current == latestVer || strings.HasPrefix(status.Current, latestVer) || strings.HasPrefix(latestVer, status.Current),
		"current version %q should match latest %q", status.Current, latestVer)
}

func runCmd(t *testing.T, dir, name string, args ...string) {
	t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("run %s %v in %s: %v\n%s", name, args, dir, err, out)
	}
}

// runCmdOut runs the command and returns stdout; fails the test on error.
func runCmdOut(t *testing.T, dir, name string, args ...string) string {
	t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("run %s %v in %s: %v\n%s", name, args, dir, err, out)
	}
	return string(out)
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	require.NoError(t, os.WriteFile(path, []byte(content), 0644))
}

func marshalHashFile(t *testing.T, hf migrate.HashFile) string {
	t.Helper()
	b, err := hf.MarshalText()
	require.NoError(t, err)
	return strings.TrimSuffix(string(b), "\n")
}

func TestMigrateAutoRebase(t *testing.T) {
	t.Run("no conflict", func(t *testing.T) {
		c, err := atlasexec.NewClient("", "atlas")
		require.NoError(t, err)
		out := &bytes.Buffer{}
		mockExec := &mockCmdExecutor{
			onCommand: func(ctx context.Context, name string, args ...string) *exec.Cmd {
				// Simulate result when running: git show
				if len(args) > 1 && args[0] == "show" {
					res := `h1:I/42uUoInXTRcwooAuTKQpGPF4jfNmEqDD1L66btb+E=
                    		20250309093454_init_1.sql h1:h6tXkQgcuEtcMlIT3Q2ei1WKXqaqb2PK7F87YFUcSR4=
                    		20250309093833_second.sql h1:gDi08EnaiS7cPo+IbS72CkQFg/2vanxGLMjfNN9XHEE=`
					// print the result to the stdout
					return exec.CommandContext(ctx, "echo", res)
				}
				// Dummy command to avoid errors
				return exec.CommandContext(ctx, "echo")
			},
		}
		act := &mockAction{
			inputs: map[string]string{
				"dir": "file://testdata/migrations",
			},
			trigger: &atlasaction.TriggerContext{
				Branch:        "my-branch",
				DefaultBranch: "main",
			},
			logger: slog.New(slog.NewTextHandler(out, nil)),
		}
		acts, err := atlasaction.New(
			atlasaction.WithAction(act),
			atlasaction.WithAtlas(c),
			atlasaction.WithCmdExecutor(mockExec.ExecCmd),
		)
		require.NoError(t, err)

		require.NoError(t, acts.MigrateAutoRebase(context.Background()))
		require.Contains(t, out.String(), "No new migration files to rebase")
		// Check that the correct git commands were executed
		require.Len(t, mockExec.ran, 5)
		require.Equal(t, []string{"--version"}, mockExec.ran[0].args)
		require.Equal(t, []string{"fetch", "origin", "main"}, mockExec.ran[1].args)
		require.Equal(t, []string{"checkout", "my-branch"}, mockExec.ran[2].args)
		require.Equal(t, []string{"show", "origin/main:testdata/migrations/atlas.sum"}, mockExec.ran[3].args)
		require.Equal(t, []string{"show", "origin/my-branch:testdata/migrations/atlas.sum"}, mockExec.ran[4].args)
	})
	t.Run("conflict in atlas.sum", func(t *testing.T) {
		var rebasedFiles []string
		baseHash := marshalHashFile(t, migrate.HashFile{
			{N: "20250309093454_init_1.sql", H: "h6tXkQgcuEtcMlIT3Q2ei1WKXqaqb2PK7F87YFUcSR4="},
			{N: "20250309093833_second.sql", H: "gDi08EnaiS7cPo+IbS72CkQFg/2vanxGLMjfNN9XHEE="},
		})
		currentHash := marshalHashFile(t, migrate.HashFile{
			{N: "20250309093454_init_1.sql", H: "h6tXkQgcuEtcMlIT3Q2ei1WKXqaqb2PK7F87YFUcSR4="},
			{N: "20250309093520_zeta.sql", H: "VfJwA9b9hN3v0A8U2C1iL7vd6z0Vx6J7S7zW2l3fQ0M="},
			{N: "20250309093464_rebase.sql", H: "H7yD0qrDOB7HQvUUkyrX2N4qspo6/Mro+Od+l8XCX+c="},
			{N: "20250309093500_alpha.sql", H: "0rmxpt3ogS3yKQ/KL9DL49myIIZeF1P0uohsEiL41GU="},
		})
		cli := &mockAtlas{
			migrateHash: func(ctx context.Context, p *atlasexec.MigrateHashParams) error {
				return nil
			},
			migrateRebase: func(ctx context.Context, params *atlasexec.MigrateRebaseParams) error {
				rebasedFiles = params.Files
				return nil
			},
			migrateLs: func(ctx context.Context, mlp *atlasexec.MigrateLsParams) (string, error) {
				return "20250309093464", nil
			},
		}
		out := &bytes.Buffer{}
		mockExec := &mockCmdExecutor{
			onCommand: func(ctx context.Context, name string, args ...string) *exec.Cmd {
				// Dummy command to avoid errors
				cmd := exec.CommandContext(ctx, "echo")
				switch {
				// Simulate a conflict when running `git merge --no-ff origin/rebase-branch`
				case len(args) > 2 && args[0] == "merge" && args[2] == "origin/rebase-branch":
					cmd.Err = &exec.ExitError{Stderr: []byte("conflict")}
				// Simulate result when running: git show
				case len(args) > 1 && args[0] == "show":
					var res string
					switch args[1] {
					case "origin/rebase-branch:testdata/need_rebase/atlas.sum":
						res = baseHash
					case "origin/my-branch:testdata/need_rebase/atlas.sum":
						res = currentHash
					}
					// print the result to the stdout
					cmd = exec.CommandContext(ctx, "echo", res)
				// Simulate result when running: git diff --name-only
				case len(args) > 1 && args[0] == "diff" && args[1] == "--name-only":
					cmd = exec.CommandContext(ctx, "echo", "testdata/need_rebase/atlas.sum")
				}
				return cmd
			},
		}
		act := &mockAction{
			inputs: map[string]string{
				"dir":         "file://testdata/need_rebase",
				"base-branch": "rebase-branch",
			},
			trigger: &atlasaction.TriggerContext{
				Branch: "my-branch",
			},
			logger: slog.New(slog.NewTextHandler(out, nil)),
		}
		acts, err := atlasaction.New(
			atlasaction.WithAction(act),
			atlasaction.WithAtlas(cli),
			atlasaction.WithCmdExecutor(mockExec.ExecCmd),
		)
		require.NoError(t, err)

		require.NoError(t, acts.MigrateAutoRebase(context.Background()))
		require.Contains(t, out.String(), "Migrations rebased successfully")
		require.Equal(t, []string{
			"20250309093464_rebase.sql",
			"20250309093500_alpha.sql",
			"20250309093520_zeta.sql",
		}, rebasedFiles)
		// Check that the correct git commands were executed
		require.Len(t, mockExec.ran, 10)
		require.Equal(t, []string{"--version"}, mockExec.ran[0].args)
		require.Equal(t, []string{"fetch", "origin", "rebase-branch"}, mockExec.ran[1].args)
		require.Equal(t, []string{"checkout", "my-branch"}, mockExec.ran[2].args)
		require.Equal(t, []string{"show", "origin/rebase-branch:testdata/need_rebase/atlas.sum"}, mockExec.ran[3].args)
		require.Equal(t, []string{"show", "origin/my-branch:testdata/need_rebase/atlas.sum"}, mockExec.ran[4].args)
		require.Equal(t, []string{"merge", "--no-ff", "origin/rebase-branch"}, mockExec.ran[5].args)
		require.Equal(t, []string{"diff", "--name-only", "--diff-filter=U"}, mockExec.ran[6].args)
		require.Equal(t, []string{"add", "testdata/need_rebase"}, mockExec.ran[7].args)
		require.Equal(t, []string{"commit", "--message", "testdata/need_rebase: rebase migration files"}, mockExec.ran[8].args)
		require.Equal(t, []string{"push", "origin", "my-branch"}, mockExec.ran[9].args)
	})
	t.Run("conflict, but not only in atlas.sum", func(t *testing.T) {
		baseHash := marshalHashFile(t, migrate.HashFile{
			{N: "20250309093454_init_1.sql", H: "h6tXkQgcuEtcMlIT3Q2ei1WKXqaqb2PK7F87YFUcSR4="},
			{N: "20250309093833_second.sql", H: "gDi08EnaiS7cPo+IbS72CkQFg/2vanxGLMjfNN9XHEE="},
		})
		currentHash := marshalHashFile(t, migrate.HashFile{
			{N: "20250309093454_init_1.sql", H: "h6tXkQgcuEtcMlIT3Q2ei1WKXqaqb2PK7F87YFUcSR4="},
			{N: "20250309093520_zeta.sql", H: "VfJwA9b9hN3v0A8U2C1iL7vd6z0Vx6J7S7zW2l3fQ0M="},
			{N: "20250309093464_rebase.sql", H: "H7yD0qrDOB7HQvUUkyrX2N4qspo6/Mro+Od+l8XCX+c="},
			{N: "20250309093500_alpha.sql", H: "0rmxpt3ogS3yKQ/KL9DL49myIIZeF1P0uohsEiL41GU="},
		})
		mockExec := &mockCmdExecutor{
			onCommand: func(ctx context.Context, name string, args ...string) *exec.Cmd {
				// Dummy command to avoid errors
				cmd := exec.CommandContext(ctx, "echo")
				switch {
				// Simulate a conflict when running `git merge --no-ff origin/rebase-branch`
				case len(args) > 2 && args[0] == "merge" && args[2] == "origin/rebase-branch":
					cmd.Err = &exec.ExitError{Stderr: []byte("conflict")}
				// Simulate result when running: git show
				case len(args) > 1 && args[0] == "show":
					var res string
					switch args[1] {
					case "origin/rebase-branch:testdata/need_rebase/atlas.sum":
						res = baseHash
					case "origin/my-branch:testdata/need_rebase/atlas.sum":
						res = currentHash
					}
					// print the result to the stdout
					cmd = exec.CommandContext(ctx, "echo", res)
				// Simulate result when running: git diff --name-only
				case len(args) > 1 && args[0] == "diff" && args[1] == "--name-only":
					cmd = exec.CommandContext(ctx, "echo", "testdata/need_rebase/atlas.sum\n not_atlas.sum")
				}
				return cmd
			},
		}
		act := &mockAction{
			inputs: map[string]string{
				"dir":         "file://testdata/need_rebase",
				"base-branch": "rebase-branch",
			},
			trigger: &atlasaction.TriggerContext{
				Branch: "my-branch",
			},
			logger: slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)),
		}
		acts, err := atlasaction.New(
			atlasaction.WithAction(act),
			atlasaction.WithCmdExecutor(mockExec.ExecCmd),
		)
		require.NoError(t, err)

		err = acts.MigrateAutoRebase(context.Background())
		require.EqualError(t, err, "conflict found in files other than testdata/need_rebase/atlas.sum")
		// Check that the correct git commands were executed
		require.Len(t, mockExec.ran, 7)
		require.Equal(t, []string{"--version"}, mockExec.ran[0].args)
		require.Equal(t, []string{"fetch", "origin", "rebase-branch"}, mockExec.ran[1].args)
		require.Equal(t, []string{"checkout", "my-branch"}, mockExec.ran[2].args)
		require.Equal(t, []string{"show", "origin/rebase-branch:testdata/need_rebase/atlas.sum"}, mockExec.ran[3].args)
		require.Equal(t, []string{"show", "origin/my-branch:testdata/need_rebase/atlas.sum"}, mockExec.ran[4].args)
		require.Equal(t, []string{"merge", "--no-ff", "origin/rebase-branch"}, mockExec.ran[5].args)
		require.Equal(t, []string{"diff", "--name-only", "--diff-filter=U"}, mockExec.ran[6].args)
	})
	t.Run("invalid base-sha", func(t *testing.T) {
		act := &mockAction{
			inputs: map[string]string{
				"dir":      "file://testdata/need_rebase",
				"base-sha": "not-a-sha",
			},
			trigger: &atlasaction.TriggerContext{
				Branch: "my-branch",
			},
			logger: slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)),
		}
		acts, err := atlasaction.New(
			atlasaction.WithAction(act),
			atlasaction.WithCmdExecutor(exec.CommandContext),
		)
		require.NoError(t, err)
		err = acts.MigrateAutoRebase(context.Background())
		require.Error(t, err)
		require.Contains(t, err.Error(), "base-sha")
		require.Contains(t, err.Error(), "not a valid git SHA")
	})
	t.Run("conflict in atlas.sum with base-sha", func(t *testing.T) {
		const baseSHA = "abc1234567890123456789012345678901234567"
		var rebasedFiles []string
		baseHash := marshalHashFile(t, migrate.HashFile{
			{N: "20250309093454_init_1.sql", H: "h6tXkQgcuEtcMlIT3Q2ei1WKXqaqb2PK7F87YFUcSR4="},
			{N: "20250309093833_second.sql", H: "gDi08EnaiS7cPo+IbS72CkQFg/2vanxGLMjfNN9XHEE="},
		})
		currentHash := marshalHashFile(t, migrate.HashFile{
			{N: "20250309093454_init_1.sql", H: "h6tXkQgcuEtcMlIT3Q2ei1WKXqaqb2PK7F87YFUcSR4="},
			{N: "20250309093520_zeta.sql", H: "VfJwA9b9hN3v0A8U2C1iL7vd6z0Vx6J7S7zW2l3fQ0M="},
			{N: "20250309093464_rebase.sql", H: "H7yD0qrDOB7HQvUUkyrX2N4qspo6/Mro+Od+l8XCX+c="},
			{N: "20250309093500_alpha.sql", H: "0rmxpt3ogS3yKQ/KL9DL49myIIZeF1P0uohsEiL41GU="},
		})
		cli := &mockAtlas{
			migrateHash: func(ctx context.Context, p *atlasexec.MigrateHashParams) error {
				return nil
			},
			migrateRebase: func(ctx context.Context, params *atlasexec.MigrateRebaseParams) error {
				rebasedFiles = params.Files
				return nil
			},
			migrateLs: func(ctx context.Context, mlp *atlasexec.MigrateLsParams) (string, error) {
				return "20250309093464", nil
			},
		}
		out := &bytes.Buffer{}
		mockExec := &mockCmdExecutor{
			onCommand: func(ctx context.Context, name string, args ...string) *exec.Cmd {
				cmd := exec.CommandContext(ctx, "echo")
				switch {
				case len(args) > 2 && args[0] == "merge" && args[2] == baseSHA:
					cmd.Err = &exec.ExitError{Stderr: []byte("conflict")}
				case len(args) > 1 && args[0] == "show":
					var res string
					switch args[1] {
					case baseSHA + ":testdata/need_rebase/atlas.sum":
						res = baseHash
					case "origin/my-branch:testdata/need_rebase/atlas.sum":
						res = currentHash
					}
					cmd = exec.CommandContext(ctx, "echo", res)
				case len(args) > 1 && args[0] == "diff" && args[1] == "--name-only":
					cmd = exec.CommandContext(ctx, "echo", "testdata/need_rebase/atlas.sum")
				}
				return cmd
			},
		}
		act := &mockAction{
			inputs: map[string]string{
				"dir":      "file://testdata/need_rebase",
				"base-sha": baseSHA,
			},
			trigger: &atlasaction.TriggerContext{
				Branch: "my-branch",
			},
			logger: slog.New(slog.NewTextHandler(out, nil)),
		}
		acts, err := atlasaction.New(
			atlasaction.WithAction(act),
			atlasaction.WithAtlas(cli),
			atlasaction.WithCmdExecutor(mockExec.ExecCmd),
		)
		require.NoError(t, err)

		require.NoError(t, acts.MigrateAutoRebase(context.Background()))
		require.Contains(t, out.String(), "Migrations rebased successfully")
		require.Equal(t, []string{
			"20250309093464_rebase.sql",
			"20250309093500_alpha.sql",
			"20250309093520_zeta.sql",
		}, rebasedFiles)
		require.Len(t, mockExec.ran, 10)
		require.Equal(t, []string{"--version"}, mockExec.ran[0].args)
		require.Equal(t, []string{"fetch", "origin", baseSHA}, mockExec.ran[1].args)
		require.Equal(t, []string{"checkout", "my-branch"}, mockExec.ran[2].args)
		require.Equal(t, []string{"show", baseSHA + ":testdata/need_rebase/atlas.sum"}, mockExec.ran[3].args)
		require.Equal(t, []string{"show", "origin/my-branch:testdata/need_rebase/atlas.sum"}, mockExec.ran[4].args)
		require.Equal(t, []string{"merge", "--no-ff", baseSHA}, mockExec.ran[5].args)
		require.Equal(t, []string{"diff", "--name-only", "--diff-filter=U"}, mockExec.ran[6].args)
		require.Equal(t, []string{"add", "testdata/need_rebase"}, mockExec.ran[7].args)
		require.Equal(t, []string{"commit", "--message", "testdata/need_rebase: rebase migration files"}, mockExec.ran[8].args)
		require.Equal(t, []string{"push", "origin", "my-branch"}, mockExec.ran[9].args)
	})
}

func TestMigrateDiff(t *testing.T) {
	t.Run("no diff", func(t *testing.T) {
		c, err := atlasexec.NewClient("", "atlas")
		require.NoError(t, err)
		out := &bytes.Buffer{}
		act := &mockAction{
			inputs: map[string]string{
				"to":      "file://testdata/migrations",
				"dir":     "file://testdata/migrations",
				"dev-url": "sqlite://file?mode=memory",
			},
			trigger: &atlasaction.TriggerContext{
				Branch: "my-branch",
			},
			logger: slog.New(slog.NewTextHandler(out, nil)),
		}
		acts, err := atlasaction.New(
			atlasaction.WithAction(act),
			atlasaction.WithAtlas(c),
		)
		require.NoError(t, err)

		require.NoError(t, acts.MigrateDiff(context.Background()))
		require.Contains(t, out.String(), "The migration directory is synced with the desired state")
	})
	t.Run("there is diff", func(t *testing.T) {
		cli := &mockAtlas{
			migrateDiff: func(ctx context.Context, p *atlasexec.MigrateDiffParams) (*atlasexec.MigrateDiff, error) {
				return &atlasexec.MigrateDiff{
					Files: []atlasexec.File{
						{Content: "create table t1 ( c int );", Name: "t1.sql"},
					},
					Dir: "file://testdata/migrations",
				}, nil
			},
			migrateHash: func(ctx context.Context, p *atlasexec.MigrateHashParams) error {
				return nil
			},
		}
		var (
			out = &bytes.Buffer{}
			td  = t.TempDir()
		)
		mockExec := &mockCmdExecutor{
			onCommand: func(ctx context.Context, name string, args ...string) *exec.Cmd {
				// Dummy command to avoid errors
				return exec.CommandContext(ctx, "echo")
			},
		}
		act := &mockAction{
			inputs: map[string]string{
				"to":      fmt.Sprintf("file://%s/schema.sql", td),
				"dir":     "file://testdata/migrations",
				"dev-url": "sqlite://file?mode=memory",
			},
			trigger: &atlasaction.TriggerContext{
				Branch:        "my-branch",
				DefaultBranch: "main",
			},
			logger: slog.New(slog.NewTextHandler(out, nil)),
		}
		acts, err := atlasaction.New(
			atlasaction.WithAction(act),
			atlasaction.WithAtlas(cli),
			atlasaction.WithCmdExecutor(mockExec.ExecCmd),
		)
		require.NoError(t, err)

		require.NoError(t, acts.MigrateDiff(context.Background()))
		require.Contains(t, out.String(), "Run migrate/diff completed successfully")
		// Check that the correct commands were executed
		require.Len(t, mockExec.ran, 6)
		require.Equal(t, []string{"--version"}, mockExec.ran[0].args)
		require.Equal(t, []string{"fetch", "origin", "my-branch"}, mockExec.ran[1].args)
		require.Equal(t, []string{"checkout", "my-branch"}, mockExec.ran[2].args)
		require.Equal(t, []string{"add", "testdata/migrations"}, mockExec.ran[3].args)
		require.Equal(t, []string{"commit", "--message", "testdata/migrations: add new migration file"}, mockExec.ran[4].args)
		require.Equal(t, []string{"push", "origin", "my-branch"}, mockExec.ran[5].args)
		// Ensure migration file was created
		require.FileExists(t, filepath.Join("testdata/migrations", "t1.sql"))
		t.Cleanup(func() {
			_ = os.Remove(filepath.Join("testdata/migrations", "t1.sql"))
		})
	})
}

func TestMigrateDrift(t *testing.T) {
	newAct := func(out io.Writer) *mockAction {
		return &mockAction{
			inputs: map[string]string{
				"config":           "file://atlas.hcl",
				"env":              "prod",
				"vars":             `{"tenant":"t1"}`,
				"url":              "postgres://localhost:5432/app",
				"dir":              "atlas://app",
				"dev-url":          "docker://postgres/17/dev",
				"revisions-schema": "atlas",
				"exclude":          "audit_log\nmonitoring_*",
			},
			logger: slog.New(slog.NewTextHandler(out, nil)),
		}
	}
	want := &atlasexec.MigrateDriftParams{
		ConfigURL:       "file://atlas.hcl",
		Env:             "prod",
		Vars:            atlasexec.Vars2{"tenant": "t1"},
		URL:             "postgres://localhost:5432/app",
		DirURL:          "atlas://app",
		DevURL:          "docker://postgres/17/dev",
		RevisionsSchema: "atlas",
		Exclude:         []string{"audit_log", "monitoring_*"},
	}
	run := func(t *testing.T, act *mockAction, reports []*atlasexec.MigrateDrift, err error) error {
		t.Helper()
		a, aerr := atlasaction.New(atlasaction.WithAction(act), atlasaction.WithAtlas(&mockAtlas{
			migrateDriftSlice: func(_ context.Context, p *atlasexec.MigrateDriftParams) ([]*atlasexec.MigrateDrift, error) {
				require.Equal(t, want, p)
				return reports, err
			},
		}))
		require.NoError(t, aerr)
		return a.MigrateDrift(context.Background())
	}
	drifted := &atlasexec.MigrateDrift{
		URL:         "postgres://localhost:5432/app",
		Dir:         "atlas://app",
		Mode:        "registry",
		Version:     "20260423120000",
		Drifted:     true,
		Fingerprint: "KCdKkeAdYP6336FeduFd3KVw8Z5YBHF2DObTpGGzAsc=",
		Summary:     &atlasexec.MigrateDriftSummary{Total: 2, Extra: 1, Modified: 1, Types: map[string]int{"table": 2}},
		Changes: []atlasexec.MigrateDriftChange{
			{Type: "table", Kind: "extra", Object: `table "audit"`, Cmds: []string{`CREATE TABLE "audit" ("id" integer NOT NULL)`}},
			{Type: "table", Kind: "modified", Object: `table "users"`, Cmds: []string{`ALTER TABLE "users" ADD COLUMN "nickname" text NULL`}},
		},
	}
	t.Run("no drift", func(t *testing.T) {
		act := newAct(io.Discard)
		err := run(t, act, []*atlasexec.MigrateDrift{{URL: "postgres://localhost:5432/app", Dir: "atlas://app", Mode: "registry", Version: "20260423120000"}}, nil)
		require.NoError(t, err)
		require.Equal(t, "false", act.output["drifted"])
		require.JSONEq(t, `[{"URL":"postgres://localhost:5432/app","Dir":"atlas://app","Mode":"registry","Version":"20260423120000"}]`, act.output["report"])
		require.Equal(t, 1, act.summary)
	})
	t.Run("drift", func(t *testing.T) {
		var out bytes.Buffer
		act := newAct(&out)
		err := run(t, act, []*atlasexec.MigrateDrift{drifted}, nil)
		require.EqualError(t, err, "`atlas migrate drift` detected drift in 1 database(s): postgres://localhost:5432/app")
		require.Equal(t, "true", act.output["drifted"])
		require.Equal(t, 1, act.summary, "the summary is written before the step fails")
		require.Contains(t, out.String(), "postgres://localhost:5432/app drifted from the expected state at version 20260423120000 with 2 change(s): 1 extra, 1 modified")
	})
	t.Run("multiple targets", func(t *testing.T) {
		act := newAct(io.Discard)
		err := run(t, act, []*atlasexec.MigrateDrift{
			{URL: "postgres://localhost:5433/app", Dir: "atlas://app", Mode: "registry", Version: "20260423120000", Cached: true},
			drifted,
		}, nil)
		require.EqualError(t, err, "`atlas migrate drift` detected drift in 1 database(s): postgres://localhost:5432/app")
		require.Equal(t, "true", act.output["drifted"])
		require.Equal(t, 1, act.summary)
	})
	t.Run("multiple targets drifted", func(t *testing.T) {
		act := newAct(io.Discard)
		other := *drifted
		other.URL = "postgres://localhost:5433/app"
		err := run(t, act, []*atlasexec.MigrateDrift{drifted, &other}, nil)
		require.EqualError(t, err, "`atlas migrate drift` detected drift in 2 database(s): postgres://localhost:5432/app, postgres://localhost:5433/app")
		require.Equal(t, "true", act.output["drifted"])
	})
	// A check that could not be completed fails the step, and the last line
	// names the drifted databases along with those that could not be checked.
	t.Run("check failed", func(t *testing.T) {
		act := newAct(io.Discard)
		err := run(t, act, nil, &atlasexec.MigrateDriftError{Result: []*atlasexec.MigrateDrift{
			drifted,
			{URL: "postgres://localhost:5433/app", Dir: "atlas://app", Error: "no migration history found on the connected database"},
		}})
		require.EqualError(t, err, "`atlas migrate drift` detected drift in 1 database(s): postgres://localhost:5432/app; could not check 1 database(s): postgres://localhost:5433/app")
		require.Equal(t, "true", act.output["drifted"])
		require.Equal(t, 1, act.summary)
		var reports []*atlasexec.MigrateDrift
		require.NoError(t, json.Unmarshal([]byte(act.output["report"]), &reports))
		require.Len(t, reports, 2)
		require.Equal(t, "no migration history found on the connected database", reports[1].Error)
	})
	// A database that could not be checked fails the step, even if no drift was detected.
	// Output of the CLI that no report holds is logged.
	t.Run("check failed without drift", func(t *testing.T) {
		var out bytes.Buffer
		act := newAct(&out)
		err := run(t, act, nil, &atlasexec.MigrateDriftError{Result: []*atlasexec.MigrateDrift{
			{URL: "postgres://localhost:5432/app", Dir: "atlas://app", Mode: "registry", Version: "20260423120000"},
			{URL: "postgres://localhost:5433/app", Dir: "atlas://app", Error: "cannot determine the expected state: migration 20260423120000 was partially applied. Run 'atlas migrate status' for details"},
		}, Stderr: "Error: the CLI said more"})
		require.EqualError(t, err, "`atlas migrate drift` could not check 1 database(s): postgres://localhost:5433/app")
		require.Contains(t, out.String(), "postgres://localhost:5433/app could not be checked: cannot determine the expected state")
		require.Contains(t, out.String(), "Error: the CLI said more")
		require.Equal(t, "false", act.output["drifted"])
		require.Equal(t, 1, act.summary)
	})
	t.Run("error", func(t *testing.T) {
		act := newAct(io.Discard)
		err := run(t, act, nil, atlasexec.ErrRequireLogin)
		require.EqualError(t, err, "`atlas migrate drift` completed with errors:\ncommand requires 'atlas login'")
		require.Empty(t, act.output)
		require.Zero(t, act.summary)
	})
}

type mockCloudClient struct {
	hash      string
	lastInput *cloud.PushSnapshotInput
}

func (m *mockCloudClient) SnapshotHash(context.Context, *cloud.SnapshotHashInput) (string, error) {
	return m.hash, nil
}

func (m *mockCloudClient) PushSnapshot(_ context.Context, i *cloud.PushSnapshotInput) (string, error) {
	m.lastInput = i
	return "url", nil
}

func TestMonitorSchema(t *testing.T) {
	const (
		u = "mysql://user:pass@host:1234/path?foo=bar"
	)
	var (
		ctx = context.Background()
	)
	for _, tt := range []struct {
		name, url, slug, config  string
		schemas, exclude         []string
		latestHash, newHash, hcl string
		exSnapshot               *cloud.SnapshotInput
		exMatch                  bool
		wantErr                  bool
	}{
		{
			name:    "no latest hash",
			url:     u,
			newHash: "hash",
			hcl:     "hcl",
			schemas: []string{},
			exclude: []string{},
			exSnapshot: &cloud.SnapshotInput{
				Hash: "hash",
				HCL:  "hcl",
			},
		},
		{
			name:       "latest hash no match",
			url:        u,
			latestHash: "different",
			newHash:    "hash",
			hcl:        "hcl",
			schemas:    []string{},
			exclude:    []string{},
			exSnapshot: &cloud.SnapshotInput{
				Hash: "hash",
				HCL:  "hcl",
			},
		},
		{
			name:       "hash match old hash func",
			url:        u,
			latestHash: atlasaction.OldAgentHash("hcl"),
			newHash:    "hash",
			hcl:        "hcl",
			schemas:    []string{},
			exclude:    []string{},
			exMatch:    true,
		},
		{
			name:       "hash match new hash func",
			url:        u,
			latestHash: "hash",
			newHash:    "hash",
			hcl:        "hcl",
			schemas:    []string{},
			exclude:    []string{},
			exMatch:    true,
		},
		{
			name:       "with slug",
			url:        u,
			slug:       "slug",
			latestHash: "hash",
			newHash:    "hash",
			hcl:        "hcl",
			schemas:    []string{},
			exclude:    []string{},
			exMatch:    true,
		},
		{
			name:       "with schema and exclude",
			url:        u,
			slug:       "slug",
			latestHash: "hash",
			newHash:    "hash",
			hcl:        "hcl",
			schemas:    []string{"foo", "bar"},
			exclude:    []string{"foo.*", "bar.*.*"},
			exMatch:    true,
		},
		{
			name:    "url and config should rerurn error",
			url:     u,
			config:  "config",
			wantErr: true,
		},
		{
			name:       "hash match old hash func, using config",
			config:     "file:/atlas.hcl",
			latestHash: atlasaction.OldAgentHash("hcl"),
			newHash:    "hash",
			hcl:        "hcl",
			schemas:    []string{},
			exclude:    []string{},
			exMatch:    true,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var (
				out = &bytes.Buffer{}
				act = &mockAction{
					inputs: map[string]string{
						"cloud-token": "token",
						"url":         tt.url,
						"slug":        tt.slug,
						"config":      tt.config,
						"schemas":     strings.Join(tt.schemas, "\n"),
						"exclude":     strings.Join(tt.exclude, "\n"),
					},
					logger: slog.New(slog.NewTextHandler(out, nil)),
				}
				cli = &mockAtlas{
					login: func(ctx context.Context, params *atlasexec.LoginParams) error {
						return nil
					},
					schemaInspect: func(_ context.Context, p *atlasexec.SchemaInspectParams) (string, error) {
						return fmt.Sprintf("# %s\n# %s\n%s", tt.url, tt.newHash, tt.hcl), nil
					},
				}
				cc      = &mockCloudClient{hash: tt.latestHash}
				as, err = atlasaction.New(
					atlasaction.WithAction(act),
					atlasaction.WithAtlas(cli),
					atlasaction.WithCloudClient(func(token, version, cliVersion string) *mockCloudClient {
						return cc
					}),
				)
			)
			require.NoError(t, err)
			err = as.MonitorSchema(ctx)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, &cloud.PushSnapshotInput{
				ScopeIdent: cloud.ScopeIdent{
					URL:     tt.url,
					ExtID:   tt.slug,
					Schemas: tt.schemas,
					Exclude: tt.exclude,
				},
				Snapshot:  tt.exSnapshot,
				HashMatch: tt.exMatch,
			}, cc.lastInput)
			require.Equal(t, map[string]string{"url": "url"}, act.output)
		})
	}
}

func TestSchemaTest(t *testing.T) {
	t.Run("all inputs", func(t *testing.T) {
		c, err := atlasexec.NewClient("", "./mock-atlas.sh")
		require.NoError(t, err)
		require.NoError(t, c.SetEnv(map[string]string{
			"TEST_ARGS":   "schema test --env test --config file://testdata/config/atlas.hcl --url file://schema.hcl --dev-url sqlite://file?mode=memory --run example --var var1=value1 --var var2=value2",
			"TEST_STDOUT": `No errors found`,
		}))
		tt := newT(t, nil)
		tt.cli = c
		tt.setInput("url", "file://schema.hcl")
		tt.setInput("dev-url", "sqlite://file?mode=memory")
		tt.setInput("run", "example")
		tt.setInput("config", "file://testdata/config/atlas.hcl")
		tt.setInput("env", "test")
		tt.setInput("vars", `{"var1": "value1", "var2": "value2"}`)
		require.NoError(t, tt.newActs(t).SchemaTest(context.Background()))
	})
}

func TestMigrateE2E(t *testing.T) {
	type (
		pushDir struct {
			Slug   string `json:"slug"`
			Tag    string `json:"tag"`
			Driver string `json:"driver"`
			Dir    string `json:"dir"`
		}
		syncDir struct {
			Slug    string                `json:"slug"`
			Driver  string                `json:"driver"`
			Dir     string                `json:"dir"`
			Context *atlasexec.RunContext `json:"context"`
		}
		graphQLQuery struct {
			Query     string          `json:"query"`
			Variables json.RawMessage `json:"variables"`
			PushDir   *struct {
				pushDir `json:"input"`
			}
			SyncDir *struct {
				syncDir `json:"input"`
			}
		}
	)
	var payloads []graphQLQuery
	token := "123456789"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "Bearer "+token, r.Header.Get("Authorization"))
		query := graphQLQuery{}
		err := json.NewDecoder(r.Body).Decode(&query)
		require.NoError(t, err)
		switch {
		case strings.Contains(query.Query, "diffSyncDir"):
			require.NoError(t, json.Unmarshal(query.Variables, &query.SyncDir))
			payloads = append(payloads, query)
		case strings.Contains(query.Query, "pushDir"):
			require.NoError(t, json.Unmarshal(query.Variables, &query.PushDir))
			payloads = append(payloads, query)
			fmt.Fprint(w, `{"data":{"pushDir":{"url":"https://some-org.atlasgo.cloud/dirs/314159/tags/12345"}}}`)
		}
	}))
	t.Cleanup(srv.Close)
	tt := newT(t, nil)
	tt.setupConfigWithLogin(t, srv.URL, token)
	tt.setInput("dir", "file://testdata/migrations")
	tt.setInput("dir-name", "test-dir")
	tt.setInput("dev-url", "sqlite://file?mode=memory")
	tt.setInput("latest", "true")
	tt.env["GITHUB_REPOSITORY"] = "repository"
	tt.env["GITHUB_HEAD_REF"] = "testing-branch"
	tt.env["GITHUB_REF_NAME"] = "refs/pulls/6/merge"
	tt.env["GITHUB_SHA"] = "sha1234"
	tt.env["GITHUB_ACTOR"] = "test-user"
	tt.env["GITHUB_ACTOR_ID"] = "123"
	tt.setEvent(t, `{
			"pull_request": {
				"html_url": "http://test"
			}
		}`)
	expected := &atlasexec.RunContext{
		Repo:     "repository",
		Path:     "file://testdata/migrations",
		Branch:   "testing-branch",
		Commit:   "sha1234",
		URL:      "http://test",
		Username: "test-user",
		UserID:   "123",
		SCMType:  "GITHUB",
	}
	var err error
	err = tt.newActs(t).MigratePush(context.Background())
	require.NoError(t, err)
	require.Equal(t, 2, len(payloads))
	require.Equal(t, "test-dir", payloads[0].SyncDir.Slug)
	require.Equal(t, expected, payloads[0].SyncDir.Context)
	require.Equal(t, payloads[1].PushDir.Tag, "sha1234")
	require.Equal(t, payloads[1].PushDir.Slug, "test-dir")
	tt.env["GITHUB_HEAD_REF"] = ""
	err = tt.newActs(t).MigratePush(context.Background())
	require.Equal(t, 4, len(payloads))
	expected.Branch = tt.env["GITHUB_REF_NAME"]
	require.Equal(t, expected, payloads[2].SyncDir.Context)
	require.NoError(t, err)
	outputs, err := tt.outputs()
	require.NoError(t, err)
	url := outputs["url"]
	require.Equal(t, "https://some-org.atlasgo.cloud/dirs/314159/tags/12345", url)
}

func TestMigrateLint(t *testing.T) {
	type graphQLQuery struct {
		Query     string          `json:"query"`
		Variables json.RawMessage `json:"variables"`
	}
	type Dir struct {
		Name    string `json:"name"`
		Content string `json:"content"`
		Slug    string `json:"slug"`
	}
	type dirsQueryResponse struct {
		Data struct {
			Dirs []Dir `json:"dirs"`
		} `json:"data"`
	}
	token := "123456789"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "Bearer "+token, r.Header.Get("Authorization"))
		var query graphQLQuery
		require.NoError(t, json.NewDecoder(r.Body).Decode(&query))
		switch {
		case strings.Contains(query.Query, "mutation reportMigrationLint"):
			_, _ = fmt.Fprintf(w, `{ "data": { "reportMigrationLint": { "url": "https://migration-lint-report-url" } } }`)
		case strings.Contains(query.Query, "query dirs"):
			dir, err := migrate.NewLocalDir("./testdata/migrations")
			require.NoError(t, err)
			ad, err := migrate.ArchiveDir(dir)
			require.NoError(t, err)
			var resp dirsQueryResponse
			resp.Data.Dirs = []Dir{{
				Name:    "test-dir-name",
				Slug:    "test-dir-slug",
				Content: base64.StdEncoding.EncodeToString(ad),
			}, {
				Name:    "other-dir-name",
				Slug:    "other-dir-slug",
				Content: base64.StdEncoding.EncodeToString(ad),
			}}
			st2bytes, err := json.Marshal(resp)
			require.NoError(t, err)
			_, _ = fmt.Fprint(w, string(st2bytes))
		}
	}))
	t.Run("lint - missing dev-url", func(t *testing.T) {
		tt := newT(t, nil)
		tt.setupConfigWithLogin(t, srv.URL, token)
		tt.setInput("dir", "file://testdata/migrations")
		tt.setInput("dir-name", "test-dir-slug")
		err := tt.newActs(t).MigrateLint(context.Background())
		require.ErrorContains(t, err, "required flag(s) \"dev-url\" not set")
	})
	t.Run("lint - missing dir", func(t *testing.T) {
		tt := newT(t, nil)
		tt.setupConfigWithLogin(t, srv.URL, token)
		tt.setInput("dev-url", "sqlite://file?mode=memory")
		tt.setInput("dir-name", "test-dir-slug")
		err := tt.newActs(t).MigrateLint(context.Background())
		require.ErrorContains(t, err, "stat migrations: no such file or directory")
	})
	t.Run("lint - bad dir name", func(t *testing.T) {
		tt := newT(t, nil)
		tt.setupConfigWithLogin(t, srv.URL, token)
		tt.setInput("dir", "file://testdata/migrations")
		tt.setInput("dev-url", "sqlite://file?mode=memory")
		err := tt.newActs(t).MigrateLint(context.Background())
		require.ErrorContains(t, err, "missing required parameter dir-name")
		tt.setInput("dir-name", "fake-dir-name")
		err = tt.newActs(t).MigrateLint(context.Background())
		require.ErrorContains(t, err, `dir "fake-dir-name" not found`)
		tt.setInput("dir-name", "atlas://test-dir-slug") // user must not add atlas://
		err = tt.newActs(t).MigrateLint(context.Background())
		require.ErrorContains(t, err, `slug must be lowercase alphanumeric and may contain /.-_`)
		out, err := tt.outputs()
		require.NoError(t, err)
		require.Equal(t, 0, len(out))
	})
	t.Run("lint summary - lint error", func(t *testing.T) {
		tt := newT(t, nil)
		var comments []map[string]any
		ghMock := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			var (
				path   = request.URL.Path
				method = request.Method
			)
			switch {
			// List comments endpoint
			case path == "/repos/test-owner/test-repository/issues/0/comments" && method == http.MethodGet:
				b, err := json.Marshal(comments)
				require.NoError(t, err)
				_, err = writer.Write(b)
				require.NoError(t, err)
				return
			case path == "/repos/test-owner/test-repository/issues/0/comments" && method == http.MethodPost:
				var payload map[string]any
				require.NoError(t, json.NewDecoder(request.Body).Decode(&payload))
				payload["id"] = 123
				writer.WriteHeader(http.StatusCreated)
				return
			case path == "/repos/test-owner/test-repository/pulls/0/comments" && method == http.MethodGet:
				b, err := json.Marshal(comments)
				require.NoError(t, err)
				_, err = writer.Write(b)
				require.NoError(t, err)
				return
			// Create comment endpoint
			case path == "/repos/test-owner/test-repository/pulls/0/comments" && method == http.MethodPost:
				var payload map[string]any
				require.NoError(t, json.NewDecoder(request.Body).Decode(&payload))
				payload["id"] = 123
				comments = append(comments, payload)
				writer.WriteHeader(http.StatusCreated)
				return
			// Update comment endpoint
			case path == "/repos/test-owner/test-repository/pulls/comments/123" && method == http.MethodPatch:
				require.Len(t, comments, 1)
				comments[0]["body"] = "updated comment"
				return
			// List pull request files endpoint
			case path == "/repos/test-owner/test-repository/pulls/0/files" && method == http.MethodGet:
				_, err := writer.Write([]byte(`[{"filename": "testdata/migrations_destructive/20230925192914.sql"}]`))
				require.NoError(t, err)
			default:
				writer.WriteHeader(http.StatusNotFound)
			}
		}))
		tt.env["GITHUB_API_URL"] = ghMock.URL
		tt.env["GITHUB_REPOSITORY"] = "test-owner/test-repository"
		tt.setupConfigWithLogin(t, srv.URL, token)
		tt.setInput("dev-url", "sqlite://file?mode=memory")
		tt.setInput("dir", "file://testdata/migrations_destructive")
		tt.setInput("dir-name", "test-dir-slug")
		err := tt.newActs(t).MigrateLint(context.Background())
		require.ErrorContains(t, err, "https://migration-lint-report-url")
		c, err := os.ReadFile(tt.env["GITHUB_STEP_SUMMARY"])
		require.NoError(t, err)
		sum := string(c)
		heading, _, _ := strings.Cut(sum, "\n")
		require.Equal(t, "<strong>test-dir-slug</strong> · <code>atlas migrate lint</code> on <strong>testdata/migrations_destructive</strong>", heading)
		require.Contains(t, sum, "2 new migration files detected")
		require.Contains(t, sum, "2 reports were found in analysis")
		require.Contains(t, sum, `<a href="https://migration-lint-report-url" target="_blank">`)
		out := tt.out.String()
		require.Contains(t, out, "error file=testdata/migrations_destructive/20230925192914.sql")
		require.Contains(t, out, "destructive changes detected")
		require.Contains(t, out, "Details: https://atlasgo.io/lint/analyzers#DS102")
		require.Len(t, comments, 1)
		require.Equal(t, "testdata/migrations_destructive/20230925192914.sql", comments[0]["path"])
		require.Equal(t, "> [!CAUTION]\n"+
			"> **destructive changes detected**\n"+
			"> Dropping table \"t1\" [DS102](https://atlasgo.io/lint/analyzers#DS102)\n\n"+
			"Add a pre-migration check to ensure table \"t1\" is empty before dropping it\n"+
			"```suggestion\n"+
			"-- atlas:txtar\n"+
			"\n"+
			"-- checks/destructive.sql --"+
			"\n"+
			"-- atlas:assert DS102\n"+
			"SELECT NOT EXISTS (SELECT 1 FROM `t1`) AS `is_empty`;\n"+
			"\n"+
			"-- migration.sql --\n"+
			"drop table t1;\n"+
			"```\n"+
			"Ensure to run `atlas migrate hash --dir \"file://testdata/migrations_destructive\"` after applying the suggested changes.\n"+
			"<!-- generated by ariga/atlas-action for Add a pre-migration check to ensure table \"t1\" is empty before dropping it -->", comments[0]["body"])
		require.Equal(t, float64(1), comments[0]["line"])
		// Run Lint against a directory that has an existing suggestion comment, expecting a PATCH of the comment
		err = tt.newActs(t).MigrateLint(context.Background())
		require.ErrorContains(t, err, "https://migration-lint-report-url")
		require.Len(t, comments, 1)
		require.Equal(t, "updated comment", comments[0]["body"])
	})
	t.Run("lint summary - no text edit", func(t *testing.T) {
		tt := newT(t, nil)
		var comments []map[string]any
		ghMock := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			var (
				path   = request.URL.Path
				method = request.Method
			)
			switch {
			// List comments endpoint
			case path == "/repos/test-owner/test-repository/pulls/0/comments" && method == http.MethodGet:
				b, err := json.Marshal(comments)
				require.NoError(t, err)
				_, err = writer.Write(b)
				require.NoError(t, err)
				return
			// Create comment endpoint
			case path == "/repos/test-owner/test-repository/pulls/0/comments" && method == http.MethodPost:
				var payload map[string]any
				require.NoError(t, json.NewDecoder(request.Body).Decode(&payload))
				payload["id"] = 123
				comments = append(comments, payload)
				writer.WriteHeader(http.StatusCreated)
				return
			// Update comment endpoint
			case path == "/repos/test-owner/test-repository/pulls/comments/123" && method == http.MethodPatch:
				require.Len(t, comments, 1)
				comments[0]["body"] = "updated comment"
				return
			// List pull request files endpoint
			case path == "/repos/test-owner/test-repository/pulls/0/files" && method == http.MethodGet:
				// language=JSON
				_, err := writer.Write([]byte(`[{"filename": "testdata/drop_column/20240626085256_init.sql"}, {"filename": "testdata/drop_column/20240626085324_drop_col.sql"}]`))
				require.NoError(t, err)
			default:
				writer.WriteHeader(http.StatusNotFound)
			}
		}))
		tt.env["GITHUB_API_URL"] = ghMock.URL
		tt.env["GITHUB_REPOSITORY"] = "test-owner/test-repository"
		tt.setupConfigWithLogin(t, srv.URL, token)
		tt.setInput("dev-url", "sqlite://file?mode=memory")
		tt.setInput("dir", "file://testdata/drop_column")
		tt.setInput("dir-name", "test-dir-slug")
		err := tt.newActs(t).MigrateLint(context.Background())
		require.ErrorContains(t, err, "https://migration-lint-report-url")
		c, err := os.ReadFile(tt.env["GITHUB_STEP_SUMMARY"])
		require.NoError(t, err)
		sum := string(c)
		heading, _, _ := strings.Cut(sum, "\n")
		require.Equal(t, "<strong>test-dir-slug</strong> · <code>atlas migrate lint</code> on <strong>testdata/drop_column</strong>", heading)
		require.Contains(t, sum, "2 new migration files detected")
		require.Contains(t, sum, "2 reports were found in analysis")
		require.Contains(t, sum, `<a href="https://migration-lint-report-url" target="_blank">`)
		out := tt.out.String()
		require.Contains(t, out, "error file=testdata/drop_column/20240626085324_drop_col.sql")
		require.Contains(t, out, "destructive changes detected")
		require.Contains(t, out, "Details: https://atlasgo.io/lint/analyzers#DS103")
		// There is no suggestion for dropping a column because there are 2 statements in the file
		require.Len(t, comments, 0)
	})
	t.Run("lint summary - lint error - working directory is set", func(t *testing.T) {
		tt := newT(t, nil)
		// Same as the previous test but with working directory input set.
		require.NoError(t, os.Chdir("testdata"))
		t.Cleanup(func() {
			err := os.Chdir("..")
			require.NoError(t, err)
		})
		tt.setInput("working-directory", "testdata")
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			require.Equal(t, "Bearer "+token, r.Header.Get("Authorization"))
			var query graphQLQuery
			require.NoError(t, json.NewDecoder(r.Body).Decode(&query))
			switch {
			case strings.Contains(query.Query, "mutation reportMigrationLint"):
				_, _ = fmt.Fprintf(w, `{ "data": { "reportMigrationLint": { "url": "https://migration-lint-report-url" } } }`)
			case strings.Contains(query.Query, "query dirs"):
				dir, err := migrate.NewLocalDir("./migrations")
				require.NoError(t, err)
				ad, err := migrate.ArchiveDir(dir)
				require.NoError(t, err)
				var resp dirsQueryResponse
				resp.Data.Dirs = []Dir{{
					Name:    "test-dir-name",
					Slug:    "test-dir-slug",
					Content: base64.StdEncoding.EncodeToString(ad),
				}, {
					Name:    "other-dir-name",
					Slug:    "other-dir-slug",
					Content: base64.StdEncoding.EncodeToString(ad),
				}}
				st2bytes, err := json.Marshal(resp)
				require.NoError(t, err)
				_, _ = fmt.Fprint(w, string(st2bytes))
			}
		}))

		var comments []map[string]any
		ghMock := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			var (
				path   = request.URL.Path
				method = request.Method
			)
			switch {
			// List comments endpoint
			case path == "/repos/test-owner/test-repository/issues/0/comments" && method == http.MethodGet:
				b, err := json.Marshal(comments)
				require.NoError(t, err)
				_, err = writer.Write(b)
				require.NoError(t, err)
				return
			case path == "/repos/test-owner/test-repository/issues/0/comments" && method == http.MethodPost:
				var payload map[string]any
				require.NoError(t, json.NewDecoder(request.Body).Decode(&payload))
				payload["id"] = 123
				writer.WriteHeader(http.StatusCreated)
				return
			case path == "/repos/test-owner/test-repository/pulls/0/comments" && method == http.MethodGet:
				b, err := json.Marshal(comments)
				require.NoError(t, err)
				_, err = writer.Write(b)
				require.NoError(t, err)
				return
			// Create comment endpoint
			case path == "/repos/test-owner/test-repository/pulls/0/comments" && method == http.MethodPost:
				var payload map[string]any
				require.NoError(t, json.NewDecoder(request.Body).Decode(&payload))
				payload["id"] = 123
				comments = append(comments, payload)
				writer.WriteHeader(http.StatusCreated)
				return
			// Update comment endpoint
			case path == "/repos/test-owner/test-repository/pulls/comments/123" && method == http.MethodPatch:
				require.Len(t, comments, 1)
				comments[0]["body"] = "updated comment"
				return
			// List pull request files endpoint
			case path == "/repos/test-owner/test-repository/pulls/0/files" && method == http.MethodGet:
				_, err := writer.Write([]byte(`[{"filename": "testdata/migrations_destructive/20230925192914.sql"}]`))
				require.NoError(t, err)
			default:
				writer.WriteHeader(http.StatusNotFound)
			}
		}))
		tt.env["GITHUB_API_URL"] = ghMock.URL
		tt.env["GITHUB_REPOSITORY"] = "test-owner/test-repository"
		tt.setupConfigWithLogin(t, srv.URL, token)
		tt.setInput("dev-url", "sqlite://file?mode=memory")
		tt.setInput("dir", "file://migrations_destructive")
		tt.setInput("dir-name", "test-dir-slug")
		err := tt.newActs(t).MigrateLint(context.Background())
		require.ErrorContains(t, err, "https://migration-lint-report-url")
		c, err := os.ReadFile(tt.env["GITHUB_STEP_SUMMARY"])
		require.NoError(t, err)
		sum := string(c)
		heading, _, _ := strings.Cut(sum, "\n")
		require.Equal(t, "<strong>test-dir-slug</strong> · <code>atlas migrate lint</code> on <strong>migrations_destructive</strong>", heading)
		require.Contains(t, sum, "2 new migration files detected")
		require.Contains(t, sum, "2 reports were found in analysis")
		require.Contains(t, sum, `<a href="https://migration-lint-report-url" target="_blank">`)
		out := tt.out.String()
		require.Contains(t, out, "error file=testdata/migrations_destructive/20230925192914.sql")
		require.Contains(t, out, "destructive changes detected")
		require.Contains(t, out, "Details: https://atlasgo.io/lint/analyzers#DS102")
		require.Len(t, comments, 1)
		require.Equal(t, "testdata/migrations_destructive/20230925192914.sql", comments[0]["path"])
		require.Equal(t, "> [!CAUTION]\n"+
			"> **destructive changes detected**\n"+
			"> Dropping table \"t1\" [DS102](https://atlasgo.io/lint/analyzers#DS102)\n\n"+
			"Add a pre-migration check to ensure table \"t1\" is empty before dropping it\n"+
			"```suggestion\n"+
			"-- atlas:txtar\n"+
			"\n"+
			"-- checks/destructive.sql --"+
			"\n"+
			"-- atlas:assert DS102\n"+
			"SELECT NOT EXISTS (SELECT 1 FROM `t1`) AS `is_empty`;\n"+
			"\n"+
			"-- migration.sql --\n"+
			"drop table t1;\n"+
			"```\n"+
			"Ensure to run `atlas migrate hash --dir \"file://migrations_destructive\"` after applying the suggested changes.\n"+
			"<!-- generated by ariga/atlas-action for Add a pre-migration check to ensure table \"t1\" is empty before dropping it -->", comments[0]["body"])
		require.Equal(t, float64(1), comments[0]["line"])
		// Run Lint against a directory that has an existing suggestion comment, expecting a PATCH of the comment
		err = tt.newActs(t).MigrateLint(context.Background())
		require.ErrorContains(t, err, "https://migration-lint-report-url")
		require.Len(t, comments, 1)
		require.Equal(t, "updated comment", comments[0]["body"])
	})
	t.Run("lint summary - lint error - github api not working", func(t *testing.T) {
		tt := newT(t, nil)
		require.NoError(t, os.Chdir("testdata"))
		t.Cleanup(func() {
			err := os.Chdir("..")
			require.NoError(t, err)
		})
		tt.setInput("working-directory", "testdata")
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			require.Equal(t, "Bearer "+token, r.Header.Get("Authorization"))
			var query graphQLQuery
			require.NoError(t, json.NewDecoder(r.Body).Decode(&query))
			switch {
			case strings.Contains(query.Query, "mutation reportMigrationLint"):
				_, _ = fmt.Fprintf(w, `{ "data": { "reportMigrationLint": { "url": "https://migration-lint-report-url" } } }`)
			case strings.Contains(query.Query, "query dirs"):
				dir, err := migrate.NewLocalDir("./migrations")
				require.NoError(t, err)
				ad, err := migrate.ArchiveDir(dir)
				require.NoError(t, err)
				var resp dirsQueryResponse
				resp.Data.Dirs = []Dir{{
					Name:    "test-dir-name",
					Slug:    "test-dir-slug",
					Content: base64.StdEncoding.EncodeToString(ad),
				}, {
					Name:    "other-dir-name",
					Slug:    "other-dir-slug",
					Content: base64.StdEncoding.EncodeToString(ad),
				}}
				st2bytes, err := json.Marshal(resp)
				require.NoError(t, err)
				_, _ = fmt.Fprint(w, string(st2bytes))
			}
		}))
		var comments []any
		ghMock := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			var (
				path   = request.URL.Path
				method = request.Method
			)
			// List comments endpoint
			if path == "/repos/test-owner/test-repository/pulls/0/comments" && method == http.MethodGet {
				// SCM is not working
				writer.WriteHeader(http.StatusUnprocessableEntity)
			}
		}))
		tt.env["GITHUB_API_URL"] = ghMock.URL
		tt.env["GITHUB_REPOSITORY"] = "test-owner/test-repository"
		tt.setupConfigWithLogin(t, srv.URL, token)
		tt.setInput("dev-url", "sqlite://file?mode=memory")
		tt.setInput("dir", "file://migrations_destructive")
		tt.setInput("dir-name", "test-dir-slug")
		err := tt.newActs(t).MigrateLint(context.Background())
		require.ErrorContains(t, err, "https://migration-lint-report-url")
		c, err := os.ReadFile(tt.env["GITHUB_STEP_SUMMARY"])
		require.NoError(t, err)
		sum := string(c)
		heading, _, _ := strings.Cut(sum, "\n")
		require.Equal(t, "<strong>test-dir-slug</strong> · <code>atlas migrate lint</code> on <strong>migrations_destructive</strong>", heading)
		require.Contains(t, sum, "2 new migration files detected")
		require.Contains(t, sum, "2 reports were found in analysis")
		require.Contains(t, sum, `<a href="https://migration-lint-report-url" target="_blank">`)
		out := tt.out.String()
		require.Contains(t, out, "error file=testdata/migrations_destructive/20230925192914.sql")
		require.Contains(t, out, "destructive changes detected")
		require.Contains(t, out, "Details: https://atlasgo.io/lint/analyzers#DS102")
		require.Len(t, comments, 0)
	})
	t.Run("lint summary - lint error - push event", func(t *testing.T) {
		tt := newT(t, nil)
		tt.env["GITHUB_EVENT_NAME"] = "push"
		tt.setupConfigWithLogin(t, srv.URL, token)
		tt.setInput("dev-url", "sqlite://file?mode=memory")
		tt.setInput("dir", "file://testdata/migrations_destructive")
		tt.setInput("dir-name", "test-dir-slug")
		err := tt.newActs(t).MigrateLint(context.Background())
		require.ErrorContains(t, err, "`atlas migrate lint` completed with errors, see report: https://migration-lint-report-url")
		c, err := os.ReadFile(tt.env["GITHUB_STEP_SUMMARY"])
		require.NoError(t, err)
		// The summary should be create for push event
		require.NotEmpty(t, string(c))
		require.NotEmpty(t, tt.out.String())
	})
	t.Run("lint summary - lint error - report not uploaded", func(t *testing.T) {
		tt := newT(t, nil)
		tt.env["GITHUB_EVENT_NAME"] = "push"
		tt.setInput("dir", "file://testdata/migrations_destructive")
		tt.setInput("dir-name", "test-dir-slug")
		r := destructiveReport()
		r.ReportError = "unexpected status code: 503"
		tt.cli = &mockAtlas{migrateLintError: migrateLintReport(t, r, atlasexec.ErrLint)}
		err := tt.newActs(t).MigrateLint(context.Background())
		require.EqualError(t, err, "`atlas migrate lint` completed with errors")
		require.Equal(t, "::warning::`atlas migrate lint` report was not uploaded to Atlas Cloud: unexpected status code: 503\n"+
			"::error file=testdata/migrations_destructive/20230925192914.sql,line=1,title=destructive changes detected::Dropping table \"t1\" (DS102)%0A%0ADetails: https://atlasgo.io/lint/analyzers#DS102\n", tt.out.String())
		c, err := os.ReadFile(tt.env["GITHUB_STEP_SUMMARY"])
		require.NoError(t, err)
		require.Equal(t, destructiveSummary, string(c))
		require.Empty(t, must(tt.outputs()))
	})
	t.Run("lint summary - no issues - report not uploaded", func(t *testing.T) {
		tt := newT(t, nil)
		tt.env["GITHUB_EVENT_NAME"] = "push"
		tt.setInput("dir", "file://testdata/migrations")
		tt.setInput("dir-name", "test-dir-slug")
		r := &atlasexec.SummaryReport{
			Files:       []*atlasexec.FileReport{{Name: "20230922132634_init.sql"}},
			ReportError: "unexpected status code: 503",
		}
		r.Env.Dir = "testdata/migrations"
		tt.cli = &mockAtlas{migrateLintError: migrateLintReport(t, r, nil)}
		require.NoError(t, tt.newActs(t).MigrateLint(context.Background()))
		require.Equal(t, "::warning::`atlas migrate lint` report was not uploaded to Atlas Cloud: unexpected status code: 503\n"+
			"`atlas migrate lint` completed successfully, no issues found\n", tt.out.String())
		c, err := os.ReadFile(tt.env["GITHUB_STEP_SUMMARY"])
		require.NoError(t, err)
		require.Equal(t, `<strong>test-dir-slug</strong> · <code>atlas migrate lint</code> on <strong>testdata/migrations</strong>
<table>
  <thead>
    <tr>
      <th>Status</th>
      <th>Step</th>
      <th>Result</th>
    </tr>
  </thead>
  <tbody>
    <tr>
      <td><div align="center"><picture><source media="(prefers-color-scheme: light)" srcset="https://release.ariga.io/images/assets/success.svg?v=1"><img width="20px" height="20px" src="https://release.ariga.io/images/assets/success.svg?v=1"/></picture></div></td>
      <td>1 new migration file detected</td>
      <td>20230922132634_init.sql</td>
    </tr><tr>
      <td><div align="center"><picture><source media="(prefers-color-scheme: light)" srcset="https://release.ariga.io/images/assets/success.svg?v=1"><img width="20px" height="20px" src="https://release.ariga.io/images/assets/success.svg?v=1"/></picture></div></td>
      <td>No issues found</td>
      <td></td>
    </tr>
  </tbody>
</table>
`, string(c))
		require.Empty(t, must(tt.outputs()))
	})
	t.Run("lint summary - lint error - report uploaded", func(t *testing.T) {
		tt := newT(t, nil)
		tt.env["GITHUB_EVENT_NAME"] = "push"
		tt.setInput("dir", "file://testdata/migrations_destructive")
		tt.setInput("dir-name", "test-dir-slug")
		r := destructiveReport()
		r.URL = "https://migration-lint-report-url"
		tt.cli = &mockAtlas{migrateLintError: migrateLintReport(t, r, atlasexec.ErrLint)}
		err := tt.newActs(t).MigrateLint(context.Background())
		require.EqualError(t, err, "`atlas migrate lint` completed with errors, see report: https://migration-lint-report-url")
		require.Equal(t, "::error file=testdata/migrations_destructive/20230925192914.sql,line=1,title=destructive changes detected::Dropping table \"t1\" (DS102)%0A%0ADetails: https://atlasgo.io/lint/analyzers#DS102\n", tt.out.String())
		c, err := os.ReadFile(tt.env["GITHUB_STEP_SUMMARY"])
		require.NoError(t, err)
		require.Equal(t, `<strong>test-dir-slug</strong> · <code>atlas migrate lint</code> on <strong>testdata/migrations_destructive</strong>
<table>
  <thead>
    <tr>
      <th>Status</th>
      <th>Step</th>
      <th>Result</th>
    </tr>
  </thead>
  <tbody>
    <tr>
      <td><div align="center"><picture><source media="(prefers-color-scheme: light)" srcset="https://release.ariga.io/images/assets/success.svg?v=1"><img width="20px" height="20px" src="https://release.ariga.io/images/assets/success.svg?v=1"/></picture></div></td>
      <td>1 new migration file detected</td>
      <td>20230925192914.sql</td>
    </tr><tr>
      <td><div align="center"><picture><source media="(prefers-color-scheme: light)" srcset="https://release.ariga.io/images/assets/success.svg?v=1"><img width="20px" height="20px" src="https://release.ariga.io/images/assets/success.svg?v=1"/></picture></div></td>
      <td>ERD and visual diff generated</td>
      <td><a href="https://migration-lint-report-url#erd" target="_blank">View Visualization</a></td>
    </tr><tr>
      <td><div align="center"><picture><source media="(prefers-color-scheme: light)" srcset="https://release.ariga.io/images/assets/error.svg?v=1"><img width="20px" height="20px" src="https://release.ariga.io/images/assets/error.svg?v=1"/></picture></div></td>
      <td>Analyze 20230925192914.sql<br/>1 reports were found in analysis</td>
      <td><b>Destructive changes detected</b><br/>Dropping table "t1"&nbsp;<a href="https://atlasgo.io/lint/analyzers#DS102" target="_blank">(DS102)</a><br/></td>
    </tr><tr><td colspan="4"><div align="center">Read the full linting report on <a href="https://migration-lint-report-url" target="_blank">Atlas Cloud</a></div></td></tr>
  </tbody>
</table>
`, string(c))
		require.Equal(t, map[string]string{"report-url": "https://migration-lint-report-url"}, must(tt.outputs()))
	})
	t.Run("lint comment - lint error - report not uploaded", func(t *testing.T) {
		tt := newT(t, nil)
		var comment string
		ghMock := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			switch path, method := request.URL.Path, request.Method; {
			case path == "/repos/test-owner/test-repository/issues/0/comments" && method == http.MethodGet,
				path == "/repos/test-owner/test-repository/pulls/0/files" && method == http.MethodGet:
				_, err := writer.Write([]byte(`[]`))
				require.NoError(t, err)
			case path == "/repos/test-owner/test-repository/issues/0/comments" && method == http.MethodPost:
				var payload struct{ Body string }
				require.NoError(t, json.NewDecoder(request.Body).Decode(&payload))
				comment = payload.Body
				writer.WriteHeader(http.StatusCreated)
			default:
				writer.WriteHeader(http.StatusNotFound)
			}
		}))
		t.Cleanup(ghMock.Close)
		tt.env["GITHUB_API_URL"] = ghMock.URL
		tt.env["GITHUB_REPOSITORY"] = "test-owner/test-repository"
		tt.setInput("dir", "file://testdata/migrations_destructive")
		tt.setInput("dir-name", "test-dir-slug")
		r := destructiveReport()
		r.ReportError = "unexpected status code: 503"
		tt.cli = &mockAtlas{migrateLintError: migrateLintReport(t, r, atlasexec.ErrLint)}
		err := tt.newActs(t).MigrateLint(context.Background())
		require.EqualError(t, err, "`atlas migrate lint` completed with errors")
		require.Equal(t, destructiveSummary+"<!-- generated by ariga/atlas-action for test-dir-slug -->", comment)
	})
	t.Run("lint summary - with diagnostics file not included in the pull request", func(t *testing.T) {
		tt := newT(t, nil)
		var comments []map[string]any
		ghMock := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			var (
				path   = request.URL.Path
				method = request.Method
			)
			switch {
			// List comments endpoint
			case path == "/repos/test-owner/test-repository/pulls/0/comments" && method == http.MethodGet:
				b, err := json.Marshal(comments)
				require.NoError(t, err)
				_, err = writer.Write(b)
				require.NoError(t, err)
				return
			// Create comment endpoint
			case path == "/repos/test-owner/test-repository/pulls/0/comments" && method == http.MethodPost:
				var payload map[string]any
				require.NoError(t, json.NewDecoder(request.Body).Decode(&payload))
				payload["id"] = 123
				comments = append(comments, payload)
				writer.WriteHeader(http.StatusCreated)
				return
			// List pull request files endpoint
			case path == "/repos/test-owner/test-repository/pulls/0/files" && method == http.MethodGet:
				_, err := writer.Write([]byte(`[{"filename": "new_file.sql"}]`))
				require.NoError(t, err)
			default:
				writer.WriteHeader(http.StatusNotFound)
			}
		}))
		tt.env["GITHUB_API_URL"] = ghMock.URL
		tt.env["GITHUB_REPOSITORY"] = "test-owner/test-repository"
		tt.setupConfigWithLogin(t, srv.URL, token)
		tt.setInput("dev-url", "sqlite://file?mode=memory")
		tt.setInput("dir", "file://testdata/diagnostics")
		tt.setInput("dir-name", "test-dir-slug")
		err := tt.newActs(t).MigrateLint(context.Background())
		require.NoError(t, err)
		c, err := os.ReadFile(tt.env["GITHUB_STEP_SUMMARY"])
		require.NoError(t, err)
		sum := string(c)
		heading, _, _ := strings.Cut(sum, "\n")
		require.Equal(t, "<strong>test-dir-slug</strong> · <code>atlas migrate lint</code> on <strong>testdata/diagnostics</strong>", heading)
		require.Contains(t, sum, "2 new migration files detected")
		require.Contains(t, sum, "1 reports were found in analysis")
		require.Contains(t, sum, `<a href="https://migration-lint-report-url" target="_blank">`)
		out := tt.out.String()
		require.Contains(t, out, "warning file=testdata/diagnostics/20231016114135_add_not_null.sql")
		require.Contains(t, out, "data dependent changes detected")
		require.Contains(t, out, "Details: https://atlasgo.io/lint/analyzers#MF103")
		// Assert no comments were created, since migration file is not included in the pull request
		require.Len(t, comments, 0)
	})
	t.Run("lint summary - lint success", func(t *testing.T) {
		tt := newT(t, nil)
		tt.setupConfigWithLogin(t, srv.URL, token)
		tt.setInput("dev-url", "sqlite://file?mode=memory")
		tt.setInput("dir", "file://testdata/migrations")
		tt.setInput("dir-name", "test-dir-slug")
		err := tt.newActs(t).MigrateLint(context.Background())
		require.NoError(t, err)
		c, err := os.ReadFile(tt.env["GITHUB_STEP_SUMMARY"])
		require.NoError(t, err)
		sum := string(c)
		heading, _, _ := strings.Cut(sum, "\n")
		require.Equal(t, "<strong>test-dir-slug</strong> · <code>atlas migrate lint</code> on <strong>testdata/migrations</strong>", heading)
		require.Contains(t, sum, "1 new migration file detected")
		require.Contains(t, sum, "No issues found")
		require.Contains(t, sum, `<a href="https://migration-lint-report-url" target="_blank">`)
	})
	t.Run("lint summary - lint success - vars input", func(t *testing.T) {
		tt := newT(t, nil)
		cfgURL := generateHCLWithVars(t)
		tt.setInput("config", cfgURL)
		tt.setInput("vars", fmt.Sprintf(`{"token":"%s", "url":"%s"}`, token, srv.URL))
		tt.setInput("dev-url", "sqlite://file?mode=memory")
		tt.setInput("dir", "file://testdata/migrations")
		tt.setInput("dir-name", "test-dir-slug")
		err := tt.newActs(t).MigrateLint(context.Background())
		require.NoError(t, err)
	})
	t.Run("lint comment", func(t *testing.T) {
		tt := newT(t, nil)
		type ghPayload struct {
			Body   string
			URL    string
			Method string
		}
		var ghPayloads []ghPayload
		commentRegex := regexp.MustCompile("<!-- generated by ariga/atlas-action for [a-zA-Z-]* -->")
		ghMock := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			var payload struct {
				Body string `json:"body"`
			}
			if request.Method != http.MethodGet {
				err := json.NewDecoder(request.Body).Decode(&payload)
				require.NoError(t, err)
			}
			ghPayloads = append(ghPayloads, ghPayload{
				Body:   payload.Body,
				URL:    request.URL.Path,
				Method: request.Method,
			})
			var (
				path   = request.URL.Path
				method = request.Method
			)
			switch {
			// List issues comments endpoint
			case path == "/repos/test-owner/test-repository/issues/42/comments" && method == http.MethodGet:
				comments := `[
            					{"id": 123, "body": "first awesome comment"},
            					{"id": 456, "body": "may the force be with you"},
            					{"id": 789, "body": "<!-- generated by ariga/atlas-action for other-dir-slug -->"}
            				]`
				_, err := writer.Write([]byte(comments))
				require.NoError(t, err)
			// Create issue comment endpoint
			case path == "/repos/test-owner/test-repository/issues/42/comments" && method == http.MethodPost:
				require.Regexp(t, commentRegex, payload.Body)
				writer.WriteHeader(http.StatusCreated)
			// Update issue comment endpoint
			case path == "/repos/test-owner/test-repository/issues/comments/789":
				require.Regexp(t, commentRegex, payload.Body)
			// List pull request comments endpoint
			case path == "/repos/test-owner/test-repository/pulls/42/comments" && method == http.MethodGet:
				_, err := writer.Write([]byte(`[]`))
				require.NoError(t, err)
			// Create pull request comment endpoint
			case path == "/repos/test-owner/test-repository/pulls/42/comments" && method == http.MethodPost:
				writer.WriteHeader(http.StatusCreated)
			// List pull request files endpoint
			case path == "/repos/test-owner/test-repository/pulls/42/files" && method == http.MethodGet:
				_, err := writer.Write([]byte(`[{"filename": "testdata/migrations_destructive/20230925192914.sql"}]`))
				require.NoError(t, err)
			}
		}))
		tt.env["GITHUB_API_URL"] = ghMock.URL
		tt.env["GITHUB_REPOSITORY"] = "test-owner/test-repository"
		tt.setEvent(t, `{
			"pull_request": {
				"number": 42
			}
		}`)
		tt.setupConfigWithLogin(t, srv.URL, token)
		tt.env["GITHUB_TOKEN"] = "very-secret-gh-token"
		tt.setInput("dev-url", "sqlite://file?mode=memory")
		tt.setInput("dir", "file://testdata/migrations")
		tt.setInput("dir-name", "test-dir-slug")
		// Run Lint while expecting no errors
		err := tt.newActs(t).MigrateLint(context.Background())
		require.NoError(t, err)
		require.Equal(t, 3, len(ghPayloads))
		found := slices.IndexFunc(ghPayloads, func(gh ghPayload) bool {
			if gh.Method != http.MethodPost {
				return false
			}
			if !strings.Contains(gh.Body, "No issues found") {
				return false
			}
			return strings.Contains(gh.Body, "generated by ariga/atlas-action for test-dir-slug")
		})
		require.NotEqual(t, -1, found)
		// Run Lint but this time with lint errors expected
		tt.setInput("dir", "file://testdata/migrations_destructive")
		err = tt.newActs(t).MigrateLint(context.Background())
		require.ErrorContains(t, err, "https://migration-lint-report-url")
		require.Equal(t, 8, len(ghPayloads))
		found = slices.IndexFunc(ghPayloads, func(gh ghPayload) bool {
			if gh.Method != http.MethodPost {
				return false
			}
			if !strings.Contains(gh.Body, "2 reports were found in analysis") {
				return false
			}
			return strings.Contains(gh.Body, "generated by ariga/atlas-action for test-dir-slug")
		})
		require.NotEqual(t, -1, found)
		// Run Lint against a directory that has an existing comment, expecting a PATCH
		tt.setInput("dir-name", "other-dir-slug")
		err = tt.newActs(t).MigrateLint(context.Background())
		require.ErrorContains(t, err, "https://migration-lint-report-url")
		require.Equal(t, 13, len(ghPayloads))
		found = slices.IndexFunc(ghPayloads, func(gh ghPayload) bool {
			if gh.Method != http.MethodPatch {
				return false
			}
			if !strings.Contains(gh.Body, "2 reports were found in analysis") {
				return false
			}
			return strings.Contains(gh.Body, "generated by ariga/atlas-action for other-dir-slug")
		})
		require.NotEqual(t, -1, found)
		// Run Lint with input errors, no calls to github api should be made
		tt.setInput("dir-name", "fake-dir-name")
		err = tt.newActs(t).MigrateLint(context.Background())
		require.Equal(t, 13, len(ghPayloads))
		require.ErrorContains(t, err, `dir "fake-dir-name" not found`)
	})
}

func generateHCL(t *testing.T, url, token string) string {
	st := fmt.Sprintf(
		`atlas { 
			cloud {	
				token = %q
				url = %q
			}
		}
		env "test" {}
		`, token, url)
	atlasConfigURL, clean, err := atlasexec.TempFile(st, "hcl")
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, clean())
	})
	return atlasConfigURL
}

func generateHCLWithVars(t *testing.T) string {
	hcl := `
variable "token" {
  type = string
}

variable "url" {
  type = string
}
atlas {
  cloud {
    token = var.token
    url   = var.url
  }
}
env "test" {}
`
	atlasConfigURL, clean, err := atlasexec.TempFile(hcl, "hcl")
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, clean())
	})
	return atlasConfigURL
}

func (tt *test) setupConfigWithLogin(t *testing.T, url, token string) {
	c := generateHCL(t, url, token)
	tt.setInput("config", c)
	tt.configUrl = c
}

func TestMigrateApplyCloud(t *testing.T) {
	handler := func(payloads *[]string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			require.Equal(t, "Bearer token", r.Header.Get("Authorization"))
			body := readBody(t, r.Body)
			*payloads = append(*payloads, body)
			switch b := body; {
			case strings.Contains(b, "query dirState"):
				dir := testDir(t, "./testdata/migrations")
				ad, err := migrate.ArchiveDir(&dir)
				require.NoError(t, err)
				fmt.Fprintf(w, `{"data":{"dirState":{"content":%q}}}`, base64.StdEncoding.EncodeToString(ad))
			case strings.Contains(b, "mutation ReportMigration"):
				fmt.Fprintf(w, `{"data":{"reportMigration":{"url":"https://atlas.com"}}}`)
			case strings.Contains(b, "query Bot"):
			default:
				t.Log("Unhandled call: ", body)
			}
		}
	}
	t.Run("basic", func(t *testing.T) {
		var payloads []string
		srv := httptest.NewServer(handler(&payloads))
		t.Cleanup(srv.Close)

		tt := newT(t, nil)
		tt.setInput("url", "sqlite://"+tt.db)
		tt.setInput("dir", "atlas://cloud-project")
		tt.setInput("env", "test")

		// This isn't simulating a user input but is a workaround for testing Cloud SCM calls.
		cfgURL := generateHCL(t, srv.URL, "token")
		tt.setInput("config", cfgURL)
		err := tt.newActs(t).MigrateApply(context.Background())
		require.NoError(t, err)

		require.Len(t, payloads, 3)
		require.Contains(t, payloads[0], "query Bot")
		require.Contains(t, payloads[1], "query dirState")
		require.Contains(t, payloads[2], "mutation ReportMigration")
		require.Contains(t, payloads[2], `"context":{"triggerType":"GITHUB_ACTION","triggerVersion":"v1.2.3"}`)

		c, err := os.ReadFile(tt.env["GITHUB_STEP_SUMMARY"])
		require.NoError(t, err)
		require.Contains(t, string(c), "<td>Migrate to Version</td>\n    <td>\n      <code>20230922132634</code>")
		require.Contains(t, string(c), "Migration Passed")
		require.Contains(t, string(c), "1 migration file, 1 statement passed")
	})
	t.Run("no-env", func(t *testing.T) {
		var payloads []string
		srv := httptest.NewServer(handler(&payloads))
		t.Cleanup(srv.Close)

		tt := newT(t, nil)
		tt.setInput("url", "sqlite://"+tt.db)
		tt.setInput("dir", "atlas://cloud-project")

		// This isn't simulating a user input but is a workaround for testing Cloud SCM calls.
		cfgURL := generateHCL(t, srv.URL, "token")
		tt.setInput("config", cfgURL)

		err := tt.newActs(t).MigrateApply(context.Background())
		require.NoError(t, err)

		require.Len(t, payloads, 2)
		require.Contains(t, payloads[0], "query Bot")
		require.Contains(t, payloads[1], "query dirState")

		c, err := os.ReadFile(tt.env["GITHUB_STEP_SUMMARY"])
		require.NoError(t, err)
		require.Contains(t, string(c), "<td>Migrate to Version</td>\n    <td>\n      <code>20230922132634</code>")
		require.Contains(t, string(c), "Migration Passed")
		require.Contains(t, string(c), "1 migration file, 1 statement passed")
	})
}

func readBody(t *testing.T, r io.Reader) string {
	b, err := io.ReadAll(r)
	require.NoError(t, err)
	return string(b)
}

// sqlitedb returns a path to an initialized sqlite database file. The file is
// created in a temporary directory and will be deleted when the test finishes.
func sqlitedb(t *testing.T) string {
	td := t.TempDir()
	dbpath := filepath.Join(td, "file.db")
	_, err := sql.Open("sqlite3", fmt.Sprintf("file:%s?cache=shared&_fk=1", dbpath))
	require.NoError(t, err)
	return dbpath
}

// migrateLintReport returns a MigrateLintError mock that writes the report
// to the params writer and returns err, as "atlas migrate lint" does.
func migrateLintReport(t *testing.T, r *atlasexec.SummaryReport, err error) func(context.Context, *atlasexec.MigrateLintParams) error {
	return func(_ context.Context, p *atlasexec.MigrateLintParams) error {
		require.True(t, p.Web)
		require.NoError(t, json.NewEncoder(p.Writer).Encode(r))
		return err
	}
}

// destructiveReport returns a lint report with a destructive change.
func destructiveReport() *atlasexec.SummaryReport {
	f := &atlasexec.FileReport{
		Name:  "20230925192914.sql",
		Text:  "drop table t1;\n",
		Error: "destructive changes detected",
		Reports: []sqlcheck.Report{{
			Text:        "destructive changes detected",
			Diagnostics: []sqlcheck.Diagnostic{{Text: `Dropping table "t1"`, Code: "DS102"}},
		}},
	}
	r := &atlasexec.SummaryReport{
		Steps: []*atlasexec.StepReport{{Name: "Analyze 20230925192914.sql", Text: "1 reports were found in analysis", Result: f}},
		Files: []*atlasexec.FileReport{f},
	}
	r.Env.Dir = "testdata/migrations_destructive"
	return r
}

// destructiveSummary is the step summary of destructiveReport without a report URL.
const destructiveSummary = `<strong>test-dir-slug</strong> · <code>atlas migrate lint</code> on <strong>testdata/migrations_destructive</strong>
<table>
  <thead>
    <tr>
      <th>Status</th>
      <th>Step</th>
      <th>Result</th>
    </tr>
  </thead>
  <tbody>
    <tr>
      <td><div align="center"><picture><source media="(prefers-color-scheme: light)" srcset="https://release.ariga.io/images/assets/success.svg?v=1"><img width="20px" height="20px" src="https://release.ariga.io/images/assets/success.svg?v=1"/></picture></div></td>
      <td>1 new migration file detected</td>
      <td>20230925192914.sql</td>
    </tr><tr>
      <td><div align="center"><picture><source media="(prefers-color-scheme: light)" srcset="https://release.ariga.io/images/assets/error.svg?v=1"><img width="20px" height="20px" src="https://release.ariga.io/images/assets/error.svg?v=1"/></picture></div></td>
      <td>Analyze 20230925192914.sql<br/>1 reports were found in analysis</td>
      <td><b>Destructive changes detected</b><br/>Dropping table "t1"&nbsp;<a href="https://atlasgo.io/lint/analyzers#DS102" target="_blank">(DS102)</a><br/></td>
    </tr>
  </tbody>
</table>
`

type test struct {
	db        string
	env       map[string]string
	out       bytes.Buffer
	cli       atlasaction.AtlasExec
	act       atlasaction.Action
	configUrl string
	// Mock Atlas Cloud
	cloud *mockAtlasCloud
	// Initialized in the test setup
	cloudServer *httptest.Server
}

func newT(t *testing.T, w io.Writer) *test {
	outputFile, err := os.CreateTemp("", "")
	require.NoError(t, err)
	defer outputFile.Close()
	summaryFile, err := os.CreateTemp("", "")
	require.NoError(t, err)
	defer summaryFile.Close()
	eventPath, err := os.CreateTemp("", "")
	require.NoError(t, err)
	defer eventPath.Close()
	tt := &test{
		db: sqlitedb(t),
		env: map[string]string{
			"GITHUB_OUTPUT":       outputFile.Name(),
			"GITHUB_STEP_SUMMARY": summaryFile.Name(),
			"GITHUB_EVENT_PATH":   eventPath.Name(),
			"GITHUB_EVENT_NAME":   "pull_request",
		},
	}
	tt.setEvent(t, `{}`)
	if w == nil {
		w = &tt.out
	}
	tt.act = atlasaction.NewGitHub(func(key string) string { return tt.env[key] }, w)
	cli, err := atlasexec.NewClient("", "atlas")
	require.NoError(t, err)
	tt.cli = cli
	tt.cloud = NewMockAtlasCloud()
	return tt
}

func (tt *test) newActs(t *testing.T) *atlasaction.Actions {
	t.Helper()
	c, err := atlasaction.New(
		atlasaction.WithAction(tt.act),
		atlasaction.WithAtlas(tt.cli),
		atlasaction.WithVersion("v1.2.3"),
	)
	require.NoError(t, err)
	return c
}

func (tt *test) setInput(k, v string) {
	tt.env["INPUT_"+strings.ToUpper(k)] = v
}

func (tt *test) setEvent(test *testing.T, payload string) {
	err := os.WriteFile(tt.env["GITHUB_EVENT_PATH"], []byte(payload), 0644)
	require.NoError(test, err)
}

// outputs is a helper that parses the GitHub Actions output file format. This is
// used to parse the output file written by the action.
func (tt *test) outputs() (map[string]string, error) {
	var (
		key   string
		value strings.Builder
		token = "_GitHubActionsFileCommandDelimeter_"
	)
	m := make(map[string]string)
	c, err := os.ReadFile(tt.env["GITHUB_OUTPUT"])
	if err != nil {
		return nil, err
	}
	lines := strings.Split(string(c), "\n")
	for _, line := range lines {
		if delim := "<<" + token; strings.Contains(line, delim) {
			key = strings.TrimSpace(strings.Split(line, delim)[0])
			continue
		}
		if strings.Contains(line, token) {
			m[key] = strings.TrimSpace(value.String())
			value.Reset()
			continue
		}
		value.WriteString(line)
	}
	return m, nil
}

func (tt *test) resetOut(t *testing.T) {
	f, err := os.CreateTemp("", "")
	require.NoError(t, err)
	defer f.Close()
	tt.env["GITHUB_OUTPUT"] = f.Name()
}

func TestParseGitHubOutputFile(t *testing.T) {
	tt := newT(t, nil)
	tt.act.SetOutput("foo", "bar")
	tt.act.SetOutput("baz", "qux")
	out, err := tt.outputs()
	require.NoError(t, err)
	require.EqualValues(t, map[string]string{
		"foo": "bar",
		"baz": "qux",
	}, out)
}

func TestSetInput(t *testing.T) {
	tt := newT(t, nil)
	tt.setInput("hello-world", "greetings")
	tt.setInput("goodbye-friends", "farewell")

	require.Equal(t, "greetings", tt.act.GetInput("hello-world"))
	require.Equal(t, "farewell", tt.act.GetInput("goodbye-friends"))
}

// testDir returns a migrate.MemDir from the given path.
func testDir(t *testing.T, path string) (d migrate.MemDir) {
	rd, err := os.ReadDir(path)
	require.NoError(t, err)
	for _, f := range rd {
		fp := filepath.Join(path, f.Name())
		b, err := os.ReadFile(fp)
		require.NoError(t, err)
		require.NoError(t, d.WriteFile(f.Name(), b))
	}
	return d
}

func must[T any](t T, err error) T {
	if err != nil {
		panic(err)
	}
	return t
}

func TestSchemaPlan(t *testing.T) {
	var (
		commentCounter int
		commentEdited  int
	)
	h := http.NewServeMux()
	h.HandleFunc("GET /repos/ariga/atlas-action/issues/1/comments", func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "Bearer token", r.Header.Get("Authorization"))
		if commentCounter == 0 {
			fmt.Fprint(w, `[]`) // No comments
		} else { // Existing comment
			fmt.Fprintf(w, `[{"id":1,"body":"<!-- generated by ariga/atlas-action for %v -->"}]`, "pr-1-Rl4lBdMk")
		}
	})
	h.HandleFunc("POST /repos/ariga/atlas-action/issues/1/comments", func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "Bearer token", r.Header.Get("Authorization"))
		commentCounter++
		w.WriteHeader(http.StatusCreated)
		fmt.Fprint(w, `{}`)
	})
	h.HandleFunc("PATCH /repos/ariga/atlas-action/issues/comments/1", func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "Bearer token", r.Header.Get("Authorization"))
		commentEdited++
		fmt.Fprint(w, `{}`)
	})
	h.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		t.Fatalf("unexpected request: %s %s", r.Method, r.URL)
	})
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	planFile := &atlasexec.SchemaPlanFile{
		Name:     "pr-1-Rl4lBdMk",
		FromHash: "ufnTS7NrAgkvQlxbpnSxj119MAPGNqVj0i3Eelv+iLc=", // Used as comment marker
		ToHash:   "Rl4lBdMkvFoGQ4xu+3sYCeogTVnamJ7bmDoq9pMXcjw=",
		URL:      "atlas://atlas-action/plans/pr-1-Rl4lBdMk",
		Link:     "https://gh.atlasgo.cloud/plan/pr-1-Rl4lBdMk",
		Status:   "PENDING",
	}
	var (
		planErr, approveErr error
		planprams           *atlasexec.SchemaPlanParams
		planFiles           []atlasexec.SchemaPlanFile
		planCalls           int
	)
	m := &mockAtlas{
		schemaPlan: func(_ context.Context, p *atlasexec.SchemaPlanParams) (*atlasexec.SchemaPlan, error) {
			planCalls++
			planprams = p
			// Common input checks
			require.Equal(t, "file://atlas.hcl", p.ConfigURL)
			require.Equal(t, "test", p.Env)
			require.Equal(t, "", p.Repo) // No repo, provided by atlas.hcl
			if planErr != nil {
				return nil, planErr
			}
			return &atlasexec.SchemaPlan{
				Repo: "atlas-action",
				File: planFile,
				Lint: &atlasexec.SummaryReport{Files: []*atlasexec.FileReport{}},
			}, nil
		},
		schemaPlanList: func(_ context.Context, p *atlasexec.SchemaPlanListParams) ([]atlasexec.SchemaPlanFile, error) {
			return planFiles, nil
		},
		schemaPlanLint: func(_ context.Context, p *atlasexec.SchemaPlanLintParams) (*atlasexec.SchemaPlan, error) {
			// Common input checks
			require.Equal(t, "file://atlas.hcl", p.ConfigURL)
			require.Equal(t, "test", p.Env)
			require.Equal(t, "", p.Repo) // No repo, provided by atlas.hcl
			require.Equal(t, "atlas://atlas-action/plans/pr-1-Rl4lBdMk", p.File)
			return &atlasexec.SchemaPlan{
				Repo: "atlas-action",
				File: planFile,
				Lint: &atlasexec.SummaryReport{Files: []*atlasexec.FileReport{}},
			}, nil
		},
		schemaPlanApprove: func(_ context.Context, p *atlasexec.SchemaPlanApproveParams) (*atlasexec.SchemaPlanApprove, error) {
			require.Equal(t, "file://atlas.hcl", p.ConfigURL)
			require.Equal(t, "atlas://atlas-action/plans/pr-1-Rl4lBdMk", p.URL)
			if approveErr != nil {
				return nil, approveErr
			}
			return &atlasexec.SchemaPlanApprove{
				URL:    "atlas://atlas-action/plans/pr-1-Rl4lBdMk",
				Link:   "https://gh.atlasgo.cloud/plan/pr-1-Rl4lBdMk",
				Status: "APPROVED",
			}, nil
		},
	}
	t.Setenv("GITHUB_TOKEN", "token")
	var (
		out = &bytes.Buffer{}
		scm = &mockSCM{baseURL: srv.URL}
		act = &mockAction{
			inputs: map[string]string{
				"from":   "sqlite://file?_fk=1&mode=memory",
				"config": "file://atlas.hcl",
				"env":    "test",
			},
			logger: slog.New(slog.NewTextHandler(out, &slog.HandlerOptions{
				ReplaceAttr: func(groups []string, a slog.Attr) slog.Attr {
					if a.Key == slog.TimeKey {
						return slog.String(slog.TimeKey, "NOW") // Fake time
					}
					return a
				},
			})),
			trigger: &atlasaction.TriggerContext{
				SCMType: atlasexec.SCMTypeGithub,
				SCMClient: func() (atlasaction.SCMClient, error) {
					return scm, nil
				},
				Repo:    "ariga/atlas-action",
				RepoURL: "https://github.com/ariga/atlas-action",
				Branch:  "g/feature-1",
				Commit:  "commit-id",
				PullRequest: &atlasaction.PullRequest{
					Number: 1,
					URL:    "https://github.com/ariga/atlas-action/pull/1",
					Commit: "commit-id",
				},
			},
		}
		ctx = context.Background()
	)
	// Multiple plans will fail with an error
	planFiles = []atlasexec.SchemaPlanFile{*planFile, *planFile}
	act.resetOutputs()
	act.trigger.Act = act
	newActs := func() *atlasaction.Actions {
		t.Helper()
		a, err := atlasaction.New(atlasaction.WithAction(act), atlasaction.WithAtlas(m))
		require.NoError(t, err)
		return a
	}
	require.ErrorContains(t, newActs().SchemaPlan(ctx), "found multiple schema plans, please approve or delete the existing plans")
	require.Equal(t, 0, act.summary, "No summaries generated")
	require.Equal(t, 0, commentCounter, "No more comments generated")
	require.Equal(t, 0, commentEdited, "No comment should be edited")

	// No changes
	planErr = errors.New("The current state is synced with the desired state, no changes to be made")
	planFiles = nil
	act.resetOutputs()
	require.NoError(t, newActs().SchemaPlan(ctx))
	require.Equal(t, 0, act.summary, "No summaries generated")
	require.Equal(t, 0, commentCounter, "Expected 1 comment generated")
	require.Equal(t, 0, commentEdited, "No comment should be edited")

	// No existing plan
	planErr = nil
	planFiles = nil
	planCalls = 0
	act.resetOutputs()
	require.NoError(t, newActs().SchemaPlan(ctx))
	require.Equal(t, 1, planCalls, "expected a single schema plan call")
	require.Equal(t, "", planprams.Name)
	require.Equal(t, `pr-1-{{ printf "%.8s" (base64url .FromHash) }}`, planprams.NameFormat)
	require.False(t, planprams.DryRun)
	require.Equal(t, 1, act.summary, "Expected 1 summary")
	require.Equal(t, 1, commentCounter, "Expected 1 comment generated")
	require.Equal(t, 0, commentEdited, "No comment should be edited")
	require.EqualValues(t, map[string]string{
		"plan":   "atlas://atlas-action/plans/pr-1-Rl4lBdMk",
		"status": "PENDING",
		"link":   "https://gh.atlasgo.cloud/plan/pr-1-Rl4lBdMk",
	}, act.output, "expected output with plan URL")

	// The directives are read from the pull request description the API returns, not the one of the event.
	scm.pr = &atlasaction.PullRequest{Number: 1, Body: "Text\n/atlas:txmode none\nText"}
	planCalls = 0
	act.resetOutputs()
	require.NoError(t, newActs().SchemaPlan(ctx))
	require.Equal(t, 1, planCalls, "expected a single schema plan call")
	require.Equal(t, 2, act.summary, "Expected 2 summary")
	require.Equal(t, []string{"atlas:txmode none"}, planprams.Directives)
	scm.pr = nil

	// Existing plan
	planFiles = []atlasexec.SchemaPlanFile{*planFile}
	act.resetOutputs()
	require.NoError(t, newActs().SchemaPlan(ctx))
	require.Equal(t, 3, act.summary, "Expected 3 summaries")
	require.Equal(t, 1, commentCounter, "No more comments generated")
	require.Equal(t, 2, commentEdited, "Expected comment to be edited")
	require.EqualValues(t, map[string]string{
		"plan":   "atlas://atlas-action/plans/pr-1-Rl4lBdMk",
		"status": "PENDING",
		"link":   "https://gh.atlasgo.cloud/plan/pr-1-Rl4lBdMk",
	}, act.output, "expected output with plan URL")

	// Check all logs output
	require.Equal(t, `time=NOW level=INFO msg="Found schema plan: atlas://atlas-action/plans/pr-1-Rl4lBdMk"
time=NOW level=INFO msg="Found schema plan: atlas://atlas-action/plans/pr-1-Rl4lBdMk"
time=NOW level=INFO msg="Schema plan does not exist, creating a new one with name format \"pr-1-{{ printf \\\"%.8s\\\" (base64url .FromHash) }}\""
time=NOW level=INFO msg="The current state is synced with the desired state, no changes to be made"
time=NOW level=INFO msg="Schema plan does not exist, creating a new one with name format \"pr-1-{{ printf \\\"%.8s\\\" (base64url .FromHash) }}\""
time=NOW level=INFO msg="Schema plan does not exist, creating a new one with name format \"pr-1-{{ printf \\\"%.8s\\\" (base64url .FromHash) }}\""
time=NOW level=INFO msg="Schema plan already exists, linting the plan \"pr-1-Rl4lBdMk\""
`, out.String())

	planFiles = nil
	act.resetOutputs()
	m.schemaPlan = func(context.Context, *atlasexec.SchemaPlanParams) (*atlasexec.SchemaPlan, error) {
		return &atlasexec.SchemaPlan{
			File: planFile,
			Lint: &atlasexec.SummaryReport{
				Files: []*atlasexec.FileReport{{Error: "destructive changes detected"}},
			},
		}, nil
	}
	require.EqualError(t, newActs().SchemaPlan(ctx), "`atlas schema plan` completed with lint errors:\ndestructive changes detected")
}

// FuzzPullRequestAtlasDirectives checks that a directive, which becomes a comment line of a migration, has only letters,
// digits, underscores, colons and spaces, whatever the description. Run with: go test -fuzz FuzzPullRequestAtlasDirectives
func FuzzPullRequestAtlasDirectives(f *testing.F) {
	for _, s := range []string{
		"/atlas:nolint destructive",
		"/atlas:txmode none\r\n/atlas:nolint\r\n",
		"/atlas:nolint destructive\rDROP TABLE users;",
		"/atlas:nolint x atlas:txmode none",
		"/atlas:nolint destructive */ DROP TABLE users; /*",
		"/atlas:nolint destructive\xe2\x80\xa8DROP TABLE users;",
	} {
		f.Add(s)
	}
	safe := regexp.MustCompile(`^atlas:(nolint|txmode)[A-Za-z0-9_ ]*$`)
	f.Fuzz(func(t *testing.T, body string) {
		ds, ignored := (&atlasaction.PullRequest{Body: body}).AtlasDirectives()
		for _, d := range ds {
			require.Regexp(t, safe, d)
		}
		// Each line that starts as a directive is taken or ignored.
		var n int
		for l := range strings.SplitSeq(body, "\n") {
			if strings.HasPrefix(strings.TrimSpace(l), "/atlas:") {
				n++
			}
		}
		require.Equal(t, n, len(ds)+len(ignored))
	})
}

func TestPullRequestAtlasDirectives(t *testing.T) {
	for _, tt := range []struct {
		body string
		ds   []string // The directives, if the body has any. Otherwise, its line is ignored.
	}{
		{body: "Text\n/atlas:nolint destructive\nText", ds: []string{"atlas:nolint destructive"}},
		{body: "Text\r\n/atlas:nolint destructive\r\n/atlas:txmode none\r\n", ds: []string{"atlas:nolint destructive", "atlas:txmode none"}},
		{body: "  /atlas:nolint destructive  ", ds: []string{"atlas:nolint destructive"}},
		{body: "/atlas:nolint", ds: []string{"atlas:nolint"}},
		{body: "/atlas:nolint DS102  destructive", ds: []string{"atlas:nolint DS102  destructive"}},
		{body: "/atlas:txmode file", ds: []string{"atlas:txmode file"}},
		// Lines that start as directives, but are not.
		{body: "/atlas:nolint destructive\rDROP TABLE users;"},
		{body: "/atlas:nolint destructive\vDROP TABLE users;"},
		{body: "/atlas:nolint destructive\x00DROP TABLE users;"},
		{body: "/atlas:nolint destructive\xc2\x85DROP TABLE users;"},     // NEL
		{body: "/atlas:nolint destructive\xe2\x80\xa8DROP TABLE users;"}, // LINE SEPARATOR
		{body: "/atlas:nolint\tdestructive"},
		{body: "/atlas:nolint destructive; DROP TABLE users;"},
		{body: "/atlas:nolint destructive — renames are reviewed"},
		{body: "/atlas:nolint x atlas:txmode none"}, // Atlas reads it as txmode.
		{body: "/atlas:txmode all"},
		{body: "/atlas:txmode none file"},
		{body: "/atlas:txmode"},
		{body: "/atlas:txmode: none"},
		{body: "/atlas:delimiter ;;"},
		{body: "/atlas:sensitive"},
		{body: "/atlas:txtar"},
		{body: "/atlas:"},
	} {
		ds, ignored := (&atlasaction.PullRequest{Body: tt.body}).AtlasDirectives()
		require.Equal(t, tt.ds, ds, "body %q", tt.body)
		if tt.ds == nil {
			require.Equal(t, []string{tt.body}, ignored, "body %q", tt.body)
		} else {
			require.Nil(t, ignored, "body %q", tt.body)
		}
	}
}

func TestSchemaPlanDirectives(t *testing.T) {
	const (
		alter = "-- Modify \"accounts\" table\nALTER TABLE \"accounts\" DROP COLUMN \"name\";\n"
		// The plan file as Atlas pulls it, with the migration of alter.
		pulled = `plan "pr-1-Rl4lBdMk" {
  from      = "ZnJvbQ=="
  to        = "dG8="
  migration = <<-SQL
  -- Modify "accounts" table
  ALTER TABLE "accounts" DROP COLUMN "name";
  SQL
}
`
	)
	plan := func(name, migration string) atlasexec.SchemaPlanFile {
		return atlasexec.SchemaPlanFile{
			Name:      name,
			URL:       "atlas://atlas-action/plans/" + name,
			Link:      "https://gh.atlasgo.cloud/plan/" + name,
			Status:    "PENDING",
			Migration: migration,
		}
	}
	// planFile is the plan file as Atlas pulls it. Decoding it fails on a missing or an extra attribute.
	type planFile struct {
		Plan struct {
			Name      string `hcl:"name,label"`
			From      string `hcl:"from"`
			To        string `hcl:"to"`
			Migration string `hcl:"migration"`
		} `hcl:"plan,block"`
	}
	parsePlan := func(t *testing.T, b []byte) (f planFile) {
		t.Helper()
		require.NoError(t, hclsimple.Decode("plan.hcl", b, nil, &f))
		return f
	}
	for _, tt := range []struct {
		name    string
		input   string                   // The name input.
		noPR    bool                     // The run is not of a pull request.
		scm     atlasexec.SCMType        // The SCM of the repository, if not GitHub.
		event   string                   // The description of the pull request in the event.
		api     string                   // The description of the pull request the API returns.
		apiErr  error                    // The error the API returns.
		plan    atlasexec.SchemaPlanFile // The plan of the change.
		pulled  string                   // The plan file, if not pulled.
		pushErr error                    // The error of the push.
		calls   []string                 // The Atlas commands the action runs.
		created []string                 // The directives of the created plan, if there is no plan of the change.
		pushed  string                   // The migration of the pushed plan.
		err     string
		log     string
	}{
		{
			name:   "directive added after the plan was created",
			api:    "Revert\n/atlas:nolint destructive",
			plan:   plan("pr-1-Rl4lBdMk", alter),
			calls:  []string{"list", "pull", "push", "lint"},
			pushed: "-- atlas:nolint destructive\n\n" + alter,
			log:    `msg="Adding the directives [\"atlas:nolint destructive\"] of the pull request description to the schema plan \"pr-1-Rl4lBdMk\""`,
		},
		{
			name:  "directive in the plan",
			api:   "/atlas:nolint destructive",
			plan:  plan("pr-1-Rl4lBdMk", "-- atlas:nolint destructive\n\n"+alter),
			calls: []string{"list", "lint"},
		},
		{
			name:   "indented directive, that Atlas does not read",
			api:    "/atlas:nolint destructive",
			plan:   plan("pr-1-Rl4lBdMk", "  -- atlas:nolint destructive\n\n"+alter),
			pulled: strings.Replace(pulled, "  -- Modify", "    -- atlas:nolint destructive\n\n  -- Modify", 1),
			calls:  []string{"list", "pull", "push", "lint"},
			pushed: "-- atlas:nolint destructive\n\n  -- atlas:nolint destructive\n\n" + alter,
		},
		{
			name:  "directive in the plan with other spacing",
			api:   "/atlas:nolint  destructive",
			plan:  plan("pr-1-Rl4lBdMk", "--  atlas:nolint destructive\n\n"+alter),
			calls: []string{"list", "lint"},
		},
		{
			name:   "directive of the statement, not of the plan",
			api:    "/atlas:nolint destructive",
			plan:   plan("pr-1-Rl4lBdMk", "-- atlas:nolint destructive\n"+alter),
			pulled: strings.Replace(pulled, "  -- Modify", "  -- atlas:nolint destructive\n  -- Modify", 1),
			calls:  []string{"list", "pull", "push", "lint"},
			pushed: "-- atlas:nolint destructive\n\n-- atlas:nolint destructive\n" + alter,
		},
		{
			name:   "second directive",
			api:    "/atlas:nolint destructive\n/atlas:txmode none",
			plan:   plan("pr-1-Rl4lBdMk", "-- atlas:nolint destructive\n\n"+alter),
			pulled: strings.Replace(pulled, "  -- Modify", "  -- atlas:nolint destructive\n\n  -- Modify", 1),
			calls:  []string{"list", "pull", "push", "lint"},
			pushed: "-- atlas:txmode none\n-- atlas:nolint destructive\n\n" + alter,
		},
		{
			name:   "second nolint directive",
			api:    "/atlas:nolint destructive\n/atlas:nolint incompatible",
			plan:   plan("pr-1-Rl4lBdMk", "-- atlas:nolint destructive\n\n"+alter),
			pulled: strings.Replace(pulled, "  -- Modify", "  -- atlas:nolint destructive\n\n  -- Modify", 1),
			calls:  []string{"list", "pull", "push", "lint"},
			pushed: "-- atlas:nolint incompatible\n-- atlas:nolint destructive\n\n" + alter,
		},
		{
			name:  "directive with another value in the plan",
			api:   "/atlas:txmode none",
			plan:  plan("pr-1-Rl4lBdMk", "-- atlas:txmode file\n\n"+alter),
			calls: []string{"list"},
			err:   `failed to add directives to the schema plan "pr-1-Rl4lBdMk": the plan has the directive "atlas:txmode file", other than "atlas:txmode none" of the pull request description: change it in the plan, or delete the plan, and run the action again`,
		},
		{
			name:   "directive with another value in the plan since it was listed",
			api:    "/atlas:txmode none",
			plan:   plan("pr-1-Rl4lBdMk", alter),
			pulled: strings.Replace(pulled, "  -- Modify", "  -- atlas:txmode file\n\n  -- Modify", 1),
			calls:  []string{"list", "pull"},
			err:    `failed to add directives to the schema plan "pr-1-Rl4lBdMk": the plan has the directive "atlas:txmode file", other than "atlas:txmode none" of the pull request description: change it in the plan, or delete the plan, and run the action again`,
		},
		{
			name: "txmode directives with other values",
			api:  "/atlas:txmode none\n/atlas:txmode file",
			plan: plan("pr-1-Rl4lBdMk", alter),
			err:  `the pull request description has the directives "atlas:txmode none" and "atlas:txmode file", and Atlas takes one txmode`,
		},
		{
			name:  "txmode directive in the plan",
			api:   "/atlas:txmode file",
			plan:  plan("pr-1-Rl4lBdMk", "-- atlas:txmode file\n\n"+alter),
			calls: []string{"list", "lint"},
		},
		{
			name:  "nolint arguments the plan has",
			api:   "/atlas:nolint DS102 destructive",
			plan:  plan("pr-1-Rl4lBdMk", "-- atlas:nolint destructive\n-- atlas:nolint incompatible DS102\n\n"+alter),
			calls: []string{"list", "lint"},
		},
		{
			name:   "nolint arguments the plan does not have",
			api:    "/atlas:nolint destructive DS102\n/atlas:nolint DS102 DS103 DS103",
			plan:   plan("pr-1-Rl4lBdMk", "-- atlas:nolint destructive\n\n"+alter),
			pulled: strings.Replace(pulled, "  -- Modify", "  -- atlas:nolint destructive\n\n  -- Modify", 1),
			calls:  []string{"list", "pull", "push", "lint"},
			pushed: "-- atlas:nolint DS102\n-- atlas:nolint DS103\n-- atlas:nolint destructive\n\n" + alter,
			log:    `msg="Adding the directives [\"atlas:nolint DS102\" \"atlas:nolint DS103\"] of the pull request description to the schema plan \"pr-1-Rl4lBdMk\""`,
		},
		{
			name:  "nolint in a plan that skips all checks",
			api:   "/atlas:nolint destructive",
			plan:  plan("pr-1-Rl4lBdMk", "-- atlas:nolint\n\n"+alter),
			calls: []string{"list", "lint"},
		},
		{
			name:   "nolint without arguments in a plan with nolint arguments",
			api:    "/atlas:nolint",
			plan:   plan("pr-1-Rl4lBdMk", "-- atlas:nolint destructive\n\n"+alter),
			pulled: strings.Replace(pulled, "  -- Modify", "  -- atlas:nolint destructive\n\n  -- Modify", 1),
			calls:  []string{"list", "pull", "push", "lint"},
			pushed: "-- atlas:nolint\n-- atlas:nolint destructive\n\n" + alter,
		},
		{
			name:   "nolint with and without arguments",
			api:    "/atlas:nolint destructive\n/atlas:nolint\n/atlas:nolint",
			plan:   plan("pr-1-Rl4lBdMk", alter),
			calls:  []string{"list", "pull", "push", "lint"},
			pushed: "-- atlas:nolint\n\n" + alter,
		},
		{
			name:   "nolint of the first statement, not of the plan",
			api:    "/atlas:nolint DS103",
			plan:   plan("pr-1-Rl4lBdMk", "-- atlas:nolint DS103\n"+alter),
			pulled: strings.Replace(pulled, "  -- Modify", "  -- atlas:nolint DS103\n  -- Modify", 1),
			calls:  []string{"list", "pull", "push", "lint"},
			pushed: "-- atlas:nolint DS103\n\n-- atlas:nolint DS103\n" + alter,
		},
		{
			name:   "plan changed since it was listed",
			api:    "/atlas:nolint destructive",
			plan:   plan("pr-1-Rl4lBdMk", alter),
			pulled: strings.Replace(pulled, "  SQL\n", "  -- Added by a reviewer\n  SELECT 1;\n  SQL\n", 1),
			calls:  []string{"list", "pull"},
			err:    `failed to add directives to the schema plan "pr-1-Rl4lBdMk": the migration of the plan changed since it was listed, or does not pull as it is, for example, with Unicode text that is not in NFC form: run the action again, and if it fails again, delete the plan, which drops the edits made to it, and run the action again`,
		},
		{
			name:   "plan without a final newline, that the pull adds",
			api:    "/atlas:nolint destructive",
			plan:   plan("pr-1-Rl4lBdMk", strings.TrimSuffix(alter, "\n")),
			calls:  []string{"list", "pull", "push", "lint"},
			pushed: "-- atlas:nolint destructive\n\n" + strings.TrimSuffix(alter, "\n"),
		},
		{
			name:   "plan with Unicode text not in NFC form",
			api:    "/atlas:nolint destructive",
			plan:   plan("pr-1-Rl4lBdMk", alter+"SELECT 'Cafe\u0301';\n"),
			pulled: strings.Replace(pulled, "  SQL\n", "  SELECT 'Cafe\u0301';\n  SQL\n", 1),
			calls:  []string{"list", "pull"},
			err:    `failed to add directives to the schema plan "pr-1-Rl4lBdMk": the migration of the plan changed since it was listed, or does not pull as it is, for example, with Unicode text that is not in NFC form: run the action again, and if it fails again, delete the plan, which drops the edits made to it, and run the action again`,
		},
		{
			name:  "directive Atlas reads after other text",
			api:   "/atlas:nolint destructive",
			plan:  plan("pr-1-Rl4lBdMk", "-- set atlas:nolint destructive\n\n"+alter),
			calls: []string{"list", "lint"},
		},
		{
			name:   "directive in a header Atlas does not read",
			api:    "/atlas:nolint destructive",
			plan:   plan("pr-1-Rl4lBdMk", "-- atlas:nolint destructive\r\n\r\n"+alter),
			pulled: strings.Replace(pulled, "  -- Modify", "  -- atlas:nolint destructive\r\n\r\n  -- Modify", 1),
			calls:  []string{"list", "pull", "push", "lint"},
			pushed: "-- atlas:nolint destructive\n\n-- atlas:nolint destructive\r\n\r\n" + alter,
		},
		{
			name:   "pulled plan without migration",
			api:    "/atlas:nolint destructive",
			plan:   plan("pr-1-Rl4lBdMk", alter),
			pulled: "plan \"pr-1-Rl4lBdMk\" {\n  from = \"a\"\n}\n",
			calls:  []string{"list", "pull"},
			err:    `failed to add directives to the schema plan "pr-1-Rl4lBdMk": plan.hcl:1,22-22: Missing required argument; The argument "migration" is required, but no definition was found.`,
		},
		{
			name:  "line with a carriage return",
			api:   "/atlas:nolint destructive\rCREATE TABLE injected (id int);",
			plan:  plan("pr-1-Rl4lBdMk", alter),
			calls: []string{"list", "lint"},
			log:   `level=WARN msg="Ignoring the lines [\"/atlas:nolint destructive\\rCREATE TABLE injected (id int);\"] of the pull request description`,
		},
		{
			name:  "line Atlas reads as another directive",
			api:   "/atlas:nolint x atlas:txmode none",
			plan:  plan("pr-1-Rl4lBdMk", "-- atlas:txmode file\n\n"+alter),
			calls: []string{"list", "lint"},
			log:   `level=WARN msg="Ignoring the lines [\"/atlas:nolint x atlas:txmode none\"] of the pull request description`,
		},
		{
			name:   "directive added to the plan since it was listed",
			api:    "/atlas:nolint destructive",
			plan:   plan("pr-1-Rl4lBdMk", alter),
			pulled: strings.Replace(pulled, "  -- Modify", "  -- atlas:nolint destructive\n\n  -- Modify", 1),
			calls:  []string{"list", "pull", "lint"},
		},
		{
			name:   "directives in the order of the description, once",
			api:    "/atlas:txmode none\n/atlas:nolint destructive\n/atlas:txmode none",
			plan:   plan("pr-1-Rl4lBdMk", alter),
			calls:  []string{"list", "pull", "push", "lint"},
			pushed: "-- atlas:txmode none\n-- atlas:nolint destructive\n\n" + alter,
		},
		{
			name:  "directive that Atlas does not parse",
			api:   "/atlas:txmode: none",
			plan:  plan("pr-1-Rl4lBdMk", alter),
			calls: []string{"list", "lint"},
			log:   `level=WARN msg="Ignoring the lines [\"/atlas:txmode: none\"] of the pull request description`,
		},
		{
			name:   "comments of the plan before a blank line",
			api:    "/atlas:nolint destructive",
			plan:   plan("pr-1-Rl4lBdMk", "-- Edited by a reviewer\n\n"+alter),
			pulled: strings.Replace(pulled, "  -- Modify", "  -- Edited by a reviewer\n\n  -- Modify", 1),
			calls:  []string{"list", "pull", "push", "lint"},
			pushed: "-- atlas:nolint destructive\n-- Edited by a reviewer\n\n" + alter,
		},
		{
			name: "migration with template sequences, quotes and backslashes",
			api:  "/atlas:nolint destructive",
			plan: plan("pr-1-Rl4lBdMk", "SELECT '${a}', '%{b}', 'c\"d', 'e\\f';\n"),
			pulled: `plan "pr-1-Rl4lBdMk" {
  from      = "ZnJvbQ=="
  to        = "dG8="
  migration = <<-SQL
  SELECT '$${a}', '%%{b}', 'c"d', 'e\f';
  SQL
}
`,
			calls:  []string{"list", "pull", "push", "lint"},
			pushed: "-- atlas:nolint destructive\n\nSELECT '${a}', '%{b}', 'c\"d', 'e\\f';\n",
		},
		{
			name:   "re-run of an event without the directive",
			event:  "Revert",
			api:    "Revert\n/atlas:nolint destructive",
			plan:   plan("pr-1-Rl4lBdMk", alter),
			calls:  []string{"list", "pull", "push", "lint"},
			pushed: "-- atlas:nolint destructive\n\n" + alter,
		},
		{
			name:   "description not read from the API",
			event:  "/atlas:nolint destructive",
			apiErr: errors.New("unexpected status code 403"),
			plan:   plan("pr-1-Rl4lBdMk", alter),
			calls:  []string{"list", "pull", "push", "lint"},
			pushed: "-- atlas:nolint destructive\n\n" + alter,
			log:    `level=WARN msg="Failed to read the pull request description, using the one the CI provided: unexpected status code 403"`,
		},
		{
			name:   "plan of the name input",
			input:  "my-plan",
			api:    "/atlas:nolint destructive",
			plan:   plan("my-plan", alter),
			pulled: strings.Replace(pulled, "pr-1-Rl4lBdMk", "my-plan", 1),
			calls:  []string{"list", "pull", "push", "lint"},
			pushed: "-- atlas:nolint destructive\n\n" + alter,
		},
		{
			name:  "plan of another pull request",
			api:   "/atlas:nolint destructive",
			plan:  plan("pr-12-Rl4lBdMk", alter),
			calls: []string{"list", "lint"},
			log:   `level=WARN msg="The schema plan \"pr-12-Rl4lBdMk\" for this change was not created by this pull request, so the directives [\"atlas:nolint destructive\"] of its description are not added to it: to apply them, delete the plan (atlas schema plan rm --url atlas://atlas-action/plans/pr-12-Rl4lBdMk), or add them to it, and run the action again"`,
		},
		{
			name:  "plan of the pull request, other than the name input",
			input: "my-plan",
			api:   "/atlas:nolint destructive",
			plan:  plan("pr-1-Rl4lBdMk", alter),
			calls: []string{"list", "lint"},
			log:   `level=WARN msg="The schema plan \"pr-1-Rl4lBdMk\" for this change was not created by this pull request`,
		},
		{
			name:    "push fails",
			api:     "/atlas:nolint destructive",
			plan:    plan("pr-1-Rl4lBdMk", alter),
			pushErr: errors.New("push failed"),
			calls:   []string{"list", "pull", "push"},
			pushed:  "-- atlas:nolint destructive\n\n" + alter,
			err:     `failed to add directives to the schema plan "pr-1-Rl4lBdMk": push failed`,
		},
		{
			name:  "no directives",
			api:   "Revert",
			plan:  plan("pr-1-Rl4lBdMk", alter),
			calls: []string{"list", "lint"},
		},
		{
			name:   "repository not on GitHub",
			scm:    atlasexec.SCMTypeGitlab,
			event:  "/atlas:nolint destructive",
			api:    "/atlas:txmode none",
			plan:   plan("pr-1-Rl4lBdMk", alter),
			calls:  []string{"list", "pull", "push", "lint"},
			pushed: "-- atlas:nolint destructive\n\n" + alter,
		},
		{
			name:    "plan created with the directives Atlas takes, each once",
			api:     "/atlas:nolint destructive\n/atlas:nolint\n/atlas:txmode none\n/atlas:txmode none",
			calls:   []string{"list", "plan"},
			created: []string{"atlas:nolint", "atlas:txmode none"},
		},
		{
			name:    "plan created with nolint arguments, each once",
			api:     "/atlas:nolint DS102  destructive\n/atlas:nolint destructive",
			calls:   []string{"list", "plan"},
			created: []string{"atlas:nolint DS102 destructive"},
		},
		{
			name:  "no pull request",
			noPR:  true,
			plan:  plan("ref-commit-i-Rl4lBdMk", "-- atlas:nolint destructive\n\n"+alter),
			calls: []string{"list", "lint"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var (
				calls   []string
				created []string
				pushed  []byte
				out     = &bytes.Buffer{}
				m       = &mockAtlas{
					schemaPlanList: func(_ context.Context, p *atlasexec.SchemaPlanListParams) ([]atlasexec.SchemaPlanFile, error) {
						calls = append(calls, "list")
						if tt.plan.Name == "" {
							return nil, nil
						}
						return []atlasexec.SchemaPlanFile{tt.plan}, nil
					},
					schemaPlan: func(_ context.Context, p *atlasexec.SchemaPlanParams) (*atlasexec.SchemaPlan, error) {
						calls = append(calls, "plan")
						created = p.Directives
						return &atlasexec.SchemaPlan{File: &atlasexec.SchemaPlanFile{Name: "pr-1-Rl4lBdMk", URL: "atlas://atlas-action/plans/pr-1-Rl4lBdMk", Status: "PENDING"}, Lint: &atlasexec.SummaryReport{}}, nil
					},
					schemaPlanPull: func(_ context.Context, p *atlasexec.SchemaPlanPullParams) (string, error) {
						calls = append(calls, "pull")
						require.Equal(t, tt.plan.URL, p.URL)
						require.Equal(t, "test", p.Env)
						return cmp.Or(tt.pulled, pulled), nil
					},
					schemaPlanPush: func(_ context.Context, p *atlasexec.SchemaPlanPushParams) (string, error) {
						calls = append(calls, "push")
						require.True(t, p.Pending, "the push must keep the plan pending, or it approves it")
						require.Equal(t, "test", p.Env)
						require.Equal(t, "atlas://atlas-action", p.Repo)
						require.Equal(t, []string{"atlas://atlas-action"}, p.From)
						require.Equal(t, []string{"file://schema.sql"}, p.To)
						require.Equal(t, "sqlite://dev?mode=memory", p.DevURL)
						name, ok := strings.CutPrefix(p.File, "file://")
						require.True(t, ok, p.File)
						b, err := os.ReadFile(filepath.FromSlash(name))
						require.NoError(t, err)
						pushed = b
						return "", tt.pushErr
					},
					schemaPlanLint: func(_ context.Context, p *atlasexec.SchemaPlanLintParams) (*atlasexec.SchemaPlan, error) {
						calls = append(calls, "lint")
						require.Equal(t, tt.plan.URL, p.File)
						return &atlasexec.SchemaPlan{File: &tt.plan, Lint: &atlasexec.SummaryReport{}}, nil
					},
				}
				tc = &atlasaction.TriggerContext{
					SCMType: cmp.Or(tt.scm, atlasexec.SCMTypeGithub),
					SCMClient: func() (atlasaction.SCMClient, error) {
						return &mockSCM{pr: &atlasaction.PullRequest{Number: 1, Body: tt.api}, prErr: tt.apiErr}, nil
					},
					Repo:    "ariga/atlas-action",
					RepoURL: "https://github.com/ariga/atlas-action",
					Branch:  "revert",
					Commit:  "commit-id",
				}
				act = &mockAction{
					trigger: tc,
					inputs: map[string]string{
						"env":         "test",
						"dev-url":     "sqlite://dev?mode=memory",
						"from":        "atlas://atlas-action",
						"to":          "file://schema.sql",
						"schema-name": "atlas-action",
						"name":        tt.input,
					},
					logger: slog.New(slog.NewTextHandler(out, &slog.HandlerOptions{
						ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
							if a.Key == slog.TimeKey {
								return slog.Attr{}
							}
							return a
						},
					})),
				}
			)
			if !tt.noPR {
				tc.PullRequest = &atlasaction.PullRequest{Number: 1, Body: tt.event}
			}
			run := func() error {
				a, err := atlasaction.New(atlasaction.WithAction(act), atlasaction.WithAtlas(m))
				require.NoError(t, err)
				return a.SchemaPlan(context.Background())
			}
			err := run()
			if tt.err != "" {
				require.EqualError(t, err, tt.err)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tt.calls, calls)
			require.Equal(t, tt.created, created)
			require.Contains(t, out.String(), tt.log)
			if tt.pushed == "" {
				require.Nil(t, pushed)
				return
			}
			// The pushed plan keeps the name and the other attributes of the pulled one.
			want := parsePlan(t, []byte(cmp.Or(tt.pulled, pulled)))
			want.Plan.Migration = tt.pushed
			require.Equal(t, want, parsePlan(t, pushed))
			if tt.err != "" {
				return
			}
			// Once the plan has the directives, the next run leaves it as is.
			tt.plan.Migration, calls = tt.pushed, nil
			require.NoError(t, run())
			require.Equal(t, []string{"list", "lint"}, calls)
		})
	}
}

func TestSchemaPlanNameInputs(t *testing.T) {
	newActs := func(t *testing.T, act *mockAction, atlas *mockAtlas) *atlasaction.Actions {
		t.Helper()
		act.trigger.Act = act
		a, err := atlasaction.New(atlasaction.WithAction(act), atlasaction.WithAtlas(atlas))
		require.NoError(t, err)
		return a
	}
	newAction := func(inputs map[string]string) *mockAction {
		return &mockAction{
			inputs: inputs,
			trigger: &atlasaction.TriggerContext{
				Repo:    "ariga/atlas-action",
				RepoURL: "https://github.com/ariga/atlas-action",
				Branch:  "feature/name-format",
				Commit:  "deadbeefcafebabe",
				SCMClient: func() (atlasaction.SCMClient, error) {
					return &mockSCM{}, nil
				},
			},
		}
	}
	newPlan := func() *atlasexec.SchemaPlan {
		return &atlasexec.SchemaPlan{
			File: &atlasexec.SchemaPlanFile{
				Name:   "generated-plan",
				URL:    "atlas://atlas-action/plans/generated-plan",
				Link:   "https://gh.atlasgo.cloud/plan/generated-plan",
				Status: "PENDING",
			},
			Lint: &atlasexec.SummaryReport{Files: []*atlasexec.FileReport{}},
		}
	}
	t.Run("explicit name", func(t *testing.T) {
		var (
			calls  int
			params *atlasexec.SchemaPlanParams
		)
		atlas := &mockAtlas{
			schemaPlanList: func(context.Context, *atlasexec.SchemaPlanListParams) ([]atlasexec.SchemaPlanFile, error) {
				return nil, nil
			},
			schemaPlan: func(_ context.Context, p *atlasexec.SchemaPlanParams) (*atlasexec.SchemaPlan, error) {
				calls++
				params = p
				return newPlan(), nil
			},
		}
		act := newAction(map[string]string{
			"config": "file://atlas.hcl",
			"env":    "test",
			"name":   "custom-plan",
		})
		require.NoError(t, newActs(t, act, atlas).SchemaPlan(context.Background()))
		require.Equal(t, 1, calls)
		require.Equal(t, "custom-plan", params.Name)
		require.Equal(t, "", params.NameFormat)
		require.False(t, params.DryRun)
		require.True(t, params.Pending)
	})
	t.Run("default branch name format", func(t *testing.T) {
		var (
			calls  int
			params *atlasexec.SchemaPlanParams
		)
		atlas := &mockAtlas{
			schemaPlanList: func(context.Context, *atlasexec.SchemaPlanListParams) ([]atlasexec.SchemaPlanFile, error) {
				return nil, nil
			},
			schemaPlan: func(_ context.Context, p *atlasexec.SchemaPlanParams) (*atlasexec.SchemaPlan, error) {
				calls++
				params = p
				return newPlan(), nil
			},
		}
		act := newAction(map[string]string{
			"config": "file://atlas.hcl",
			"env":    "test",
		})
		require.NoError(t, newActs(t, act, atlas).SchemaPlan(context.Background()))
		require.Equal(t, 1, calls)
		require.Equal(t, "", params.Name)
		require.Equal(t, `ref-deadbeef-{{ printf "%.8s" (base64url .FromHash) }}`, params.NameFormat)
		require.False(t, params.DryRun)
		require.True(t, params.Pending)
	})
}

func TestSchemaPlanApprove(t *testing.T) {
	h := http.NewServeMux()
	h.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		t.Fatalf("unexpected request: %s %s", r.Method, r.URL)
	})
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	planFile := &atlasexec.SchemaPlanFile{
		Name:     "pr-1-Rl4lBdMk",
		FromHash: "ufnTS7NrAgkvQlxbpnSxj119MAPGNqVj0i3Eelv+iLc=", // Used as comment marker
		ToHash:   "Rl4lBdMkvFoGQ4xu+3sYCeogTVnamJ7bmDoq9pMXcjw=",
		URL:      "atlas://atlas-action/plans/pr-1-Rl4lBdMk",
		Link:     "https://gh.atlasgo.cloud/plan/pr-1-Rl4lBdMk",
		Status:   "PENDING",
	}
	var planFiles []atlasexec.SchemaPlanFile
	var approveErr error
	m := &mockAtlas{
		schemaPlanList: func(_ context.Context, p *atlasexec.SchemaPlanListParams) ([]atlasexec.SchemaPlanFile, error) {
			return planFiles, nil
		},
		schemaPlanApprove: func(_ context.Context, p *atlasexec.SchemaPlanApproveParams) (*atlasexec.SchemaPlanApprove, error) {
			require.Equal(t, "file://atlas.hcl", p.ConfigURL)
			require.Equal(t, "atlas://atlas-action/plans/pr-1-Rl4lBdMk", p.URL)
			if approveErr != nil {
				return nil, approveErr
			}
			return &atlasexec.SchemaPlanApprove{
				URL:    "atlas://atlas-action/plans/pr-1-Rl4lBdMk",
				Link:   "https://gh.atlasgo.cloud/plan/pr-1-Rl4lBdMk",
				Status: "APPROVED",
			}, nil
		},
	}
	t.Setenv("GITHUB_TOKEN", "token")
	out := &bytes.Buffer{}
	act := &mockAction{
		inputs: map[string]string{
			// "schema-name": "atlas://atlas-action",
			"from":   "sqlite://file?_fk=1&mode=memory",
			"config": "file://atlas.hcl",
			"env":    "test",
		},
		logger: slog.New(slog.NewTextHandler(out, &slog.HandlerOptions{
			ReplaceAttr: func(groups []string, a slog.Attr) slog.Attr {
				if a.Key == slog.TimeKey {
					return slog.String(slog.TimeKey, "NOW") // Fake time
				}
				return a
			},
		})),
		trigger: &atlasaction.TriggerContext{
			SCMType: atlasexec.SCMTypeGithub,
			SCMClient: func() (atlasaction.SCMClient, error) {
				return &mockSCM{baseURL: srv.URL, comments: make(map[string]struct{})}, nil
			},
			Repo:    "ariga/atlas-action",
			RepoURL: "https://github.com/ariga/atlas-action",
			Branch:  "g/feature-1",
			Commit:  "commit-id",
		},
	}
	ctx := context.Background()
	// Multiple plans will fail with an error
	planFiles = []atlasexec.SchemaPlanFile{*planFile, *planFile}
	act.resetOutputs()
	newActs := func() *atlasaction.Actions {
		t.Helper()
		a, err := atlasaction.New(atlasaction.WithAction(act), atlasaction.WithAtlas(m))
		require.NoError(t, err)
		return a
	}
	require.ErrorContains(t, newActs().SchemaPlanApprove(ctx), "found multiple schema plans, please approve or delete the existing plans")
	require.Equal(t, 0, act.summary, "Expected 0 summary")

	// Trigger with no pull request, master branch
	planFiles = []atlasexec.SchemaPlanFile{*planFile}
	act.trigger.PullRequest = nil
	act.trigger.Branch = "master"
	act.resetOutputs()
	require.NoError(t, newActs().SchemaPlanApprove(ctx))
	require.Equal(t, 0, act.summary, "No more summaries generated")
	require.EqualValues(t, map[string]string{
		"plan":   "atlas://atlas-action/plans/pr-1-Rl4lBdMk",
		"status": "APPROVED",
		"link":   "https://gh.atlasgo.cloud/plan/pr-1-Rl4lBdMk",
	}, act.output, "expected output with plan URL")

	// No pending plan
	planFiles = nil
	act.resetOutputs()
	require.NoError(t, newActs().SchemaPlanApprove(ctx))
	require.Equal(t, 0, act.summary, "No more summaries generated")
	require.EqualValues(t, map[string]string{}, act.output, "expected output with plan URL")

	// Check all logs output
	require.Equal(t, `time=NOW level=INFO msg="No plan URL provided, searching for the pending plan"
time=NOW level=INFO msg="Found schema plan: atlas://atlas-action/plans/pr-1-Rl4lBdMk"
time=NOW level=INFO msg="Found schema plan: atlas://atlas-action/plans/pr-1-Rl4lBdMk"
time=NOW level=INFO msg="No plan URL provided, searching for the pending plan"
time=NOW level=INFO msg="Schema plan approved successfully: https://gh.atlasgo.cloud/plan/pr-1-Rl4lBdMk"
time=NOW level=INFO msg="No plan URL provided, searching for the pending plan"
time=NOW level=INFO msg="No pending schema plan found. If this commit has schema changes and no approved plan exists, `+"`schema/apply`"+` will fail. Re-run the schema/plan step to create a new plan"
`, out.String())

	// Without the plan input, plans named as deployment plans are skipped.
	const (
		deployPlan = "commit-c0ffee12-0f9e8d7c" // Created by schema/apply.
		prPlan     = "pr-2-3RRRcLHF"
		refPlan    = "ref-c0ffee12-ufnTS7Nr"
	)
	planURL := func(name string) string { return "atlas://app/plans/" + name }
	for _, tt := range []struct {
		name     string
		plan     string   // The plan input.
		pending  []string // The pending plans of the transition.
		listErr  error    // The error of listing them.
		approved string   // The approved plan, if any.
		err, log string   // The error and a log line, if any.
	}{
		{
			name:     "deploy plan",
			pending:  []string{deployPlan, prPlan},
			approved: prPlan,
			log:      "Skipping schema plan atlas://app/plans/commit-c0ffee12-0f9e8d7c: by its name, schema/apply created it for a deployment, so it is approved only through the plan input",
		},
		{
			name:    "only a deploy plan",
			pending: []string{deployPlan},
			log:     `No schema plan was approved. To approve one of the plans above, approve it in Atlas Cloud or with \"atlas schema plan approve --url <plan>\", or set the plan input to its URL`,
		},
		{
			name:     "plan created outside a pull request",
			pending:  []string{refPlan},
			approved: refPlan,
		},
		{
			name:     "plan input",
			plan:     planURL(deployPlan),
			approved: deployPlan,
		},
		{
			name:    "schema repository not created yet",
			listErr: errors.New("Error: schema \"app\" was not found\n"),
			log:     `No schema plan to approve: the schema repository \"app\" was not found. On the first merge of a new project, the schema/push step creates it`,
		},
		{
			name:    "database schema not found",
			listErr: errors.New("Error: postgres: schema \"public\" was not found\n"),
			err:     "failed to list schema plans: Error: postgres: schema \"public\" was not found\n",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var (
				approved []string
				out      = &bytes.Buffer{}
			)
			m := &mockAtlas{
				schemaPlanList: func(_ context.Context, p *atlasexec.SchemaPlanListParams) ([]atlasexec.SchemaPlanFile, error) {
					require.True(t, p.Pending)
					var files []atlasexec.SchemaPlanFile
					for _, n := range tt.pending {
						files = append(files, atlasexec.SchemaPlanFile{Name: n, URL: planURL(n), Status: "PENDING"})
					}
					return files, tt.listErr
				},
				schemaPlanApprove: func(_ context.Context, p *atlasexec.SchemaPlanApproveParams) (*atlasexec.SchemaPlanApprove, error) {
					approved = append(approved, p.URL)
					return &atlasexec.SchemaPlanApprove{URL: p.URL, Status: "APPROVED"}, nil
				},
			}
			act := &mockAction{
				inputs: map[string]string{"config": "file://atlas.hcl", "env": "test", "plan": tt.plan},
				logger: slog.New(slog.NewTextHandler(out, nil)),
				trigger: &atlasaction.TriggerContext{
					SCMType: atlasexec.SCMTypeGithub,
					Branch:  "master",
					Commit:  "c0ffee1234",
				},
			}
			a, err := atlasaction.New(atlasaction.WithAction(act), atlasaction.WithAtlas(m))
			require.NoError(t, err)
			err = a.SchemaPlanApprove(context.Background())
			if tt.err != "" {
				require.EqualError(t, err, tt.err)
			} else {
				require.NoError(t, err)
			}
			if tt.approved != "" {
				require.Equal(t, []string{planURL(tt.approved)}, approved)
				require.Equal(t, planURL(tt.approved), act.output["plan"])
			} else {
				require.Empty(t, approved)
				require.Empty(t, act.output)
			}
			require.Contains(t, out.String(), tt.log)
		})
	}
}

type (
	mockAction struct {
		trigger *atlasaction.TriggerContext // trigger context
		inputs  map[string]string           // input values
		output  map[string]string           // step's output
		summary int                         // step summaries
		logger  *slog.Logger                // logger
		fatal   bool                        // fatal called
	}
	mockSCM struct {
		baseURL  string
		comments map[string]struct{}
		pr       *atlasaction.PullRequest // PullRequest returns it, if set.
		prErr    error                    // PullRequest fails with it, if set.
	}
)

// MigrateApply implements atlasaction.Reporter.
func (m *mockAction) MigrateApply(context.Context, *atlasexec.MigrateApply) {
	m.summary++
}

// MigrateLint implements atlasaction.Reporter.
func (m *mockAction) MigrateLint(context.Context, *atlasexec.SummaryReport) {
	m.summary++

}

// SchemaApply implements atlasaction.Reporter.
func (m *mockAction) SchemaApply(context.Context, *atlasexec.SchemaApply) {
	m.summary++
}

// SchemaPlan implements atlasaction.Reporter.
func (m *mockAction) SchemaPlan(context.Context, *atlasexec.SchemaPlan) {
	m.summary++
}

var _ atlasaction.Action = (*mockAction)(nil)
var _ atlasaction.Reporter = (*mockAction)(nil)
var _ atlasaction.SCMClient = (*mockSCM)(nil)

func (m *mockAction) resetOutputs() {
	m.output = map[string]string{}
}

// GetType implements Action.
func (m *mockAction) GetType() atlasexec.TriggerType {
	return atlasexec.TriggerTypeGithubAction
}

// Getenv implements Action.
func (m *mockAction) Getenv(e string) string {
	return os.Getenv(e)
}

// GetTriggerContext implements Action.
func (m *mockAction) GetTriggerContext(context.Context) (*atlasaction.TriggerContext, error) {
	if m.trigger != nil && m.trigger.SCMClient == nil {
		m.trigger.SCMClient = func() (atlasaction.SCMClient, error) {
			return &mockSCM{}, nil
		}
	}
	return m.trigger, nil
}

// GetInput implements Action.
func (m *mockAction) GetInput(name string) string {
	return m.inputs[name]
}

// SetOutput implements Action.
func (m *mockAction) SetOutput(name, value string) {
	if m.output == nil {
		m.output = make(map[string]string)
	}
	m.output[name] = value
}

// Infof implements Action.
func (m *mockAction) Infof(msg string, args ...interface{}) {
	if m.logger != nil {
		m.logger.Info(fmt.Sprintf(msg, args...))
	}
}

// Warningf implements Action.
func (m *mockAction) Warningf(msg string, args ...interface{}) {
	if m.logger != nil {
		m.logger.Warn(fmt.Sprintf(msg, args...))
	}
}

// Errorf implements Action.
func (m *mockAction) Errorf(msg string, args ...interface{}) {
	if m.logger != nil {
		m.logger.Error(fmt.Sprintf(msg, args...))
	}
}

// Fatalf implements Action.
func (m *mockAction) Fatalf(msg string, args ...interface{}) {
	m.Errorf(msg, args...)
	m.fatal = true // Mark fatal called
}

func (m *mockSCM) PullRequest(context.Context, int) (*atlasaction.PullRequest, error) {
	switch {
	case m.prErr != nil:
		return nil, m.prErr
	case m.pr != nil:
		return m.pr, nil
	}
	return &atlasaction.PullRequest{
		Number: 1,
		URL:    "https://host/path",
		Body:   "body",
		Commit: "sha",
		Ref:    "branch",
	}, nil
}

func (m *mockSCM) CreatePullRequest(context.Context, string, string, string, string) (*atlasaction.PullRequest, error) {
	return nil, nil
}

func (m *mockSCM) CopilotSession(context.Context, *atlasaction.TriggerContext) (string, error) {
	return "", nil
}

func (m *mockSCM) CommentCopilot(_ context.Context, _ int, c *atlasaction.Copilot) error {
	if m.comments == nil {
		m.comments = map[string]struct{}{}
	}
	j, err := json.Marshal(c)
	if err != nil {
		return err
	}
	m.comments[string(j)] = struct{}{}
	return nil
}

func (m *mockSCM) CommentLint(ctx context.Context, tc *atlasaction.TriggerContext, r *atlasexec.SummaryReport) error {
	id := tc.Act.GetInput("dir-name")
	comment, err := atlasaction.RenderTemplate("migrate-lint.tmpl", &atlasaction.MigrateLintReport{DirName: id, SummaryReport: r}, tc)
	if err != nil {
		return err
	}
	return m.comment(ctx, tc.PullRequest, id, comment)
}

func (m *mockSCM) CommentPlan(ctx context.Context, tc *atlasaction.TriggerContext, p *atlasexec.SchemaPlan) error {
	return m.comment(ctx, tc.PullRequest, p.File.Name, "")
}

func (m *mockSCM) CommentSchemaLint(ctx context.Context, tc *atlasaction.TriggerContext, r *atlasaction.SchemaLintReport) error {
	comment, err := atlasaction.RenderTemplate("schema-lint.tmpl", r, tc)
	if err != nil {
		return err
	}
	return m.comment(ctx, tc.PullRequest, "schema-lint", comment)
}

func (m *mockSCM) comment(_ context.Context, _ *atlasaction.PullRequest, id string, _ string) error {
	var (
		method  = http.MethodPatch
		urlPath = "/repos/ariga/atlas-action/issues/comments/1"
	)
	if _, ok := m.comments[id]; !ok {
		method = http.MethodPost
		urlPath = "/repos/ariga/atlas-action/issues/1/comments"
		if m.comments == nil {
			m.comments = map[string]struct{}{}
		}
		m.comments[id] = struct{}{}
	}
	req, err := http.NewRequest(method, m.baseURL+urlPath, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer token")
	_, err = http.DefaultClient.Do(req)
	return err
}

type mockStream struct {
	called bool
	msg    *atlasexec.CopilotMessage
}

func (m *mockStream) Next() bool {
	defer func() { m.called = true }()
	return !m.called
}

func (m *mockStream) Current() (*atlasexec.CopilotMessage, error) {
	return m.msg, nil
}

func (m *mockStream) Err() error { return nil }

// Why another testscript for templates?
// Because I love to see the output in its full glory.
// Instead of a mess of quotes and escapes, I can see the actual output.
// It also allows to take output from atlas-cli and use it as input for the test.
//
// ```shell
//
//	atlas <arguments> --format "{{ json . }}"
//	cp stdout stdin
//	render template.md stdin
//	cmp stdout expected.md
//
// ```
func TestRenderTemplates(t *testing.T) {
	testscript.Run(t, testscript.Params{
		Dir: "testdata/templates",
		Cmds: map[string]func(ts *testscript.TestScript, neg bool, args []string){
			"render-schema-plan":   renderTemplate[*atlasexec.SchemaPlan],
			"render-plan-comment":  renderTemplate[*atlasaction.PlanComment],
			"render-lint-comment":  renderTemplate[*atlasaction.LintComment],
			"render-lint":          renderTemplate[*atlasaction.MigrateLintReport],
			"render-migrate-apply": renderTemplate[*atlasexec.MigrateApply],
			"render-schema-lint":   renderTemplate[*atlasaction.SchemaLintReport],
			"render-security-scan": renderTemplate[*atlasexec.SecurityScan],
			"render-migrate-drift": renderTemplate[[]*atlasexec.MigrateDrift],
		},
	})
}

func renderTemplate[T any](ts *testscript.TestScript, neg bool, args []string) {
	var data T
	if neg {
		ts.Fatalf("render commands should not fail")
	}
	if len(args) != 2 {
		ts.Fatalf("usage: render-<data> <template> <json-file>")
	}
	ts.Check(json.Unmarshal([]byte(ts.ReadFile(args[1])), &data))
	b := &bytes.Buffer{}
	r, err := atlasaction.RenderTemplate(args[0], data, nil)
	ts.Check(err)
	_, err = b.WriteString(r)
	ts.Check(err)
	if l := b.Len(); l > 0 && b.Bytes()[l-1] != '\n' {
		ts.Check(b.WriteByte('\n')) // Add a newline the make the `cmp` command work.
	}
	_, err = io.Copy(ts.Stdout(), b)
	ts.Check(err)
}

func TestMain(m *testing.M) {
	os.Exit(testscript.RunMain(m, map[string]func() int{
		"atlas-action": func() int {
			return cmdapi.Main(context.Background(), "testscript", "dev")
		},
	}))
}

func TestGitHubActions(t *testing.T) {
	var (
		actions = "actions"
		output  = filepath.Join(actions, "output.txt")
		summary = filepath.Join(actions, "summary.txt")
	)
	wd, err := os.Getwd()
	require.NoError(t, err)
	testscript.Run(t, testscript.Params{
		Dir: filepath.Join("testdata", "github"),
		Setup: func(e *testscript.Env) (err error) {
			dir := filepath.Join(e.WorkDir, actions)
			if err := os.Mkdir(dir, 0700); err != nil {
				return err
			}
			e.Setenv("MOCK_ATLAS", filepath.Join(wd, "mock-atlas.sh"))
			e.Setenv("GITHUB_ACTIONS", "true")
			e.Setenv("GITHUB_ENV", filepath.Join(dir, "env.txt"))
			e.Setenv("GITHUB_OUTPUT", filepath.Join(dir, "output.txt"))
			e.Setenv("GITHUB_STEP_SUMMARY", filepath.Join(dir, "summary.txt"))
			return nil
		},
		Cmds: map[string]func(ts *testscript.TestScript, neg bool, args []string){
			"summary": func(ts *testscript.TestScript, neg bool, args []string) {
				if len(args) == 0 {
					_, err := os.Stat(ts.MkAbs(summary))
					if neg {
						if !os.IsNotExist(err) {
							ts.Fatalf("expected no summary, but got some")
						}
						return
					}
					if err != nil {
						ts.Fatalf("expected summary, but got none")
						return
					}
					return
				}
				cmpFiles(ts, neg, args[0], summary)
			},
			"output": func(ts *testscript.TestScript, neg bool, args []string) {
				if len(args) == 0 {
					_, err := os.Stat(ts.MkAbs(output))
					if neg {
						if !os.IsNotExist(err) {
							ts.Fatalf("expected no output, but got some")
						}
						return
					}
					if err != nil {
						ts.Fatalf("expected output, but got none")
						return
					}
					return
				}
				cmpFiles(ts, neg, args[0], output)
			},
		},
	})
}

func cmpFiles(ts *testscript.TestScript, neg bool, name1, name2 string) {
	text1 := ts.ReadFile(name1)
	data, err := os.ReadFile(ts.MkAbs(name2))
	ts.Check(err)
	eq := text1 == string(data)
	if neg {
		if eq {
			ts.Fatalf("%s and %s do not differ", name1, name2)
		}
		return // they differ, as expected
	}
	if eq {
		return // they are equal, as expected
	}
	unifiedDiff := diff.Diff(name1, []byte(text1), name2, data)
	ts.Logf("%s", unifiedDiff)
	ts.Fatalf("%s and %s differ", name1, name2)
}

// SchemaLint implements AtlasExec.
func (m *mockAtlas) SchemaLint(ctx context.Context, p *atlasexec.SchemaLintParams) (*atlasexec.SchemaLintReport, error) {
	return m.schemaLint(ctx, p)
}

// SchemaLint implements atlasaction.Reporter.
func (m *mockAction) SchemaLint(context.Context, *atlasaction.SchemaLintReport) {
	m.summary++
}

// SecurityScan implements atlasaction.SecurityScanReporter.
func (m *mockAction) SecurityScan(context.Context, *atlasexec.SecurityScan) {
	m.summary++
}

// MigrateDrift implements atlasaction.MigrateDriftReporter.
func (m *mockAction) MigrateDrift(context.Context, []*atlasexec.MigrateDrift) {
	m.summary++
}

func TestSchemaLint(t *testing.T) {
	token := "123456789"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "Bearer "+token, r.Header.Get("Authorization"))
	}))
	t.Run("lint - missing dev-url", func(t *testing.T) {
		tt := newT(t, nil)
		tt.setupConfigWithLogin(t, srv.URL, token)
		tt.setInput("url", "file://schema.hcl")
		err := tt.newActs(t).SchemaLint(context.Background())
		require.ErrorContains(t, err, "dev-url")
	})
	t.Run("lint - success", func(t *testing.T) {
		m := &mockAtlas{}
		m.schemaLint = func(_ context.Context, p *atlasexec.SchemaLintParams) (*atlasexec.SchemaLintReport, error) {
			require.Equal(t, "test", p.Env)
			require.Equal(t, "file://testdata/config/atlas.hcl", p.ConfigURL)
			require.Equal(t, "sqlite://file?mode=memory", p.DevURL)
			require.Equal(t, []string{"file://schema.hcl"}, p.URL)
			require.Equal(t, []string{"users", "posts"}, p.Schema)
			return &atlasexec.SchemaLintReport{
				Steps: []atlasexec.Report{},
			}, nil
		}
		act := &mockAction{
			inputs: map[string]string{
				"url":     "file://schema.hcl",
				"dev-url": "sqlite://file?mode=memory",
				"schema":  "users\nposts",
				"config":  "file://testdata/config/atlas.hcl",
				"env":     "test",
				"vars":    `{"var1": "value1", "var2": "value2"}`,
			},
			output: map[string]string{},
			trigger: &atlasaction.TriggerContext{
				PullRequest: &atlasaction.PullRequest{
					URL: "http://test",
				},
			},
			logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		}
		a, err := atlasaction.New(
			atlasaction.WithAction(act),
			atlasaction.WithAtlas(m),
		)
		require.NoError(t, err)
		err = a.SchemaLint(context.Background())
		require.NoError(t, err)
		require.Equal(t, 0, act.summary)
	})
	t.Run("lint - with warning issues", func(t *testing.T) {
		m := &mockAtlas{}
		m.schemaLint = func(_ context.Context, p *atlasexec.SchemaLintParams) (*atlasexec.SchemaLintReport, error) {
			require.Equal(t, "test", p.Env)
			require.Equal(t, "file://testdata/config/atlas.hcl", p.ConfigURL)
			require.Equal(t, "sqlite://file?mode=memory", p.DevURL)
			require.Equal(t, []string{"file://schema.hcl"}, p.URL)
			return &atlasexec.SchemaLintReport{
				Steps: []atlasexec.Report{
					{
						Text: "Issue found",
						Diagnostics: []atlasexec.Diagnostic{
							{
								Text: "Issue detail",
								Code: "LINT001",
							},
						},
					},
				},
			}, nil
		}
		act := &mockAction{
			inputs: map[string]string{
				"url":     "file://schema.hcl",
				"dev-url": "sqlite://file?mode=memory",
				"config":  "file://testdata/config/atlas.hcl",
				"env":     "test",
			},
			output: map[string]string{},
			trigger: &atlasaction.TriggerContext{
				PullRequest: &atlasaction.PullRequest{
					URL: "http://test",
				},
			},
			logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		}
		a, err := atlasaction.New(
			atlasaction.WithAction(act),
			atlasaction.WithAtlas(m),
		)
		require.NoError(t, err)
		err = a.SchemaLint(context.Background())
		require.Nil(t, err)
		require.Equal(t, 1, act.summary)
	})
	t.Run("lint - with errors issues", func(t *testing.T) {
		m := &mockAtlas{}
		m.schemaLint = func(_ context.Context, p *atlasexec.SchemaLintParams) (*atlasexec.SchemaLintReport, error) {
			require.Equal(t, "test", p.Env)
			require.Equal(t, "file://testdata/config/atlas.hcl", p.ConfigURL)
			require.Equal(t, "sqlite://file?mode=memory", p.DevURL)
			require.Equal(t, []string{"file://schema.hcl"}, p.URL)
			return &atlasexec.SchemaLintReport{
				Steps: []atlasexec.Report{
					{
						Text: "Warning found",
						Diagnostics: []atlasexec.Diagnostic{
							{
								Text: "Issue detail",
								Code: "LINT001",
							},
						},
					},
					{
						Text:  "Error found",
						Error: true,
						Diagnostics: []atlasexec.Diagnostic{
							{
								Text: "Issue detail",
								Code: "LINT001",
							},
						},
					},
				},
			}, nil
		}
		act := &mockAction{
			inputs: map[string]string{
				"url":     "file://schema.hcl",
				"dev-url": "sqlite://file?mode=memory",
				"config":  "file://testdata/config/atlas.hcl",
				"env":     "test",
			},
			output: map[string]string{},
			trigger: &atlasaction.TriggerContext{
				PullRequest: &atlasaction.PullRequest{
					URL: "http://test",
				},
			},
			logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		}
		a, err := atlasaction.New(
			atlasaction.WithAction(act),
			atlasaction.WithAtlas(m),
		)
		require.NoError(t, err)
		err = a.SchemaLint(context.Background())
		require.Error(t, err, "`atlas schema lint` completed successfully with 1 errors and 1 warnings, check the annotations for details")
		require.Equal(t, 1, act.summary)
	})
	t.Run("lint - PR comment", func(t *testing.T) {
		tt := newT(t, nil)
		var comments []map[string]any
		var postCount, patchCount, deleteCount int
		ghMock := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			var (
				path   = request.URL.Path
				method = request.Method
			)
			switch {
			case path == "/repos/test-owner/test-repository/issues/42/comments" && method == http.MethodGet:
				b, err := json.Marshal(comments)
				require.NoError(t, err)
				_, err = writer.Write(b)
				require.NoError(t, err)
				return
			case path == "/repos/test-owner/test-repository/issues/42/comments" && method == http.MethodPost:
				postCount++
				var payload map[string]any
				require.NoError(t, json.NewDecoder(request.Body).Decode(&payload))
				payload["id"] = 123
				comments = append(comments, payload)
				writer.WriteHeader(http.StatusCreated)
				return
			case path == "/repos/test-owner/test-repository/issues/comments/123" && method == http.MethodPatch:
				patchCount++
				var payload map[string]any
				require.NoError(t, json.NewDecoder(request.Body).Decode(&payload))
				require.Len(t, comments, 1)
				comments[0]["body"] = payload["body"]
				writer.WriteHeader(http.StatusOK)
				return
			case path == "/repos/test-owner/test-repository/issues/comments/123" && method == http.MethodDelete:
				deleteCount++
				require.Len(t, comments, 1)
				comments = nil
				writer.WriteHeader(http.StatusNoContent)
				return
			}
		}))
		tt.env["GITHUB_API_URL"] = ghMock.URL
		tt.env["GITHUB_REPOSITORY"] = "test-owner/test-repository"
		tt.setEvent(t, `{
			"pull_request": {
				"number": 42
			}
		}`)
		mockAtlas := &mockAtlas{}
		mockAtlas.schemaLint = func(_ context.Context, p *atlasexec.SchemaLintParams) (*atlasexec.SchemaLintReport, error) {
			return &atlasexec.SchemaLintReport{
				Steps: []atlasexec.Report{
					{
						Text: "naming conventions",
						Diagnostics: []atlasexec.Diagnostic{
							{
								Text: "Schema name violates the naming convention",
								Code: "DS102",
							},
							{
								Text: "Table name violates the naming convention",
								Code: "DS103",
							},
						},
					},
					{
						Text: "rule \"primary-key-required\"",
						Desc: "All tables must have a primary key",
						Diagnostics: []atlasexec.Diagnostic{
							{
								Text: "Table t1 must have a primary key",
							},
						},
					},
				},
			}, nil
		}
		tt.env["GITHUB_TOKEN"] = "very-secret-gh-token"
		tt.setInput("dev-url", "sqlite://file?mode=memory")
		tt.setInput("url", "file://schema.hcl")
		tt.setInput("schema-name", "test-schema")
		a := tt.newActs(t)
		a.Atlas = mockAtlas
		err := a.SchemaLint(context.Background())
		require.Nil(t, err)
		require.Len(t, comments, 1)
		require.Contains(t, comments[0]["body"].(string), "Naming conventions")
		require.Contains(t, comments[0]["body"].(string), "Rule \"primary-key-required\"")
		require.Contains(t, comments[0]["body"].(string), "generated by ariga/atlas-action for file://schema.hcl")
		require.Equal(t, 1, postCount)
		require.Equal(t, 0, patchCount)
		require.Equal(t, 0, deleteCount)
		// Schema lint has no steps, delete the existing sticky comment.
		mockAtlas.schemaLint = func(_ context.Context, p *atlasexec.SchemaLintParams) (*atlasexec.SchemaLintReport, error) {
			return &atlasexec.SchemaLintReport{
				Steps: []atlasexec.Report{},
			}, nil
		}
		err = a.SchemaLint(context.Background())
		require.NoError(t, err)
		require.Len(t, comments, 0)
		require.Equal(t, 1, postCount)
		require.Equal(t, 0, patchCount)
		require.Equal(t, 1, deleteCount)
		// A clean first run should not create a new sticky comment.
		err = a.SchemaLint(context.Background())
		require.NoError(t, err)
		require.Len(t, comments, 0)
		require.Equal(t, 1, postCount)
		require.Equal(t, 0, patchCount)
		require.Equal(t, 1, deleteCount)
	})
}

func TestCloudRepoCreate(t *testing.T) {
	newActs := func(t *testing.T, act *mockAction, atlas *mockAtlas) *atlasaction.Actions {
		t.Helper()
		a, err := atlasaction.New(atlasaction.WithAction(act), atlasaction.WithAtlas(atlas))
		require.NoError(t, err)
		return a
	}
	t.Run("success", func(t *testing.T) {
		var capturedParams *atlasexec.CloudRepoCreateParams
		act := &mockAction{
			inputs: map[string]string{
				"name":   "payments",
				"type":   "MIGRATION",
				"driver": "mysql",
			},
		}
		atlas := &mockAtlas{
			cloudRepoCreate: func(_ context.Context, p *atlasexec.CloudRepoCreateParams) (*atlasexec.CloudRepo, error) {
				capturedParams = p
				return &atlasexec.CloudRepo{
					Slug:   "payments",
					Title:  "payments",
					Type:   "MIGRATION",
					Driver: "mysql",
					URL:    "https://gh.atlasgo.cloud/repos/payments",
				}, nil
			},
		}
		err := newActs(t, act, atlas).CloudRepoCreate(context.Background())
		require.NoError(t, err)
		require.NotNil(t, capturedParams)
		require.Equal(t, "payments", capturedParams.Name)
		require.Equal(t, "MIGRATION", capturedParams.Type)
		require.Equal(t, "mysql", capturedParams.Driver)
		require.Equal(t, "https://gh.atlasgo.cloud/repos/payments", act.output["url"])
	})
	t.Run("atlas-error", func(t *testing.T) {
		act := &mockAction{
			inputs: map[string]string{
				"name":   "payments",
				"type":   "MIGRATION",
				"driver": "mysql",
			},
		}
		atlas := &mockAtlas{
			cloudRepoCreate: func(_ context.Context, _ *atlasexec.CloudRepoCreateParams) (*atlasexec.CloudRepo, error) {
				return nil, errors.New("atlas: repo creation failed")
			},
		}
		err := newActs(t, act, atlas).CloudRepoCreate(context.Background())
		require.ErrorContains(t, err, "failed to create the repo")
		require.ErrorContains(t, err, "atlas: repo creation failed")
	})
}

func TestScript(t *testing.T) {
	newActs := func(t *testing.T, act *mockAction, atlas *mockAtlas) *atlasaction.Actions {
		t.Helper()
		a, err := atlasaction.New(atlasaction.WithAction(act), atlasaction.WithAtlas(atlas))
		require.NoError(t, err)
		return a
	}
	inputs := map[string]string{
		"config": "file://atlas.hcl",
		"env":    "prod",
		"url":    "sqlite://file?mode=memory",
		"files":  "file://a.script.hcl\nfile://b.script.hcl",
		"match":  "^purge_.*",
	}
	t.Run("exec", func(t *testing.T) {
		var params *atlasexec.ScriptExecParams
		act := &mockAction{inputs: inputs}
		atlas := &mockAtlas{
			scriptExec: func(_ context.Context, p *atlasexec.ScriptExecParams) (*atlasexec.ScriptExec, error) {
				params = p
				return &atlasexec.ScriptExec{
					Scripts: []*atlasexec.ScriptFile{{
						Name:    "purge_events",
						Execs:   []*atlasexec.ScriptStmt{{SQL: "DELETE FROM events", AffectedRows: 42}},
						Outputs: []string{"deleted 42 rows"},
					}},
				}, nil
			},
		}
		err := newActs(t, act, atlas).ScriptExec(context.Background())
		require.NoError(t, err)
		require.Equal(t, "file://atlas.hcl", params.ConfigURL)
		require.Equal(t, "prod", params.Env)
		require.Equal(t, "sqlite://file?mode=memory", params.URL)
		require.Equal(t, []string{"file://a.script.hcl", "file://b.script.hcl"}, params.Files)
		require.Equal(t, "^purge_.*", params.Match)
		require.Equal(t, "deleted 42 rows", act.output["output"])
		require.JSONEq(t,
			`{"Scripts":[{"Name":"purge_events","Execs":[{"SQL":"DELETE FROM events","AffectedRows":42,"Start":"0001-01-01T00:00:00Z","End":"0001-01-01T00:00:00Z"}],"Outputs":["deleted 42 rows"],"Start":"0001-01-01T00:00:00Z","End":"0001-01-01T00:00:00Z"}],"Start":"0001-01-01T00:00:00Z","End":"0001-01-01T00:00:00Z"}`,
			act.output["report"])
	})
	t.Run("exec-error", func(t *testing.T) {
		act := &mockAction{inputs: inputs}
		atlas := &mockAtlas{
			scriptExec: func(_ context.Context, _ *atlasexec.ScriptExecParams) (*atlasexec.ScriptExec, error) {
				return nil, errors.New("atlas: connection refused")
			},
		}
		err := newActs(t, act, atlas).ScriptExec(context.Background())
		require.ErrorContains(t, err, "`atlas script exec` completed with errors")
		require.ErrorContains(t, err, "atlas: connection refused")
	})
	t.Run("exec-script-failed", func(t *testing.T) {
		act := &mockAction{inputs: inputs}
		atlas := &mockAtlas{
			scriptExec: func(_ context.Context, _ *atlasexec.ScriptExecParams) (*atlasexec.ScriptExec, error) {
				return &atlasexec.ScriptExec{
					Scripts: []*atlasexec.ScriptFile{
						{
							Name:       "purge_events",
							Conditions: []*atlasexec.ScriptCond{{Name: "has_rows", Passed: false}},
						},
						{
							Name:    "purge_logs",
							Asserts: []*atlasexec.ScriptBool{{Name: "no_rows_left", Passed: false}},
							Checks: []*atlasexec.ScriptCheck{
								{Name: "row_count", Passed: false, Diff: "-1 +0"},
								{Name: "no_orphans", Passed: false, Error: "column not found"},
							},
						},
						{
							Name:  "purge_users",
							Error: "table not found",
						},
					},
				}, nil
			},
		}
		err := newActs(t, act, atlas).ScriptExec(context.Background())
		require.EqualError(t, err, "`atlas script exec` completed with errors:\n"+
			`purge_logs: assert "no_rows_left" failed`+"\n"+
			`purge_logs: check "row_count" failed:`+"\n-1 +0\n"+
			`purge_logs: check "no_orphans" failed: column not found`+"\n"+
			`purge_users: table not found`)
	})
	t.Run("exec-run-error", func(t *testing.T) {
		act := &mockAction{inputs: inputs}
		atlas := &mockAtlas{
			scriptExec: func(_ context.Context, _ *atlasexec.ScriptExecParams) (*atlasexec.ScriptExec, error) {
				return &atlasexec.ScriptExec{Error: "no scripts were found"}, nil
			},
		}
		err := newActs(t, act, atlas).ScriptExec(context.Background())
		require.ErrorContains(t, err, "no scripts were found")
	})
	t.Run("query", func(t *testing.T) {
		var params *atlasexec.ScriptQueryParams
		act := &mockAction{inputs: inputs}
		atlas := &mockAtlas{
			scriptQuery: func(_ context.Context, p *atlasexec.ScriptQueryParams) (*atlasexec.ScriptExec, error) {
				params = p
				return &atlasexec.ScriptExec{
					Scripts: []*atlasexec.ScriptFile{{
						Name:     "count_users",
						Queries:  []*atlasexec.ScriptResult{{Index: 0, Out: "10"}, {Index: 1, Out: "20"}},
						Messages: []string{"querying users"},
					}},
				}, nil
			},
		}
		err := newActs(t, act, atlas).ScriptQuery(context.Background())
		require.NoError(t, err)
		require.Equal(t, "sqlite://file?mode=memory", params.URL)
		require.Equal(t, []string{"file://a.script.hcl", "file://b.script.hcl"}, params.Files)
		require.Equal(t, "10\n20", act.output["output"])
	})
	t.Run("query-error", func(t *testing.T) {
		act := &mockAction{inputs: inputs}
		atlas := &mockAtlas{
			scriptQuery: func(_ context.Context, _ *atlasexec.ScriptQueryParams) (*atlasexec.ScriptExec, error) {
				return nil, errors.New("atlas: syntax error")
			},
		}
		err := newActs(t, act, atlas).ScriptQuery(context.Background())
		require.ErrorContains(t, err, "`atlas script query` completed with errors")
		require.ErrorContains(t, err, "atlas: syntax error")
	})
	t.Run("loop", func(t *testing.T) {
		var params *atlasexec.ScriptLoopParams
		act := &mockAction{inputs: inputs}
		atlas := &mockAtlas{
			scriptLoop: func(_ context.Context, p *atlasexec.ScriptLoopParams) (*atlasexec.ScriptExec, error) {
				params = p
				return &atlasexec.ScriptExec{
					Scripts: []*atlasexec.ScriptFile{{
						Name:       "backfill",
						Iterations: []*atlasexec.ScriptIteration{{Index: 0, Size: 10}, {Index: 1, Size: 5}},
					}},
				}, nil
			},
		}
		err := newActs(t, act, atlas).ScriptLoop(context.Background())
		require.NoError(t, err)
		require.Equal(t, "^purge_.*", params.Match)
		require.Equal(t, "", act.output["output"])
	})
	t.Run("loop-error", func(t *testing.T) {
		act := &mockAction{inputs: inputs}
		atlas := &mockAtlas{
			scriptLoop: func(_ context.Context, _ *atlasexec.ScriptLoopParams) (*atlasexec.ScriptExec, error) {
				return nil, errors.New("atlas: deadlock detected")
			},
		}
		err := newActs(t, act, atlas).ScriptLoop(context.Background())
		require.ErrorContains(t, err, "`atlas script loop` completed with errors")
		require.ErrorContains(t, err, "atlas: deadlock detected")
	})
	t.Run("test", func(t *testing.T) {
		var params *atlasexec.ScriptTestParams
		act := &mockAction{inputs: map[string]string{
			"config":  "file://atlas.hcl",
			"env":     "test",
			"dev-url": "sqlite://file?mode=memory",
			"paths":   "./scripts\n./more-scripts",
			"run":     "^test_purge",
		}}
		atlas := &mockAtlas{
			scriptTest: func(_ context.Context, p *atlasexec.ScriptTestParams) (string, error) {
				params = p
				return "-- PASS: test_purge (0.01s)\nPASS", nil
			},
		}
		err := newActs(t, act, atlas).ScriptTest(context.Background())
		require.NoError(t, err)
		require.Equal(t, "file://atlas.hcl", params.ConfigURL)
		require.Equal(t, "test", params.Env)
		require.Equal(t, "sqlite://file?mode=memory", params.DevURL)
		require.Equal(t, []string{"./scripts", "./more-scripts"}, params.Paths)
		require.Equal(t, "^test_purge", params.Run)
	})
	t.Run("test-error", func(t *testing.T) {
		act := &mockAction{inputs: map[string]string{"paths": "./scripts"}}
		atlas := &mockAtlas{
			scriptTest: func(_ context.Context, _ *atlasexec.ScriptTestParams) (string, error) {
				return "", errors.New("-- FAIL: test_purge (0.01s)")
			},
		}
		err := newActs(t, act, atlas).ScriptTest(context.Background())
		require.ErrorContains(t, err, "`atlas script test` completed with errors")
		require.ErrorContains(t, err, "-- FAIL: test_purge")
	})
	t.Run("push", func(t *testing.T) {
		var params *atlasexec.ScriptPushParams
		act := &mockAction{inputs: map[string]string{
			"config":      "file://atlas.hcl",
			"env":         "prod",
			"files":       "file://scripts",
			"script-name": "my-scripts",
		}}
		atlas := &mockAtlas{
			scriptPush: func(_ context.Context, p *atlasexec.ScriptPushParams) (*atlasexec.ScriptPush, error) {
				params = p
				return &atlasexec.ScriptPush{
					Name:  "my-scripts",
					Files: 3,
					Link:  "https://gh.atlasgo.cloud/scripts/my-scripts",
				}, nil
			},
		}
		err := newActs(t, act, atlas).ScriptPush(context.Background())
		require.NoError(t, err)
		require.Equal(t, "file://atlas.hcl", params.ConfigURL)
		require.Equal(t, "prod", params.Env)
		require.Equal(t, "my-scripts", params.Name)
		require.Equal(t, []string{"file://scripts"}, params.Files)
		require.Equal(t, map[string]string{
			"name":  "my-scripts",
			"files": "3",
			"link":  "https://gh.atlasgo.cloud/scripts/my-scripts",
		}, act.output)
	})
	t.Run("push-backup-error", func(t *testing.T) {
		act := &mockAction{inputs: map[string]string{"files": "file://scripts"}}
		atlas := &mockAtlas{
			scriptPush: func(_ context.Context, _ *atlasexec.ScriptPushParams) (*atlasexec.ScriptPush, error) {
				return &atlasexec.ScriptPush{
					Name:    "my-scripts",
					Files:   1,
					Link:    "https://gh.atlasgo.cloud/scripts/my-scripts",
					Backups: []*atlasexec.ScriptPushBackup{{URL: "s3://backups", Error: "access denied"}},
				}, nil
			},
		}
		// A failed backup replication is reported as a warning, not as an error.
		err := newActs(t, act, atlas).ScriptPush(context.Background())
		require.NoError(t, err)
		require.Equal(t, "https://gh.atlasgo.cloud/scripts/my-scripts", act.output["link"])
	})
	t.Run("push-error", func(t *testing.T) {
		act := &mockAction{inputs: map[string]string{"files": "file://scripts"}}
		atlas := &mockAtlas{
			scriptPush: func(_ context.Context, _ *atlasexec.ScriptPushParams) (*atlasexec.ScriptPush, error) {
				return &atlasexec.ScriptPush{Error: "repository not found"}, nil
			},
		}
		err := newActs(t, act, atlas).ScriptPush(context.Background())
		require.ErrorContains(t, err, "`atlas script push` completed with errors")
		require.ErrorContains(t, err, "repository not found")
	})
}

func TestSecurityScan(t *testing.T) {
	newActs := func(t *testing.T, act *mockAction, atlas *mockAtlas) *atlasaction.Actions {
		t.Helper()
		a, err := atlasaction.New(atlasaction.WithAction(act), atlasaction.WithAtlas(atlas))
		require.NoError(t, err)
		return a
	}
	newAct := func() *mockAction {
		return &mockAction{
			inputs: map[string]string{
				"config":       "file://atlas.hcl",
				"env":          "prod",
				"urls":         "postgres://localhost:5432/app\npostgres://localhost:5433/reports",
				"min-severity": "ELEVATED",
				"fail-on":      "HIGH",
				"ignore":       "CVE-2017-18359\nCVE-2014-2669",
			},
			logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		}
	}
	t.Run("clean", func(t *testing.T) {
		var params *atlasexec.SecurityScanParams
		act := newAct()
		atlas := &mockAtlas{
			securityScan: func(_ context.Context, p *atlasexec.SecurityScanParams) (*atlasexec.SecurityScan, error) {
				params = p
				return &atlasexec.SecurityScan{Targets: []*atlasexec.SecurityScanTarget{{
					URL:        "postgres://localhost:5432/app",
					Driver:     "postgres",
					Version:    "18.0",
					Extensions: []string{"pgcrypto"},
				}}}, nil
			},
		}
		err := newActs(t, act, atlas).SecurityScan(context.Background())
		require.NoError(t, err)
		require.Equal(t, "file://atlas.hcl", params.ConfigURL)
		require.Equal(t, "prod", params.Env)
		require.Equal(t, []string{"postgres://localhost:5432/app", "postgres://localhost:5433/reports"}, params.URL)
		require.Equal(t, "ELEVATED", params.MinSeverity)
		require.Equal(t, "HIGH", params.FailOn)
		require.Equal(t, []string{"CVE-2017-18359", "CVE-2014-2669"}, params.Ignore)
		require.Equal(t, "0", act.output["count"])
		require.Equal(t, "0", act.output["failures"])
		require.Equal(t, 1, act.summary)
		require.JSONEq(t,
			`{"Targets":[{"URL":"postgres://localhost:5432/app","Driver":"postgres","Version":"18.0","Extensions":["pgcrypto"]}],"Start":"0001-01-01T00:00:00Z","End":"0001-01-01T00:00:00Z"}`,
			act.output["report"])
	})
	// Issues that did not reach the failing severity are reported without failing the step.
	t.Run("issues", func(t *testing.T) {
		act := newAct()
		atlas := &mockAtlas{
			securityScan: func(_ context.Context, _ *atlasexec.SecurityScanParams) (*atlasexec.SecurityScan, error) {
				return &atlasexec.SecurityScan{Targets: []*atlasexec.SecurityScanTarget{{
					URL:        "postgres://localhost:5432/app",
					Extensions: []string{"postgis"},
					Vulnerabilities: []*atlasexec.SecurityVulnerability{
						{Name: "hstore", Version: "1.3", ID: "CVE-2014-2669", Level: "ELEVATED", Severity: "MEDIUM"},
					},
				}}}, nil
			},
		}
		err := newActs(t, act, atlas).SecurityScan(context.Background())
		require.NoError(t, err)
		require.Equal(t, "1", act.output["count"])
	})
	t.Run("fail-on", func(t *testing.T) {
		act := newAct()
		atlas := &mockAtlas{
			securityScan: func(_ context.Context, _ *atlasexec.SecurityScanParams) (*atlasexec.SecurityScan, error) {
				return &atlasexec.SecurityScan{Targets: []*atlasexec.SecurityScanTarget{{
					URL: "postgres://localhost:5432/app",
					Vulnerabilities: []*atlasexec.SecurityVulnerability{
						{Name: "postgis", Version: "2.3.1", ID: "CVE-2017-18359", Level: "HIGH", Severity: "HIGH"},
						{Name: "hstore", Version: "1.3", ID: "CVE-2014-2669", Level: "ELEVATED", Severity: "MEDIUM"},
						{Name: "pgcrypto", Version: "1.0", ID: "CVE-2015-0243", Level: "ELEVATED", Severity: "MEDIUM"},
					},
				}}}, atlasexec.ErrSecurityScan
			},
		}
		err := newActs(t, act, atlas).SecurityScan(context.Background())
		require.EqualError(t, err, "`atlas security scan` completed with 3 issue(s): 1 high, 2 elevated, check the annotations for details")
		require.Equal(t, "3", act.output["count"])
		require.Equal(t, 1, act.summary, "the summary is written before the step fails")
	})
	// A database that could not be scanned fails the step, and the ones that were scanned are still reported.
	t.Run("unreachable", func(t *testing.T) {
		act := newAct()
		atlas := &mockAtlas{
			securityScan: func(_ context.Context, _ *atlasexec.SecurityScanParams) (*atlasexec.SecurityScan, error) {
				return &atlasexec.SecurityScan{Targets: []*atlasexec.SecurityScanTarget{
					{URL: "postgres://localhost:5432/app", Extensions: []string{"pgcrypto"}},
					{URL: "postgres://localhost:5433/reports", Error: "connection refused"},
				}}, atlasexec.ErrSecurityScan
			},
		}
		err := newActs(t, act, atlas).SecurityScan(context.Background())
		require.EqualError(t, err, "`atlas security scan` could not scan 1 database(s): postgres://localhost:5433/reports")
		require.Equal(t, "0", act.output["count"])
		require.Equal(t, "1", act.output["failures"])
	})
	// A failing database does not hide the issues found in the ones that were scanned.
	t.Run("unreachable-with-issues", func(t *testing.T) {
		act := newAct()
		atlas := &mockAtlas{
			securityScan: func(_ context.Context, _ *atlasexec.SecurityScanParams) (*atlasexec.SecurityScan, error) {
				return &atlasexec.SecurityScan{Targets: []*atlasexec.SecurityScanTarget{
					{
						URL: "postgres://localhost:5432/app",
						Vulnerabilities: []*atlasexec.SecurityVulnerability{
							{Name: "postgis", Version: "2.3.1", ID: "CVE-2017-18359", Level: "HIGH", Severity: "HIGH"},
						},
					},
					{URL: "postgres://localhost:5433/reports", Error: "connection refused"},
				}}, atlasexec.ErrSecurityScan
			},
		}
		err := newActs(t, act, atlas).SecurityScan(context.Background())
		require.EqualError(t, err, "`atlas security scan` could not scan 1 database(s): postgres://localhost:5433/reports; also reported 1 issue(s): 1 high")
		require.Equal(t, "1", act.output["count"])
		require.Equal(t, "1", act.output["failures"])
	})
	// The command reports its findings before a later step fails it, e.g. a notify
	// block. The step fails, but the findings are still reported.
	t.Run("reported-then-failed", func(t *testing.T) {
		act := newAct()
		atlas := &mockAtlas{
			securityScan: func(_ context.Context, _ *atlasexec.SecurityScanParams) (*atlasexec.SecurityScan, error) {
				return &atlasexec.SecurityScan{Targets: []*atlasexec.SecurityScanTarget{{
					URL: "postgres://localhost:5432/app",
					Vulnerabilities: []*atlasexec.SecurityVulnerability{
						{Name: "postgis", Version: "2.3.1", ID: "CVE-2017-18359", Level: "HIGH", Severity: "HIGH"},
					},
				}}}, errors.New(`security.notify.http "slack": unexpected status 500`)
			},
		}
		err := newActs(t, act, atlas).SecurityScan(context.Background())
		require.EqualError(t, err, "`atlas security scan` completed with errors:\nsecurity.notify.http \"slack\": unexpected status 500")
		require.Equal(t, "1", act.output["count"])
	})
	// A client from before the action satisfies AtlasExec without SecurityScan.
	t.Run("client without security scan", func(t *testing.T) {
		a, err := atlasaction.New(atlasaction.WithAction(newAct()), atlasaction.WithAtlas(struct{ atlasaction.AtlasExec }{}))
		require.NoError(t, err)
		err = a.SecurityScan(context.Background())
		require.EqualError(t, err, "security scan is not supported by the configured atlas client")
	})
	t.Run("error", func(t *testing.T) {
		act := newAct()
		atlas := &mockAtlas{
			securityScan: func(_ context.Context, _ *atlasexec.SecurityScanParams) (*atlasexec.SecurityScan, error) {
				return nil, atlasexec.ErrRequireLogin
			},
		}
		err := newActs(t, act, atlas).SecurityScan(context.Background())
		require.EqualError(t, err, "`atlas security scan` completed with errors:\ncommand requires 'atlas login'")
		require.Empty(t, act.output)
	})
}
