// Copyright 2021-present The Atlas Authors. All rights reserved.
// This source code is licensed under the Apache 2.0 license found
// in the LICENSE file in the root directory of this source tree.

package atlasaction

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"ariga.io/atlas/atlasexec"
	"ariga.io/atlas/sql/sqlcheck"
	"github.com/stretchr/testify/require"
)

const headSHA = "3f9c2ab5e1d47b0c8a2f6e9d4b1c7a0e5f3d2c1b"

// headPR is the trigger context of a pull request on GitHub, as GetTriggerContext sets it.
func headPR() *TriggerContext {
	return &TriggerContext{
		Act:     &mockAction{inputs: map[string]string{"dir": "file://migrations"}},
		SCMType: atlasexec.SCMTypeGithub,
		RepoURL: "https://github.com/acme/app",
		Commit:  "9e8d7c6b5a49382716051f2e3d4c5b6a79881726", // The merge commit GitHub runs on.
		RunURL:  "https://github.com/acme/app/actions/runs/123",
		PullRequest: &PullRequest{
			Number: 131,
			URL:    "https://github.com/acme/app/pull/131",
			Commit: headSHA,
		},
	}
}

// headLintReport is a migrate lint report of one file in "migrations", with a destructive
// change that fails the check on line 3, and a data-dependent change on line 2.
func headLintReport() *MigrateLintReport {
	text := "-- Add the name column.\nALTER TABLE `users` ADD COLUMN `name` text NOT NULL;\nDROP TABLE `exports`;\n"
	f := &atlasexec.FileReport{
		Name:  "20261216120000.sql",
		Text:  text,
		Error: "Destructive changes detected",
		Reports: []sqlcheck.Report{
			{Text: "data dependent changes detected", Diagnostics: []sqlcheck.Diagnostic{{Pos: strings.Index(text, "ALTER"), Text: `Adding a non-nullable "text" column "name" on table "users" without a default value implicitly sets existing rows with ""`, Code: "MY101"}}},
			{Text: "destructive changes detected", Diagnostics: []sqlcheck.Diagnostic{{Pos: strings.Index(text, "DROP"), Text: `Dropping table "exports"`, Code: "DS102"}}},
		},
	}
	r := &atlasexec.SummaryReport{
		URL:   "https://acme.atlasgo.cloud/dirs/1/lint/2",
		Steps: []*atlasexec.StepReport{{Name: integrityStep, Text: "File atlas.sum is valid"}, {Name: "Analyze 20261216120000.sql", Text: "2 reports were found in analysis", Result: f}},
		Files: []*atlasexec.FileReport{f},
	}
	r.Env.Dir = "migrations"
	return &MigrateLintReport{DirName: "app", SummaryReport: r}
}

func TestCommentHead_Lint(t *testing.T) {
	h := lintHead(headPR(), headLintReport())
	require.Equal(t, "Migration lint", h.Kind)
	require.Equal(t, "app", h.Name)
	// The name links to the migration directory in Atlas Cloud, and the footer to the report.
	require.Equal(t, "https://acme.atlasgo.cloud/dirs/1", h.NameLink)
	require.Equal(t, footerLink{Text: "View on Atlas Cloud", Href: "https://acme.atlasgo.cloud/dirs/1/lint/2"}, h.Footer[0])
	require.Equal(t, "🔴", h.Dot())
	require.Equal(t, " failed: 1 error, 1 warning", h.Verdict())
	// Only the report the file error names is an error. The findings don't name their
	// file, the only one.
	require.Equal(t, []*lintFinding{{Error: true, Label: "Destructive", Text: `Dropping table "exports"`, Code: "DS102"}}, h.Errors)
	require.Equal(t, []*lintFinding{{Label: "Data dependent", Text: `Adding a non-nullable "text" column "name" on table "users" without a default value implicitly sets existing rows with ""`, Code: "MY101"}}, h.Warnings)
	// The errors come first in the one list of findings.
	require.Equal(t, []*findingItem{{Error: true, Finding: h.Errors[0]}, {Finding: h.Warnings[0]}}, h.Items())
	// A step summary has the same findings.
	require.Equal(t, h.Items(), lintHead(nil, headLintReport()).Items())
}

func TestCommentHead_LintFiles(t *testing.T) {
	r := headLintReport()
	seed := &atlasexec.FileReport{
		Name:    "20261216120100_seed.sql",
		Text:    "INSERT INTO `users` (`id`) VALUES (1);\n",
		Reports: []sqlcheck.Report{{Text: "data dependent changes detected", Diagnostics: []sqlcheck.Diagnostic{{Text: "Inserting a row might fail"}}}},
	}
	r.Steps = append(r.Steps, &atlasexec.StepReport{Name: "Analyze 20261216120100_seed.sql", Result: seed})
	r.Files = append(r.Files, seed)
	h := lintHead(headPR(), r)
	require.Equal(t, " failed: 1 error, 2 warnings", h.Verdict())
	// With findings in more than one file, each knows its file, and each file has a list
	// under its name, which its findings don't repeat. The list folds under the name and the
	// counts of its file: open for the file with an error, closed for the one with warnings.
	require.Equal(t, "20261216120000.sql", h.Errors[0].Where)
	require.Equal(t, "20261216120000.sql", h.Warnings[0].Where)
	require.Equal(t, "20261216120100_seed.sql", h.Warnings[1].Where)
	s, err := renderLintComment(headPR(), &LintComment{Report: r}, githubCommentLimit)
	require.NoError(t, err)
	require.Contains(t, chipless(s), "</h3>\n\n<details open><summary><code>20261216120000.sql</code> · 1 error, 1 warning</summary>\n\n- **Destructive:** Dropping table \"exports\"\n- **Data dependent:** Adding a non-nullable")
	require.Contains(t, chipless(s), "\n\n<details><summary><code>20261216120100_seed.sql</code> · 1 warning</summary>\n\n- **Data dependent:** Inserting a row might fail\n\n</details>\n\n")
	require.NotContains(t, s, "</code>&nbsp;&nbsp;")
	// Lint checked two files, and only one has findings: the title names the directory, so
	// the findings are listed under their file.
	r = headLintReport()
	clean := &atlasexec.FileReport{Name: "20261216120100_clean.sql", Text: "CREATE TABLE t (id int);\n"}
	r.Steps = append(r.Steps, &atlasexec.StepReport{Name: "Analyze 20261216120100_clean.sql", Text: "0 reports were found in analysis", Result: clean})
	r.Files = append(r.Files, clean)
	gs := lintHead(headPR(), r).Groups()
	require.Len(t, gs, 1)
	require.Equal(t, "20261216120000.sql", gs[0].File)
	require.False(t, gs[0].Fold, "a list of one file has nothing to fold")
	// With one file, the findings have one list, which doesn't name it.
	gs = lintHead(headPR(), headLintReport()).Groups()
	require.Len(t, gs, 1)
	require.Empty(t, gs[0].File)
}

func TestCommentHead_SummaryInputs(t *testing.T) {
	// The step summary has no pull request, but it reads the inputs of the action, as the
	// comment does: the command hashes the directory in the format that lint read.
	summary := filepath.Join(t.TempDir(), "summary.md")
	env := map[string]string{"GITHUB_STEP_SUMMARY": summary, "INPUT_DIR": "file://migrations?format=golang-migrate"}
	r := headLintReport()
	r.Steps = []*atlasexec.StepReport{{Name: integrityStep, Text: "File atlas.sum is invalid", Error: "checksum mismatch"}}
	r.Files = []*atlasexec.FileReport{{Name: "20261216120000.sql", Error: "checksum mismatch"}}
	NewGitHub(func(k string) string { return env[k] }, io.Discard).MigrateLint(context.Background(), r.SummaryReport)
	b, err := os.ReadFile(summary)
	require.NoError(t, err)
	require.Contains(t, string(b), "atlas migrate hash --dir 'file://migrations?format=golang-migrate'")
}

func TestCommentHead_Groups(t *testing.T) {
	require.Nil(t, (&commentHead{}).Groups())
	// Unless the findings are listed by file, they share one list, as Items has it. A finding
	// names its file only if the file failed without a diagnostic.
	h := &commentHead{
		Errors:   []*lintFinding{{Error: true, Text: "executing statement", Where: "1.sql"}},
		Warnings: []*lintFinding{{Label: "Non-linear history", Text: "w"}},
	}
	require.Equal(t, []*findingGroup{{Errors: 1, Warnings: 1, Items: h.Items()}}, h.Groups())
	// Listed by file, each file has a list under its name: the findings of no file first, then
	// the files that failed, then the others, each in lint order. With findings in more than
	// one file, the list of each folds under its name.
	h = &commentHead{
		ByFile: true,
		Errors: []*lintFinding{{Error: true, Label: "Destructive", Text: "e1", Where: "3.sql"}},
		Warnings: []*lintFinding{
			{Label: "Data dependent", Text: "w1", Where: "1.sql"},
			{Label: "Non-linear history", Text: "w2"},
			{Label: "Backward incompatible", Text: "w3", Where: "3.sql"},
			{Label: "Data dependent", Text: "w4", Where: "1.sql"},
			{Label: "Data dependent", Text: "w5", Where: "2.sql"},
		},
	}
	require.Equal(t, []*findingGroup{
		{Warnings: 1, Items: []*findingItem{{Finding: &lintFinding{Label: "Non-linear history", Text: "w2"}}}},
		{File: "3.sql", Errors: 1, Warnings: 1, Fold: true, Items: []*findingItem{
			{Error: true, Finding: &lintFinding{Error: true, Label: "Destructive", Text: "e1"}},
			{Finding: &lintFinding{Label: "Backward incompatible", Text: "w3"}},
		}},
		{File: "1.sql", Warnings: 2, Fold: true, Items: []*findingItem{{Label: "Data dependent", Findings: []*lintFinding{{Text: "w1"}, {Text: "w4"}}}}},
		{File: "2.sql", Warnings: 1, Fold: true, Items: []*findingItem{{Finding: &lintFinding{Label: "Data dependent", Text: "w5"}}}},
	}, h.Groups())
	require.Equal(t, "3.sql", h.Errors[0].Where, "the findings keep their file")
	s, err := RenderTemplate("comment-findings", h, nil)
	require.NoError(t, err)
	require.Equal(t, "\n\n- **Non-linear history:** w2\n\n"+
		"<details open><summary><code>3.sql</code> · 1 error, 1 warning</summary>\n\n- **Destructive:** e1\n- **Backward incompatible:** w3\n\n</details>\n\n"+
		"<details><summary><code>1.sql</code> · 2 warnings</summary>\n\n- **Data dependent:**\n  - w1\n  - w4\n\n</details>\n\n"+
		"<details><summary><code>2.sql</code> · 1 warning</summary>\n\n- **Data dependent:** w5\n\n</details>\n", chipless(s))
}

func TestCommentHead_Folds(t *testing.T) {
	// The summary of a fold has the file name escaped as HTML, since GitHub reads no Markdown
	// in it, and the counts of the file. Files with errors start open, and the others closed.
	h := &commentHead{
		ByFile: true,
		Errors: []*lintFinding{{Error: true, Label: "Destructive", Text: `Dropping table "t"`, Where: "2_<a&b>.sql"}},
		Warnings: []*lintFinding{
			{Label: "Concurrent index violations", Text: "Add the `atlas:txmode none` directive", Where: "2_<a&b>.sql"},
			{Label: "Data dependent", Text: "w1", Where: "1_seed.sql"},
			{Label: "Data dependent", Text: "w2", Where: "1_seed.sql"},
		},
	}
	s, err := RenderTemplate("comment-findings", h, nil)
	require.NoError(t, err)
	require.Equal(t, "\n\n<details open><summary><code>2_&lt;a&amp;b&gt;.sql</code> · 1 error, 1 warning</summary>\n\n"+
		"- **Destructive:** Dropping table \"t\"\n- **Concurrent index violations:** Add the `atlas:txmode none` directive\n\n</details>\n\n"+
		"<details><summary><code>1_seed.sql</code> · 2 warnings</summary>\n\n- **Data dependent:**\n  - w1\n  - w2\n\n</details>\n", chipless(s))
	// The findings of one file have nothing to fold: the file name heads their list.
	h.Warnings = h.Warnings[:1]
	s, err = RenderTemplate("comment-findings", h, nil)
	require.NoError(t, err)
	require.NotContains(t, s, "<details")
	require.Contains(t, chipless(s), "\n\n<code>2\\_&lt;a&amp;b&gt;.sql</code>\n\n- **Destructive:**")
}

func TestEscapeMarkdownCode(t *testing.T) {
	for s, want := range map[string]string{
		// Code spans show as code, with their text as is. The rest is escaped as md does.
		"Add the `atlas:txmode none` directive to the header": "Add the `atlas:txmode none` directive to the header",
		"a_b `c_d*` e*f": "a\\_b `c_d*` e\\*f",
		"`<b>` & `x`":    "`<b>` &amp; `x`",
		// A backtick without a pair, or with nothing up to the next one, is text.
		"one ` tick":    "one \\` tick",
		"empty `` span": "empty \\`\\` span",
		// A code span doesn't span lines, which would end the list item of its text.
		"`a\nb`": "\\`a b\\`",
	} {
		require.Equal(t, want, escapeMarkdownCode(s), s)
	}
}

func TestCommentHead_LintErrors(t *testing.T) {
	// A file the dev database rejected has an error and no report.
	r := headLintReport()
	f := r.Steps[1].Result
	f.Error, f.Reports = "executing statement: near \"TABLE\": syntax error", nil
	h := lintHead(headPR(), r)
	require.Equal(t, " failed: 1 error", h.Verdict())
	require.Equal(t, []*lintFinding{{Error: true, Text: f.Error, Where: f.Name}}, h.Errors)
	// The CLI reports it on the step that replays the files, which has no result, and on the file.
	r.Steps = []*atlasexec.StepReport{{Name: "Replay Migration Files", Text: "Failed loading changes on dev database", Error: f.Error}}
	r.Files = []*atlasexec.FileReport{{Name: f.Name, Error: f.Error}}
	require.Equal(t, h.Errors, lintHead(headPR(), r).Errors)
	// If no file has the error, the comment says which step failed.
	r.Files = nil
	require.Equal(t, []*lintFinding{{Error: true, Label: "Replay Migration Files", Text: f.Error}}, lintHead(headPR(), r).Errors)

	// The CLI joins the titles of the reports that failed a file.
	r = headLintReport()
	f = r.Steps[1].Result
	f.Error = "destructive changes detected; data dependent changes detected"
	h = lintHead(headPR(), r)
	require.Equal(t, " failed: 2 errors", h.Verdict())
	// They keep the order of the reports.
	require.Equal(t, "Data dependent", h.Errors[0].Label)
	require.Equal(t, "Destructive", h.Errors[1].Label)
	// What is not the title of a report is an error of the file.
	f.Error = "destructive changes detected; near \"TABLE\": syntax error"
	h = lintHead(headPR(), r)
	require.Equal(t, " failed: 2 errors, 1 warning", h.Verdict())
	require.Equal(t, &lintFinding{Error: true, Text: "near \"TABLE\": syntax error", Where: f.Name}, h.Errors[1])

	// A step that checks no file, such as the one for non-linear history.
	r = headLintReport()
	r.Steps = []*atlasexec.StepReport{{
		Name:   "Detected 1 non-additive change",
		Text:   "Pulling the the latest git changes might fix this warning",
		Result: &atlasexec.FileReport{Reports: []sqlcheck.Report{{Diagnostics: []sqlcheck.Diagnostic{{Text: "File 1.sql is missing or has been removed"}}}}},
	}}
	h = lintHead(headPR(), r)
	require.Equal(t, "🟡", h.Dot())
	require.Equal(t, []*lintFinding{{Label: "Detected 1 non-additive change", Text: "File 1.sql is missing or has been removed. Pulling the the latest git changes might fix this warning"}}, h.Warnings)
	require.Equal(t, []*findingItem{{Finding: h.Warnings[0]}}, h.Items())
	// If the config says it is an error, the step has it, and not its result.
	want := *h.Warnings[0]
	want.Error = true
	r.Steps[0].Error = r.Steps[0].Name
	h = lintHead(headPR(), r)
	require.Equal(t, " failed: 1 error", h.Verdict())
	require.Equal(t, []*lintFinding{&want}, h.Errors)

	// An invalid atlas.sum stops lint: the comment says how to fix it.
	r = headLintReport()
	r.Steps = []*atlasexec.StepReport{{Name: integrityStep, Text: "File atlas.sum is invalid", Error: "checksum mismatch"}}
	r.Files = []*atlasexec.FileReport{{Name: "20261216120000.sql", Error: "checksum mismatch"}}
	h = lintHead(headPR(), r)
	require.Equal(t, "🔴", h.Dot())
	require.Empty(t, h.Errors)
	require.Empty(t, h.Warnings)
	require.Equal(t, &sumError{Files: []string{"20261216120000.sql"}, Dir: "file://migrations"}, h.Sum)
	require.Equal(t, "<code>20261216120000.sql</code> doesn't match its hash in <code>atlas.sum</code>", h.Sum.HTML())
	require.Equal(t, "<code>atlas.sum</code> doesn't match the migration directory", (&sumError{}).HTML())
	require.Equal(t, "<code>1.sql</code>, <code>2.sql</code> and <code>3.sql</code> don't match their hashes in <code>atlas.sum</code>", (&sumError{Files: []string{"1.sql", "2.sql", "3.sql"}}).HTML())
	// The CLI reports it on atlas.sum, and names the file in the error.
	r.Files = []*atlasexec.FileReport{{Name: "atlas.sum", Error: "checksum mismatch (atlas.sum): L3: 20261216120000.sql was edited"}}
	require.Equal(t, h.Sum, lintHead(headPR(), r).Sum)
	s, err := RenderTemplate("migrate-lint-github.tmpl", r, headPR())
	require.NoError(t, err)
	require.Equal(t, `<h3>🔴 Migration lint for <a href="https://acme.atlasgo.cloud/dirs/1" target="_blank"><code>app</code></a> failed: <code>atlas.sum</code> is invalid</h3>
<p><code>20261216120000.sql</code> doesn't match its hash in <code>atlas.sum</code>, so lint stopped before checking any file. If the change is on purpose, update the sum file and push it:</p>

`+"```bash\natlas migrate hash --dir 'file://migrations'\n```", s)
	// A pull request controls the directory, and readers copy the command: the directory is
	// one quoted word for the shell, in a code block that it can't close.
	tc := headPR()
	tc.Act = &mockAction{inputs: map[string]string{"dir": "file://m/$(printf pwned)\n```\n**injected**"}}
	s, err = RenderTemplate("migrate-lint-github.tmpl", r, tc)
	require.NoError(t, err)
	require.True(t, strings.HasSuffix(s, "</p>\n\n````bash\natlas migrate hash --dir 'file://m/$(printf pwned)\n```\n**injected**'\n````"), s)
	// It hashes the directory as lint read it: in its working directory, with the dir and the
	// env that lint got, and the config and the variables of the env, whose values can be
	// secret. Only without a dir and an env does it use the path in the report, which has no
	// options, such as the format of the files.
	r.Env.Dir = "db/migrations"
	for _, tt := range []struct {
		inputs map[string]string
		want   string
	}{
		{
			inputs: map[string]string{"dir": "file://migrations?format=golang-migrate"},
			want:   "atlas migrate hash --dir 'file://migrations?format=golang-migrate'",
		},
		{
			// Without an env, atlas doesn't read the config and its variables.
			inputs: map[string]string{"working-directory": "db", "dir": "file://migrations", "config": "file://atlas.hcl", "vars": `{"url": "x"}`},
			want:   "cd 'db' && atlas migrate hash --dir 'file://migrations'",
		},
		{
			inputs: map[string]string{"working-directory": "./", "env": "ci"},
			want:   "atlas migrate hash --env 'ci'",
		},
		{
			inputs: map[string]string{
				"env":    "ci",
				"config": "file://base.hcl\nfile://atlas.hcl\n",
				"vars":   `{"url": "postgres://root:s3cr3t@db:5432/app", "token": "s3cr3t", "schemas": ["a", "b"]}`,
			},
			want: "atlas migrate hash --env 'ci' --config 'file://base.hcl,file://atlas.hcl' --var 'schemas=<schemas>' --var 'token=<token>' --var 'url=<url>'",
		},
		{
			// The env can set the format of the directory for a dir flag too.
			inputs: map[string]string{"dir": "file://migrations", "env": "ci"},
			want:   "atlas migrate hash --dir 'file://migrations' --env 'ci'",
		},
		{
			inputs: map[string]string{},
			want:   "atlas migrate hash --dir 'file://db/migrations'",
		},
	} {
		tc.Act = &mockAction{inputs: tt.inputs}
		cmd := lintHead(tc, r).Sum.Command()
		require.Equal(t, tt.want, cmd)
		require.NotContains(t, cmd, "s3cr3t")
	}
	// A file that was added or removed has no hash to match.
	r.Files[0].Error = "checksum mismatch (atlas.sum): L3: 20261216120000.sql was added"
	require.Empty(t, lintHead(headPR(), r).Sum.Files)
}

func TestShellQuote(t *testing.T) {
	for in, want := range map[string]string{
		"file://migrations":        `'file://migrations'`,
		"":                         `''`,
		"file://m/$(printf pwned)": `'file://m/$(printf pwned)'`,
		"it's":                     `'it'\''s'`,
	} {
		require.Equal(t, want, shellQuote(in), in)
	}
	t.Run("Shell", func(t *testing.T) {
		sh, err := exec.LookPath("sh")
		if err != nil {
			t.Skip("no shell to read the quoted values")
		}
		// The shell reads each value back as one word, byte for byte, and expands nothing.
		for _, v := range []string{"file://m/$(printf pwned)", "file://m/`printf pwned`", "file://m/${HOME}", "it's", "x'$(printf pwned)'y", "a\nb", `\'"`} {
			out, err := exec.Command(sh, "-c", "printf '%s' "+shellQuote(v)).Output()
			require.NoError(t, err, v)
			require.Equal(t, v, string(out))
		}
	})
}

func TestCommentHead_Checks(t *testing.T) {
	// The check annotations have the levels of the findings in the comment, which links to them.
	for _, err := range []string{
		"",
		"Destructive changes detected",
		"destructive changes detected; data dependent changes detected",
		"destructive changes detected; near \"TABLE\": syntax error",
		"near \"TABLE\": syntax error",
	} {
		r := headLintReport()
		r.Files[0].Error = err
		var out strings.Builder
		require.NoError(t, NewGitHub(func(string) string { return "" }, &out).addChecks(r.SummaryReport))
		h := lintHead(headPR(), r)
		require.Equal(t, len(h.Errors), strings.Count(out.String(), "::error "), err)
		require.Equal(t, len(h.Warnings), strings.Count(out.String(), "::warning "), err)
	}
}

func TestCommentHead_Plan(t *testing.T) {
	p := &atlasexec.SchemaPlan{
		Repo: "app",
		File: &atlasexec.SchemaPlanFile{URL: "atlas://app/plans/pr-131", Link: "https://acme.atlasgo.cloud/schemas/1/plans/2"},
		Lint: &atlasexec.SummaryReport{Steps: []*atlasexec.StepReport{{
			Name:   "Analyze pr-131.sql",
			Result: &atlasexec.FileReport{Name: "pr-131.sql", Reports: []sqlcheck.Report{{Text: "destructive changes detected", Diagnostics: []sqlcheck.Diagnostic{{Text: `Dropping table "exports"`, Code: "DS102"}}}}},
		}}},
	}
	h := planHead(headPR(), p)
	require.Equal(t, "Migration plan", h.Kind)
	require.Equal(t, "app", h.Name)
	require.Equal(t, "https://acme.atlasgo.cloud/schemas/1", h.NameLink)
	require.Equal(t, ": 1 lint warning", h.Verdict())
	// The plan is not a file of the pull request, so its findings name none.
	require.Equal(t, []*lintFinding{{Label: "Destructive", Text: `Dropping table "exports"`, Code: "DS102"}}, h.Warnings)
	// The footer is the one of the lint comments, with the plan in Atlas Cloud.
	require.Equal(t, []footerLink{
		{Text: "View on Atlas Cloud", Href: "https://acme.atlasgo.cloud/schemas/1/plans/2"},
		{Prefix: "Commit ", Text: "3f9c2ab", Href: "https://github.com/acme/app/pull/131/commits/" + headSHA, Code: true},
		{Text: "Workflow run", Href: "https://github.com/acme/app/actions/runs/123"},
	}, h.Footer)
	s, err := RenderTemplate("schema-plan-github.tmpl", &PlanComment{Plan: p}, headPR())
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(chipless(s), `<h3>🟡 Migration plan for <a href="https://acme.atlasgo.cloud/schemas/1" target="_blank"><code>app</code></a>: 1 lint warning</h3>

- **Destructive:** Dropping table "exports"
`), s)
	require.True(t, strings.HasSuffix(s, `<a href="https://github.com/acme/app/actions/runs/123" target="_blank">Workflow run</a></sub>`), s)

	// A plan that is not in Atlas Cloud has no links to it, and a plan without lint has no
	// verdict.
	p.File.Link, p.Lint = "", nil
	h = planHead(nil, p)
	require.Empty(t, h.NameLink)
	require.Equal(t, "", h.Verdict())
	require.Empty(t, h.Footer)
}

func TestCommentHead_SchemaLint(t *testing.T) {
	// The positions of schema lint come from the CLI's JSON, as in its report.
	var r SchemaLintReport
	require.NoError(t, json.Unmarshal([]byte(`{"URL":["file://schema.hcl"],"Steps":[
		{"Text":"naming violations detected","Diagnostics":[{"Pos":{"Filename":"schema.hcl","Start":{"Line":1}},"Text":"Table \"t1\" violates the naming policy","Code":"NM102"}]},
		{"Text":"rule \"primary-key-required\"","Error":true,"Diagnostics":[
			{"Pos":{"Filename":"schema.hcl","Start":{"Line":3}},"Text":"Table t1 must have a primary key"},
			{"Pos":{"Filename":"other.hcl","Start":{"Line":3}},"Text":"Table t2 must have a primary key"}
		]}
	]}`), &r))
	h := schemaLintHead(headPR(), &r)
	require.Equal(t, "schema.hcl", h.Name)
	require.Equal(t, " failed: 2 errors, 1 warning", h.Verdict())
	// The findings are in two files, so each names its file. The errors of one rule share
	// an item, which has its label once.
	require.Equal(t, []*findingItem{
		{Error: true, Label: "primary-key-required", Findings: []*lintFinding{
			{Error: true, Text: "Table t1 must have a primary key", Where: "schema.hcl"},
			{Error: true, Text: "Table t2 must have a primary key", Where: "other.hcl"},
		}},
		{Finding: &lintFinding{Label: "Naming violations", Text: `Table "t1" violates the naming policy`, Code: "NM102", Where: "schema.hcl"}},
	}, h.Items())
	// The comment lists them by file, the file that failed first, so a rule can show in each.
	require.Equal(t, []*findingGroup{
		{File: "schema.hcl", Errors: 1, Warnings: 1, Fold: true, Items: []*findingItem{
			{Error: true, Finding: &lintFinding{Error: true, Label: "primary-key-required", Text: "Table t1 must have a primary key"}},
			{Finding: &lintFinding{Label: "Naming violations", Text: `Table "t1" violates the naming policy`, Code: "NM102"}},
		}},
		{File: "other.hcl", Errors: 1, Fold: true, Items: []*findingItem{
			{Error: true, Finding: &lintFinding{Error: true, Label: "primary-key-required", Text: "Table t2 must have a primary key"}},
		}},
	}, h.Groups())
	// Schema lint has no Atlas Cloud page.
	require.Equal(t, "Commit ", h.Footer[0].Prefix)

	// In one file, the findings don't name it.
	r.Steps[1].Diagnostics = r.Steps[1].Diagnostics[:1]
	h = schemaLintHead(headPR(), &r)
	require.Empty(t, h.Errors[0].Where)
	require.Empty(t, h.Warnings[0].Where)
	require.Equal(t, []*findingGroup{{Errors: 1, Warnings: 1, Items: h.Items()}}, h.Groups())
	// Unless the title names more than that file, such as another schema or a directory of
	// them: then the findings are listed under their file, so readers can tell which has them.
	for _, u := range [][]string{{"file://schema.hcl", "file://other.hcl"}, {"file://schema"}} {
		r.URL = u
		h = schemaLintHead(headPR(), &r)
		gs := h.Groups()
		require.Len(t, gs, 1, u)
		require.Equal(t, "schema.hcl", gs[0].File, u)
		require.False(t, gs[0].Fold, u)
		require.Len(t, gs[0].Items, 2, u)
	}
}

func TestCommentHead_NameLink(t *testing.T) {
	for link, want := range map[string]string{
		"https://acme.atlasgo.cloud/dirs/1/lint/2":         "https://acme.atlasgo.cloud/dirs/1",
		"https://acme.atlasgo.cloud/dirs/1/lint/2?tab=erd": "https://acme.atlasgo.cloud/dirs/1",
		"https://acme.atlasgo.cloud/lint/2":                "", // Another shape names no directory.
		"https://acme.atlasgo.cloud/dirs/1":                "",
		"":                                                 "",
	} {
		require.Equal(t, want, dirLink(link), link)
	}
	// Without dir-name, the name is the local path of the directory, which is not in Atlas
	// Cloud, so only the report has a link.
	r := headLintReport()
	r.DirName = ""
	h := lintHead(headPR(), r)
	require.Equal(t, "migrations", h.Name)
	require.Empty(t, h.NameLink)
	require.Equal(t, "View on Atlas Cloud", h.Footer[0].Text)
	// A report that is not in Atlas Cloud has no links to it.
	r = headLintReport()
	r.URL = ""
	h = lintHead(headPR(), r)
	require.Empty(t, h.NameLink)
	require.Equal(t, "Commit ", h.Footer[0].Prefix)
}

func TestCommentHead_Footer(t *testing.T) {
	// Other CIs that comment on GitHub, such as CircleCI, set no run.
	tc := headPR()
	tc.RunURL = ""
	require.Equal(t, []footerLink{
		{Prefix: "Commit ", Text: "3f9c2ab", Href: "https://github.com/acme/app/pull/131/commits/" + headSHA, Code: true},
	}, footerLinks(tc, footerLink{}))
	require.Empty(t, footerLinks(nil, footerLink{}))
}

func TestCommentHead_Run(t *testing.T) {
	event := filepath.Join(t.TempDir(), "event.json")
	require.NoError(t, os.WriteFile(event, []byte(`{
		"pull_request": {"number": 131, "html_url": "https://github.com/acme/app/pull/131", "head": {"sha": "`+headSHA+`"}},
		"repository": {"html_url": "https://github.com/acme/app"}
	}`), 0600))
	env := map[string]string{"GITHUB_EVENT_PATH": event, "GITHUB_EVENT_NAME": "pull_request", "GITHUB_RUN_ID": "123", "GITHUB_SHA": headPR().Commit}
	tc, err := NewGitHub(func(k string) string { return env[k] }, io.Discard).GetTriggerContext(t.Context())
	require.NoError(t, err)
	require.Equal(t, footerLinks(headPR(), footerLink{}), footerLinks(tc, footerLink{}))
}

func TestCommentHead_Text(t *testing.T) {
	for title, want := range map[string]string{
		"destructive changes detected":           "Destructive",
		"backward incompatible changes detected": "Backward incompatible",
		"naming violations detected":             "Naming violations",
		// A custom rule shows its name as written, which can be anything.
		"primary-key-required rule violated": "primary-key-required",
		`rule "primary-key-required"`:        "primary-key-required",
		"PK.v2 rule violated":                "PK.v2",
		`rule "ändern-verboten"`:             "ändern-verboten",
		"":                                   "",
	} {
		require.Equal(t, want, findingLabel(title), title)
	}
	n := func(k int) []*lintFinding { return make([]*lintFinding, k) }
	for h, want := range map[*commentHead]string{
		{Kind: lintKind}:                               " passed",
		{Kind: lintKind, Warnings: n(2)}:               " passed with 2 warnings",
		{Kind: lintKind, Errors: n(1), Warnings: n(1)}: " failed: 1 error, 1 warning",
		{Kind: planKind}:                               ": no lint issues",
		{Kind: planKind, Warnings: n(3)}:               ": 3 lint warnings",
		{Kind: planKind, Errors: n(1), Warnings: n(2)}: ": 1 lint error, 2 warnings",
		{Kind: schemaLintKind, Errors: n(1200)}:        " failed: 1,200 errors",
	} {
		require.Equal(t, want, h.Verdict())
	}
	// The errors come first. The findings of a category share the item of the first of them,
	// which has their label once, and a finding without a category has an item of its own.
	e1 := &lintFinding{Error: true, Label: "Destructive", Text: "e1"}
	e2 := &lintFinding{Error: true, Text: "e2"}
	e3 := &lintFinding{Error: true, Text: "e3"}
	w1 := &lintFinding{Label: "Backward incompatible", Text: "w1"}
	w2 := &lintFinding{Label: "Data dependent", Text: "w2"}
	w3 := &lintFinding{Label: "Backward incompatible", Text: "w3", Where: "2.sql"}
	w4 := &lintFinding{Label: "Destructive", Text: "w4"}
	h := &commentHead{Errors: []*lintFinding{e1, e2, e3}, Warnings: []*lintFinding{w1, w2, w3, w4}}
	require.Equal(t, []*findingItem{
		{Error: true, Finding: e1},
		{Error: true, Finding: e2},
		{Error: true, Finding: e3},
		{Label: "Backward incompatible", Findings: []*lintFinding{{Text: "w1"}, {Text: "w3", Where: "2.sql"}}},
		{Finding: w2},
		{Finding: w4}, // A warning, so not in the item of the error.
	}, h.Items())
	require.Equal(t, "Backward incompatible", w1.Label, "the findings keep their label")
	require.Equal(t, "Add \\*, \\_x\\_ and \\[y\\](z) &lt;b&gt; \\`c\\` now", escapeMarkdown("Add *, _x_ and [y](z) <b> `c`\nnow"))
}

func TestCommentHead_Render(t *testing.T) {
	s, err := renderLintComment(headPR(), &LintComment{Report: headLintReport()}, githubCommentLimit)
	require.NoError(t, err)
	// The title counts the findings, and one list under it has them, errors first.
	require.True(t, strings.HasPrefix(chipless(s), `<h3>🔴 Migration lint for <a href="https://acme.atlasgo.cloud/dirs/1" target="_blank"><code>app</code></a> failed: 1 error, 1 warning</h3>

- **Destructive:** Dropping table "exports"
- **Data dependent:** Adding a non-nullable "text" column "name" on table "users" without a default value implicitly sets existing rows with ""
`), s)
	// The footer closes the comment.
	require.True(t, strings.HasSuffix(s, "\n"+`<sub><a href="https://acme.atlasgo.cloud/dirs/1/lint/2" target="_blank">View on Atlas Cloud</a> · Commit <a href="https://github.com/acme/app/pull/131/commits/`+headSHA+`" target="_blank"><code>3f9c2ab</code></a> · <a href="https://github.com/acme/app/actions/runs/123" target="_blank">Workflow run</a></sub>`), s)
	require.NotContains(t, chipless(s), "<img", "the only images are the chips")

	// The findings of a category are one item, with the label once.
	r := headLintReport()
	f := r.Files[0]
	f.Error, f.Text = "", "DROP TABLE `exports`;\nDROP TABLE `users`;\n"
	f.Reports = []sqlcheck.Report{{Text: "destructive changes detected", Diagnostics: []sqlcheck.Diagnostic{
		{Pos: 0, Text: `Dropping table "exports"`, Code: "DS102"},
		{Pos: strings.Index(f.Text, "DROP TABLE `users`"), Text: `Dropping table "users"`, Code: "DS102"},
	}}}
	s, err = renderLintComment(nil, &LintComment{Report: r}, githubCommentLimit)
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(chipless(s), `<h3>🟡 Migration lint for <a href="https://acme.atlasgo.cloud/dirs/1" target="_blank"><code>app</code></a> passed with 2 warnings</h3>

- **Destructive:**
  - Dropping table "exports"
  - Dropping table "users"

`), s)
}

func TestCommentHead_Chips(t *testing.T) {
	// Each item starts with the chip of its severity, drawn as Copilot's review draws its own:
	// an image for each theme, and a PNG for clients without <picture>, such as email.
	errChip, err := RenderTemplate("comment-chip", true, nil)
	require.NoError(t, err)
	require.Equal(t, `<picture><source media="(prefers-color-scheme: dark)" srcset="https://atlasgo.io/u/atlas-action/chip-error-dark.svg?v=1"><source media="(prefers-color-scheme: light)" srcset="https://atlasgo.io/u/atlas-action/chip-error-light.svg?v=1"><img src="https://atlasgo.io/u/atlas-action/chip-error-light.png?v=1" alt="Error" width="66" height="18" align="texttop"></picture>`, errChip)
	warnChip, err := RenderTemplate("comment-chip", false, nil)
	require.NoError(t, err)
	require.Equal(t, strings.NewReplacer("chip-error", "chip-warning", `alt="Error"`, `alt="Warning"`).Replace(errChip), warnChip)
	s, err := renderLintComment(headPR(), &LintComment{Report: headLintReport()}, githubCommentLimit)
	require.NoError(t, err)
	require.Contains(t, s, "</h3>\n\n- "+errChip+" **Destructive:** Dropping table \"exports\"\n- "+warnChip+" **Data dependent:** Adding")
	// An item of several findings has one chip, before its label.
	r := headLintReport()
	f := r.Files[0]
	f.Error, f.Text = "", "DROP TABLE `exports`;\nDROP TABLE `users`;\n"
	f.Reports = []sqlcheck.Report{{Text: "destructive changes detected", Diagnostics: []sqlcheck.Diagnostic{
		{Pos: 0, Text: `Dropping table "exports"`, Code: "DS102"},
		{Pos: strings.Index(f.Text, "DROP TABLE `users`"), Text: `Dropping table "users"`, Code: "DS102"},
	}}}
	s2, err := renderLintComment(nil, &LintComment{Report: r}, githubCommentLimit)
	require.NoError(t, err)
	require.Contains(t, s2, "\n- "+warnChip+" **Destructive:**\n  - Dropping table \"exports\"\n  - Dropping table \"users\"\n")
	require.Equal(t, 1, strings.Count(s2, "<picture>"))

	// A comment over the limit drops the chips before anything else, and only then.
	plain := chipless(s)
	require.Len(t, plain, len(s)-len(errChip+" ")-len(warnChip+" "))
	require.NotContains(t, plain, "<picture>")
	for limit, want := range map[int]string{len(s): s, len(s) - 1: plain, len(plain): plain} {
		got, err := renderLintComment(headPR(), &LintComment{Report: headLintReport()}, limit)
		require.NoError(t, err)
		require.Equal(t, want, got, "limit %d", limit)
	}
	got, ok := fit(s, len(plain)-1)
	require.False(t, ok, "it doesn't fit without the chips either")
	require.Equal(t, plain, got)
}

func TestCommentHead_Drop(t *testing.T) {
	// Atlas reports a dropped table twice: as destructive, and as backward incompatible.
	// The comment shows both, as the annotations do, so their counts are the same.
	r := headLintReport()
	f := r.Files[0]
	drop := strings.Index(f.Text, "DROP")
	f.Reports = []sqlcheck.Report{
		{Text: "destructive changes detected", Diagnostics: []sqlcheck.Diagnostic{{Pos: drop, Text: `Dropping table "exports"`, Code: "DS102"}}},
		{Text: "backward incompatible changes detected", Diagnostics: []sqlcheck.Diagnostic{{Pos: drop, Text: `Clients using table "exports" will fail`, Code: "BC103"}}},
	}
	h := lintHead(headPR(), r)
	require.Equal(t, " failed: 1 error, 1 warning", h.Verdict())
	s, err := renderLintComment(headPR(), &LintComment{Report: r}, githubCommentLimit)
	require.NoError(t, err)
	require.Contains(t, chipless(s), "</h3>\n\n- **Destructive:** Dropping table \"exports\"\n- **Backward incompatible:** Clients using table \"exports\" will fail\n\n")
	var out strings.Builder
	require.NoError(t, NewGitHub(func(string) string { return "" }, &out).addChecks(r.SummaryReport))
	require.Equal(t, 1, strings.Count(out.String(), "::error "))
	require.Equal(t, 1, strings.Count(out.String(), "::warning "))
}
