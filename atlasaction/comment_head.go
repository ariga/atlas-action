// Copyright 2021-present The Atlas Authors. All rights reserved.
// This source code is licensed under the Apache 2.0 license found
// in the LICENSE file in the root directory of this source tree.

package atlasaction

import (
	"cmp"
	"encoding/json"
	"maps"
	"path"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"ariga.io/atlas/atlasexec"
	"ariga.io/atlas/sql/migrate"
	"ariga.io/atlas/sql/sqlcheck"
)

// The kinds of comments that start with a commentHead.
const (
	planKind       = "Migration plan"
	lintKind       = "Migration lint"
	schemaLintKind = "Schema lint"
)

// integrityStep is the migrate lint step that checks the migration directory against
// its atlas.sum file. An error in it stops lint before it checks any file.
const integrityStep = "Migration Integrity Check"

// sumEdited matches the error the CLI reports on atlas.sum for a file that was edited, e.g.
// "checksum mismatch (atlas.sum): L3: 1.sql was edited".
var sumEdited = regexp.MustCompile(`: L\d+: (.+) was edited\s*$`)

type (
	// commentHead is the data of the start and the end of the plan and lint comments on
	// GitHub: a title with the verdict, the lint findings, and the footer links. What is
	// between them, such as the change summary, has its own data.
	commentHead struct {
		Kind     string         // planKind, lintKind or schemaLintKind.
		Name     string         // The schema repository, the dir-name, or the linted schema.
		NameLink string         // The schema or the migration directory in Atlas Cloud.
		Errors   []*lintFinding // Findings that fail the lint check, data loss first.
		Warnings []*lintFinding // The other findings, data loss first.
		NoLint   bool           // A plan without a lint report has no verdict.
		Sum      *sumError      // atlas.sum doesn't match the migration directory.
		ByFile   bool           // List the findings by file, as the title doesn't say which has them.
		Footer   []footerLink
	}
	// lintFinding is an item of the errors or the warnings list: a diagnostic, or an error
	// without one.
	lintFinding struct {
		Error bool   // The finding fails the lint check. Otherwise, it is a warning.
		Label string // The kind of change, from the report title, e.g. "Destructive".
		Text  string // The diagnostic, as Atlas writes it.
		Code  string // The check, e.g. "DS102". Only used for sorting: the annotation shows it.
		Where string // Its file, if the findings are listed by file or the file failed without a diagnostic.
	}
	// findingItem is an item of the findings list: a finding, or the findings of a category
	// under its label, which shows once.
	findingItem struct {
		Error    bool           // The findings fail the lint check. Otherwise, they are warnings.
		Finding  *lintFinding   // A finding alone in its category, or without one.
		Label    string         // Otherwise, the category of the findings,
		Findings []*lintFinding // which show without their label.
	}
	// findingGroup is a findings list: all the findings, or those of a file, under its name.
	findingGroup struct {
		File     string // The file of the findings, if they span files.
		Errors   int    // The number of its findings that fail the lint check,
		Warnings int    // and of the others.
		Fold     bool   // The findings are in more than one file, so the list folds under the file name.
		Items    []*findingItem
	}
	// sumError describes an atlas.sum that doesn't match the migration directory.
	sumError struct {
		Files   []string // The files whose hash doesn't match.
		WorkDir string   // The working directory of lint, where the command runs.
		Dir     string   // The --dir flag of `atlas migrate hash`, as lint got it,
		Env     string   // and its --env flag,
		Config  string   // its --config flag, the URLs joined with commas,
		Vars    []string // and the names of its --var flags, without their values.
	}
	// footerLink is a part of the comment footer.
	footerLink struct {
		Prefix string // Text before the link, e.g. "Commit ".
		Text   string // The link text.
		Href   string // Empty for plain text.
		Code   bool   // Show the text as code.
	}
)

// Dot marks the verdict before the title, as Copilot's review does: red if lint fails
// the check, yellow if it has warnings only, and green otherwise. It is an emoji, so it
// lines up with the text and shows where images don't load, such as in emails.
func (h *commentHead) Dot() string {
	switch {
	case len(h.Errors) > 0 || h.Sum != nil:
		return "🔴"
	case len(h.Warnings) > 0:
		return "🟡"
	default:
		return "🟢"
	}
}

// Verdict ends the title. An error fails the lint check, so lint says if it passed,
// and a plan, which is not a check, counts its findings. The templates write the
// verdict of an invalid atlas.sum, which has code in it.
func (h *commentHead) Verdict() string {
	if h.NoLint {
		return ""
	}
	counts := findingCounts(len(h.Errors), len(h.Warnings))
	switch {
	case h.Kind == planKind && len(counts) == 0:
		return ": no lint issues"
	case h.Kind == planKind:
		// "3 lint warnings", or "1 lint error, 2 warnings".
		return ": " + strings.Replace(strings.Join(counts, ", "), " ", " lint ", 1)
	case len(h.Errors) > 0:
		return " failed: " + strings.Join(counts, ", ")
	case len(h.Warnings) > 0:
		return " passed with " + strings.Join(counts, ", ")
	default:
		return " passed"
	}
}

// findingCounts counts the errors and the warnings that there are, e.g. "1 error", "2 warnings".
func findingCounts(errors, warnings int) []string {
	var counts []string
	if errors > 0 {
		counts = append(counts, plural(errors, "error"))
	}
	if warnings > 0 {
		counts = append(counts, plural(warnings, "warning"))
	}
	return counts
}

// Counts counts the findings of a folded list for its summary, e.g. "1 error, 2 warnings".
func (g *findingGroup) Counts() string {
	return strings.Join(findingCounts(g.Errors, g.Warnings), ", ")
}

// Items returns the items of the findings list: the errors first, since they failed the
// check, then the warnings. The findings of a category share the item of the first of
// them, so its label shows once.
func (h *commentHead) Items() []*findingItem {
	var items []*findingItem
	for i, l := range [][]*lintFinding{h.Errors, h.Warnings} {
		byLabel := make(map[string]*findingItem)
		for _, f := range l {
			it := byLabel[f.Label]
			if f.Label == "" || it == nil {
				it = &findingItem{Error: i == 0, Finding: f}
				items = append(items, it)
				if f.Label != "" {
					byLabel[f.Label] = it
				}
				continue
			}
			if it.Finding != nil {
				// A second finding of the category: the item has the label once, over both.
				it.Label, it.Findings, it.Finding = f.Label, []*lintFinding{unlabeled(it.Finding)}, nil
			}
			it.Findings = append(it.Findings, unlabeled(f))
		}
	}
	return items
}

// Groups returns the findings lists: one list, unless the findings are listed by file. Then
// each file has a list under its name, so the name shows once and the findings of a file
// stay together: the findings of no file come first, such as non-linear history, then the
// files that failed the check, then the others, each in lint order. With findings in more
// than one file, the list of each folds under its name, so readers can close the files
// they read.
func (h *commentHead) Groups() []*findingGroup {
	switch {
	case len(h.Errors)+len(h.Warnings) == 0:
		return nil
	case !h.ByFile:
		// A finding names its file only if the file failed without a diagnostic.
		return []*findingGroup{{Errors: len(h.Errors), Warnings: len(h.Warnings), Items: h.Items()}}
	}
	var (
		files  []string                              // In the order of their first finding.
		byFile = make(map[string]*[2][]*lintFinding) // The errors and the warnings of a file.
	)
	for i, l := range [][]*lintFinding{h.Errors, h.Warnings} {
		for _, f := range l {
			g := byFile[f.Where]
			if g == nil {
				g = new([2][]*lintFinding)
				byFile[f.Where], files = g, append(files, f.Where)
			}
			c := *f
			c.Where = "" // The list says it.
			g[i] = append(g[i], &c)
		}
	}
	// The findings of no file lead: without a name over them, their list would join the
	// list before it.
	if byFile[""] != nil {
		files = append([]string{""}, slices.DeleteFunc(files, func(f string) bool { return f == "" })...)
	}
	var (
		gs    = make([]*findingGroup, len(files))
		named int // The files with findings.
	)
	for i, f := range files {
		g := byFile[f]
		gs[i] = &findingGroup{File: f, Errors: len(g[0]), Warnings: len(g[1]), Items: (&commentHead{Errors: g[0], Warnings: g[1]}).Items()}
		if f != "" {
			named++
		}
	}
	if named > 1 {
		for _, g := range gs {
			g.Fold = g.File != ""
		}
	}
	return gs
}

// unlabeled returns a copy of a finding without its label, which its category shows.
func unlabeled(f *lintFinding) *lintFinding {
	c := *f
	c.Label = ""
	return &c
}

// add adds a finding to its list.
func (h *commentHead) add(f *lintFinding) {
	if f.Error {
		h.Errors = append(h.Errors, f)
	} else {
		h.Warnings = append(h.Warnings, f)
	}
}

// addSteps adds the findings of the lint steps that have issues: the diagnostics of their
// reports, and the errors that have none. If where is set, it returns where the finding
// at pos of a linted file is, and its link. pos is -1 for the file itself.
func (h *commentHead) addSteps(lint *atlasexec.SummaryReport, where func(f *atlasexec.FileReport, pos int) string) {
	at := func(lf *lintFinding, f *atlasexec.FileReport, pos int) {
		if where != nil && f.Name != "" {
			lf.Where = where(f, pos)
		}
	}
	for _, s := range filterIssues(lint.Steps) {
		r := s.Result
		if r == nil || (r.Error == "" && len(r.Reports) == 0) {
			// The step failed without a report. If the dev database rejected a statement,
			// the CLI reports the same error on the file it is in.
			lf := &lintFinding{Error: true, Label: s.Name, Text: s.Error}
			i := slices.IndexFunc(lint.Files, func(f *atlasexec.FileReport) bool { return f.Error == s.Error })
			if where != nil && i != -1 {
				lf.Label = "" // The file says where it failed.
				at(lf, lint.Files[i], -1)
			}
			h.add(lf)
			continue
		}
		// Each diagnostic is a finding, as each is an annotation: when Atlas reports a change
		// twice, such as a dropped table as destructive and as breaking its clients, both show.
		for _, rep := range r.Reports {
			// If the config makes non-linear history an error, the step has it, and not the result.
			isErr := s.Error != "" || failedFile(r, rep.Text)
			label := findingLabel(rep.Text)
			if label == "" && r.Name == "" {
				label = s.Name // A step that checks no file, such as the one for non-linear history.
			}
			if len(rep.Diagnostics) == 0 {
				lf := &lintFinding{Error: isErr, Label: label, Text: cmp.Or(rep.Desc, rep.Text)}
				at(lf, r, -1)
				h.add(lf)
				continue
			}
			for _, d := range rep.Diagnostics {
				lf := &lintFinding{Error: isErr, Label: label, Text: d.Text, Code: d.Code}
				if r.Name == "" {
					lf.Text = sentences(d.Text, s.Text) // The step text says how to fix it.
				}
				at(lf, r, d.Pos)
				h.add(lf)
			}
		}
		if text := unreportedError(r); text != "" {
			lf := &lintFinding{Error: true, Text: text}
			at(lf, r, -1)
			h.add(lf)
		}
	}
}

// fileErrors returns the errors of a linted file. The CLI joins the errors of the analyzers
// that failed it, each the title of a report, e.g. "destructive changes detected; naming
// violations detected".
func fileErrors(f *atlasexec.FileReport) []string {
	if f.Error == "" {
		return nil
	}
	return strings.Split(f.Error, "; ")
}

// failedFile reports if the report with the given title failed the linted file. The other
// reports of the file are warnings.
func failedFile(f *atlasexec.FileReport, title string) bool {
	return slices.ContainsFunc(fileErrors(f), func(e string) bool { return strings.EqualFold(e, title) })
}

// unreportedError returns the error of a linted file without the titles of its reports:
// what failed it without one, e.g. a statement that the dev database rejected.
func unreportedError(f *atlasexec.FileReport) string {
	return strings.Join(slices.DeleteFunc(fileErrors(f), func(e string) bool {
		return slices.ContainsFunc(f.Reports, func(r sqlcheck.Report) bool { return strings.EqualFold(r.Text, e) })
	}), "; ")
}

// planHead returns the head of the schema plan comment. The plan is not a file of the
// pull request, so its findings have no line.
func planHead(tc *TriggerContext, p *atlasexec.SchemaPlan) *commentHead {
	h := &commentHead{Kind: planKind, Name: p.Repo, NoLint: p.Lint == nil}
	// Only a plan in Atlas Cloud has links: its name to the schema, and the footer to the plan.
	var cloud footerLink
	if f := p.File; f != nil && f.Link != "" {
		h.NameLink = repoLink(f.Link)
		cloud = footerLink{Text: "View on Atlas Cloud", Href: f.Link}
	}
	if p.Lint != nil {
		h.addSteps(p.Lint, nil)
	}
	h.Footer = footerLinks(tc, cloud)
	return h
}

// lintHead returns the head of the migrate lint comment. Its name links to the migration
// directory in Atlas Cloud, and its footer to the lint report, when the report is there.
func lintHead(tc *TriggerContext, r *MigrateLintReport) *commentHead {
	h := &commentHead{Kind: lintKind, Name: r.DirName}
	rep := r.SummaryReport
	if rep == nil {
		return h
	}
	switch {
	case h.Name != "":
	case rep.Env.Dir == ".":
		h.Name = "working directory"
	default:
		h.Name = rep.Env.Dir
	}
	var cloud footerLink
	if rep.URL != "" {
		cloud = footerLink{Text: "View on Atlas Cloud", Href: rep.URL}
		if r.DirName != "" { // The name of the directory in Atlas Cloud, and not a local path.
			h.NameLink = dirLink(rep.URL)
		}
	}
	h.Footer = footerLinks(tc, cloud)
	for _, s := range rep.Steps {
		if s.Name == integrityStep && s.Error != "" {
			// The command hashes the directory as lint read it: in its working directory, with
			// the dir and the env that lint got. The options of a directory URL, such as
			// ?format=golang-migrate, change the files it hashes, and the report has only its
			// path. An env can set them even for a dir flag, and needs its config and variables.
			h.Sum = &sumError{Dir: tc.input("dir"), Env: tc.input("env")}
			switch {
			case h.Sum.Env != "":
				h.Sum.Config, h.Sum.Vars = tc.configURL(), tc.varNames()
			case h.Sum.Dir == "":
				h.Sum.Dir = "file://" + rep.Env.Dir
			}
			if wd := tc.input("working-directory"); path.Clean(wd) != "." {
				h.Sum.WorkDir = wd
			}
			for _, f := range rep.Files {
				switch {
				case f == nil || f.Error == "":
				case f.Name != migrate.HashFileName:
					h.Sum.Files = append(h.Sum.Files, f.Name)
				default:
					// The CLI reports the error on atlas.sum, and names the file in it. A file that
					// was added or removed has no hash to compare, so it is not named.
					if m := sumEdited.FindStringSubmatch(f.Error); m != nil {
						h.Sum.Files = append(h.Sum.Files, m[1])
					}
				}
			}
			return h
		}
	}
	// The findings are listed by file if lint checked more than one file, even if only one has
	// findings, as the title names the directory. Otherwise, a finding names its file only if
	// the file failed without a diagnostic, whose error doesn't say where it is.
	files := make(map[string]bool)
	for _, s := range filterIssues(rep.Steps) {
		if s.Result != nil && s.Result.Name != "" {
			files[s.Result.Name] = true
		}
	}
	h.ByFile = len(files) > 1 || len(rep.Files) > 1
	h.addSteps(rep, func(f *atlasexec.FileReport, pos int) string {
		if pos < 0 || h.ByFile {
			return f.Name
		}
		return ""
	})
	return h
}

// schemaLintHead returns the head of the schema lint comment. Its reports say if they
// are errors, and its diagnostics have their file and line.
func schemaLintHead(tc *TriggerContext, r *SchemaLintReport) *commentHead {
	names := make([]string, len(r.URL))
	for i, u := range r.URL {
		names[i] = strings.TrimPrefix(u, "file://")
	}
	h := &commentHead{
		Kind:   schemaLintKind,
		Name:   strings.Join(names, ", "),
		Footer: footerLinks(tc, footerLink{}), // Schema lint has no page in Atlas Cloud.
	}
	if r.SchemaLintReport == nil {
		return h
	}
	files := make(map[string]bool) // The files of the findings.
	for _, s := range r.Steps {
		for _, d := range s.Diagnostics {
			if d.Pos != nil && d.Pos.Filename != "" {
				files[d.Pos.Filename] = true
			}
		}
	}
	// The findings are listed by file, unless they are all in the one schema the title names.
	// It can name several schemas, or a directory of them.
	h.ByFile = len(files) > 1 || (len(files) == 1 && (len(names) != 1 || !files[names[0]]))
	for _, s := range r.Steps {
		label := findingLabel(s.Text)
		if len(s.Diagnostics) == 0 {
			h.add(&lintFinding{Error: s.Error, Label: label, Text: cmp.Or(s.Desc, s.Text)})
			continue
		}
		for _, d := range s.Diagnostics {
			lf := &lintFinding{Error: s.Error, Label: label, Text: d.Text, Code: d.Code}
			if d.Pos != nil && h.ByFile {
				lf.Where = d.Pos.Filename
			}
			h.add(lf)
		}
	}
	return h
}

// Command returns the command that updates atlas.sum, its values quoted for the shell.
// A variable has a placeholder for its value, which can be secret.
func (s *sumError) Command() string {
	var b strings.Builder
	if s.WorkDir != "" {
		b.WriteString("cd " + shellQuote(s.WorkDir) + " && ")
	}
	b.WriteString("atlas migrate hash")
	for _, f := range [...]struct{ name, value string }{{"dir", s.Dir}, {"env", s.Env}, {"config", s.Config}} {
		if f.value != "" {
			b.WriteString(" --" + f.name + " " + shellQuote(f.value))
		}
	}
	for _, v := range s.Vars {
		b.WriteString(" --var " + shellQuote(v+"=<"+v+">"))
	}
	return b.String()
}

// HTML starts the sentence that says what doesn't match atlas.sum.
func (s *sumError) HTML() string {
	files := make([]string, len(s.Files))
	for i, f := range s.Files {
		files[i] = "<code>" + escapeHTML(f) + "</code>"
	}
	switch n := len(files); n {
	case 0:
		return "<code>atlas.sum</code> doesn't match the migration directory"
	case 1:
		return files[0] + " doesn't match its hash in <code>atlas.sum</code>"
	default:
		return strings.Join(files[:n-1], ", ") + " and " + files[n-1] + " don't match their hashes in <code>atlas.sum</code>"
	}
}

// findingLabel returns the kind of change a lint report is about, from its title:
// "destructive changes detected" is "Destructive". A custom rule has no kind, and its
// label is its name as its author wrote it, which can be anything: the title
// "primary-key-required rule violated", or `rule "primary-key-required"`, is
// "primary-key-required".
func findingLabel(title string) string {
	if name, ok := strings.CutSuffix(title, " rule violated"); ok {
		return name
	}
	if name, ok := strings.CutPrefix(title, `rule "`); ok {
		return strings.TrimSuffix(name, `"`)
	}
	title = strings.TrimSuffix(title, " changes detected")
	title = strings.TrimSuffix(title, " detected")
	if title == "" {
		return ""
	}
	r, n := utf8.DecodeRuneInString(title)
	return string(unicode.ToUpper(r)) + title[n:]
}

// sentences joins two sentences of Atlas's text.
func sentences(a, b string) string {
	a, b = strings.TrimSpace(a), strings.TrimSpace(b)
	switch {
	case a == "" || b == "":
		return a + b
	case strings.HasSuffix(a, "."):
		return a + " " + b
	default:
		return a + ". " + b
	}
}

// footerLinks returns the links of the comment footer: the plan or the lint report in
// Atlas Cloud, if any, then the commit and the workflow run. A step summary has no
// trigger context, and is shown on the page of the run, so it has only the first.
func footerLinks(tc *TriggerContext, cloud footerLink) []footerLink {
	var links []footerLink
	if cloud.Text != "" {
		links = append(links, cloud)
	}
	if tc == nil {
		return links
	}
	// The head of the pull request, and not the merge commit that GitHub Actions runs on.
	if pr := tc.PullRequest; pr != nil && pr.URL != "" && pr.Commit != "" {
		links = append(links, footerLink{
			Prefix: "Commit ",
			Text:   pr.Commit[:min(7, len(pr.Commit))],
			Href:   pr.URL + "/commits/" + pr.Commit,
			Code:   true,
		})
	}
	if tc.RunURL != "" {
		links = append(links, footerLink{Text: "Workflow run", Href: tc.RunURL})
	}
	return links
}

// input returns the action input of the given name, or "" without an action.
func (tc *TriggerContext) input(name string) string {
	if tc == nil || tc.Act == nil {
		return ""
	}
	return tc.Act.GetInput(name)
}

// configURL returns the config input as lint passes it to atlas: its URLs joined with commas.
func (tc *TriggerContext) configURL() string {
	if tc == nil || tc.Act == nil {
		return ""
	}
	return (&Actions{Action: tc.Act}).GetConfigURL()
}

// varNames returns the sorted names of the variables that lint passes to atlas.
func (tc *TriggerContext) varNames() []string {
	var vars atlasexec.Vars2
	if json.Unmarshal([]byte(tc.input("vars")), &vars) != nil {
		return nil // Lint stops the action on vars that aren't JSON, so it passes none.
	}
	return slices.Sorted(maps.Keys(vars))
}

// dirReport matches the link of a lint report in Atlas Cloud, with the link of its
// migration directory as the submatch.
var dirReport = regexp.MustCompile(`^(https?://[^/]+/dirs/[^/?#]+)/lint/[^/?#]+`)

// dirLink returns the link of the migration directory in Atlas Cloud from the link of
// one of its lint reports: "https://acme.atlasgo.cloud/dirs/1/lint/2" is in
// "https://acme.atlasgo.cloud/dirs/1". A link of another shape gives none.
func dirLink(reportLink string) string {
	if m := dirReport.FindStringSubmatch(reportLink); m != nil {
		return m[1]
	}
	return ""
}

// repoLink returns the link of the schema repository in Atlas Cloud from the link of
// one of its plans: "https://acme.atlasgo.cloud/schemas/1/plans/2" is in
// "https://acme.atlasgo.cloud/schemas/1".
func repoLink(planLink string) string {
	if i := strings.LastIndex(planLink, "/plans/"); i != -1 {
		return planLink[:i]
	}
	return planLink
}

var (
	// escapeHTML escapes the text characters that HTML would read as markup.
	escapeHTML = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace
	// escapeMarkdown escapes text for a line of Markdown: the characters HTML reads as
	// markup as entities, and the ones Markdown reads as formatting with a backslash.
	// Line breaks become spaces, so a text stays in its list item.
	escapeMarkdown = strings.NewReplacer(
		"&", "&amp;", "<", "&lt;", ">", "&gt;",
		`\`, `\\`, "`", "\\`", "*", `\*`, "_", `\_`, "[", `\[`, "]", `\]`, "~", `\~`,
		"\r\n", " ", "\n", " ",
	).Replace
	// codeSpan matches a code span on one line of text, such as `atlas:txmode none`.
	codeSpan = regexp.MustCompile("`[^`\r\n]+`")
)

// escapeMarkdownCode escapes text for a line of Markdown as escapeMarkdown does, except for
// its code spans on one line, such as `atlas:txmode none` in a diagnostic: Markdown shows
// them as code, and their text as is.
func escapeMarkdownCode(s string) string {
	var (
		b    strings.Builder
		last int
	)
	for _, m := range codeSpan.FindAllStringIndex(s, -1) {
		b.WriteString(escapeMarkdown(s[last:m[0]]))
		b.WriteString(s[m[0]:m[1]])
		last = m[1]
	}
	b.WriteString(escapeMarkdown(s[last:]))
	return b.String()
}

// fit returns the comment if it is within the limit, or else the comment without the chips
// of its findings, which take some 400 characters each, and whether that is.
func fit(s string, limit int) (string, bool) {
	if len(s) <= limit {
		return s, true
	}
	s = chipless(s)
	return s, len(s) <= limit
}

// chipless returns the comment without the chips of its findings.
func chipless(s string) string {
	for _, e := range []bool{true, false} {
		if chip, err := RenderTemplate("comment-chip", e, nil); err == nil {
			s = strings.ReplaceAll(s, chip+" ", "")
		}
	}
	return s
}

// shellQuote quotes s as one word for a POSIX shell, as toShellExport does. Inside single
// quotes the shell expands nothing, such as $(…), `…` or $VAR, and each single quote in s
// ends the quoted text, adds an escaped quote and starts a new quoted text. A pull request
// controls the values that the comments put in commands, and readers copy them to a shell.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
