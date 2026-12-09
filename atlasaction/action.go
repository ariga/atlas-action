// Copyright 2021-present The Atlas Authors. All rights reserved.
// This source code is licensed under the Apache 2.0 license found
// in the LICENSE file in the root directory of this source tree.

package atlasaction

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"maps"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"text/template"
	"time"

	"ariga.io/atlas-action/atlasaction/cloud"
	"ariga.io/atlas/atlasexec"
	"ariga.io/atlas/sql/migrate"
	"ariga.io/atlas/sql/sqlclient"
	"github.com/fatih/color"
	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsimple"
	"github.com/hashicorp/hcl/v2/hclwrite"
	"github.com/zclconf/go-cty/cty"
)

type (
	// Actions holds the runtime for the actions to run.
	// This helps to inject the runtime dependencies. Like the SCM client, Atlas client, etc.
	Actions struct {
		Action
		Version     string
		Atlas       AtlasExec
		CmdExecutor func(ctx context.Context, name string, args ...string) *exec.Cmd
		CloudClient func(string, string, *atlasexec.Version) CloudClient
	}

	// Action interface for Atlas.
	Action interface {
		Logger
		// GetType returns the type of atlasexec trigger Type. e.g. "GITHUB_ACTION"
		// The value is used to identify the type on CI-Run page in Atlas Cloud.
		GetType() atlasexec.TriggerType
		// Getenv returns the value of the environment variable with the given name.
		Getenv(string) string
		// GetInput returns the value of the input with the given name.
		GetInput(string) string
		// SetOutput sets the value of the output with the given name.
		SetOutput(string, string)
		// GetTriggerContext returns the context of the trigger event.
		GetTriggerContext(context.Context) (*TriggerContext, error)
	}

	// Reporter is an interface for reporting the status of the actions.
	Reporter interface {
		MigrateApply(context.Context, *atlasexec.MigrateApply)
		MigrateLint(context.Context, *atlasexec.SummaryReport)
		SchemaPlan(context.Context, *atlasexec.SchemaPlan)
		SchemaApply(context.Context, *atlasexec.SchemaApply)
		SchemaLint(context.Context, *SchemaLintReport)
	}
	// SecurityScanReporter is implemented by the actions that report security scans.
	SecurityScanReporter interface {
		SecurityScan(context.Context, *atlasexec.SecurityScan)
	}
	// MigrateDriftReporter is implemented by the actions that report drift checks.
	MigrateDriftReporter interface {
		// MigrateDrift reports the checks of a run, one per target database.
		MigrateDrift(context.Context, []*atlasexec.MigrateDrift)
	}
	// PlanApprovalReporter is implemented by the actions that report the plan
	// that schema/apply stopped on, as the plan was not approved.
	PlanApprovalReporter interface {
		PlanApproval(context.Context, *PlanApproval)
	}
	// SCMClient contains methods for interacting with SCM platforms (GitHub, Gitlab etc...).
	SCMClient interface {
		// PullRequest returns information about a pull request.
		PullRequest(context.Context, int) (*PullRequest, error)
		// CreatePullRequest creates a pull request with the given title and body into the given base branch.
		CreatePullRequest(_ context.Context, head, base, title, body string) (*PullRequest, error)
		// CopilotSession returns the Copilot session for the current pull request, if there already is one.
		CopilotSession(context.Context, *TriggerContext) (string, error)
		// CommentCopilot comments on the pull request with the copilot response.
		CommentCopilot(_ context.Context, pr int, _ *Copilot) error
		// CommentLint comments on the pull request with the lint report.
		CommentLint(context.Context, *TriggerContext, *atlasexec.SummaryReport) error
		// CommentPlan comments on the pull request with the schema plan.
		CommentPlan(context.Context, *TriggerContext, *atlasexec.SchemaPlan) error
		// CommentSchemaLint comments on the pull request with the schema lint report.
		CommentSchemaLint(context.Context, *TriggerContext, *SchemaLintReport) error
	}
	// StackClient is implemented by the SCM clients that support stacked pull requests.
	StackClient interface {
		// OpenPullRequests returns the open pull requests whose head is the given branch
		// (if not empty), and whose base is the given branch (if not empty).
		OpenPullRequests(_ context.Context, head, base string) ([]*PullRequest, error)
		// Stack returns the stack of pull requests with the given number, or nil if there is none.
		Stack(_ context.Context, number int) (*Stack, error)
		// BranchHistory returns the heads the branch had, as the SCM recorded its
		// changes, even before a pull request was opened for it.
		BranchHistory(_ context.Context, branch string) (*BranchHistory, error)
		// ForcePushes returns the heads the branch had before and after each of its
		// force-pushes that the SCM recorded, newest first. The error wraps
		// github.ErrNotFound if the SCM does not record the changes of branches.
		ForcePushes(_ context.Context, branch string) ([]string, error)
	}
	Logger interface {
		// Infof logs an info message.
		Infof(string, ...interface{})
		// Warningf logs a warning message.
		Warningf(string, ...interface{})
		// Errorf logs an error message.
		Errorf(string, ...interface{})
		// Fatalf logs a fatal error message and exits the action.
		Fatalf(string, ...interface{})
	}

	// AtlasExec is the interface for the atlas exec client.
	AtlasExec interface {
		// Version returns the version of the atlas binary.
		Version(ctx context.Context) (*atlasexec.Version, error)
		// Login runs the `login` command.
		Login(ctx context.Context, params *atlasexec.LoginParams) error
		// CopilotStream runs the 'copilot' command in one-shot mode, streaming the messages.
		CopilotStream(context.Context, *atlasexec.CopilotParams) (atlasexec.Stream[*atlasexec.CopilotMessage], error)
		// MigrateStatus runs the `migrate status` command.
		MigrateStatus(context.Context, *atlasexec.MigrateStatusParams) (*atlasexec.MigrateStatus, error)
		// MigrateHash runs the `migrate hash` command.
		MigrateHash(context.Context, *atlasexec.MigrateHashParams) error
		// MigrateSet runs the `migrate set` command.
		MigrateSet(context.Context, *atlasexec.MigrateSetParams) error
		// MigrateDiff runs the `migrate diff --dry-run` command.
		MigrateDiff(ctx context.Context, params *atlasexec.MigrateDiffParams) (*atlasexec.MigrateDiff, error)
		// MigrateDriftSlice runs the `migrate drift` command and returns a report per checked database.
		MigrateDriftSlice(context.Context, *atlasexec.MigrateDriftParams) ([]*atlasexec.MigrateDrift, error)
		// MigrateRebase runs the `migrate rebase` command.
		MigrateRebase(context.Context, *atlasexec.MigrateRebaseParams) error
		// MigrateApplySlice runs the `migrate apply` command and returns the successful runs.
		MigrateApplySlice(context.Context, *atlasexec.MigrateApplyParams) ([]*atlasexec.MigrateApply, error)
		// MigrateDown runs the `migrate down` command.
		MigrateDown(context.Context, *atlasexec.MigrateDownParams) (*atlasexec.MigrateDown, error)
		// MigrateLintError runs the `migrate lint` command and fails if there are lint errors.
		MigrateLintError(context.Context, *atlasexec.MigrateLintParams) error
		// MigratePush runs the `migrate push` command.
		MigratePush(context.Context, *atlasexec.MigratePushParams) (string, error)
		// MigrateTest runs the `migrate test` command.
		MigrateTest(context.Context, *atlasexec.MigrateTestParams) (string, error)
		// MigrateLs runs the `migrate ls` command.
		MigrateLs(context.Context, *atlasexec.MigrateLsParams) (string, error)
		// SchemaInspect runs the `schema inspect` command.
		SchemaInspect(ctx context.Context, params *atlasexec.SchemaInspectParams) (string, error)
		// SchemaStatsInspect runs the `schema stats inspect` command.
		SchemaStatsInspect(ctx context.Context, params *atlasexec.SchemaStatsInspectParams) (string, error)
		// SchemaPush runs the `schema push` command.
		SchemaPush(context.Context, *atlasexec.SchemaPushParams) (*atlasexec.SchemaPush, error)
		// SchemaTest runs the `schema test` command.
		SchemaTest(context.Context, *atlasexec.SchemaTestParams) (string, error)
		// SchemaPlan runs the `schema plan` command.
		SchemaPlan(context.Context, *atlasexec.SchemaPlanParams) (*atlasexec.SchemaPlan, error)
		// SchemaLint runs the `schema lint` command.
		SchemaLint(context.Context, *atlasexec.SchemaLintParams) (*atlasexec.SchemaLintReport, error)
		// SchemaPlanList runs the `schema plan list` command.
		SchemaPlanList(context.Context, *atlasexec.SchemaPlanListParams) ([]atlasexec.SchemaPlanFile, error)
		// SchemaPlanLint runs the `schema plan lint` command.
		SchemaPlanLint(context.Context, *atlasexec.SchemaPlanLintParams) (*atlasexec.SchemaPlan, error)
		// SchemaPlanPull runs the `schema plan pull` command.
		SchemaPlanPull(context.Context, *atlasexec.SchemaPlanPullParams) (string, error)
		// SchemaPlanPush runs the `schema plan push` command.
		SchemaPlanPush(context.Context, *atlasexec.SchemaPlanPushParams) (string, error)
		// SchemaPlanApprove runs the `schema plan approve` command.
		SchemaPlanApprove(context.Context, *atlasexec.SchemaPlanApproveParams) (*atlasexec.SchemaPlanApprove, error)
		// SchemaApplySlice runs the `schema apply` command.
		SchemaApplySlice(context.Context, *atlasexec.SchemaApplyParams) ([]*atlasexec.SchemaApply, error)
		// ScriptExec runs the `script exec` command.
		ScriptExec(context.Context, *atlasexec.ScriptExecParams) (*atlasexec.ScriptExec, error)
		// ScriptQuery runs the `script query` command.
		ScriptQuery(context.Context, *atlasexec.ScriptQueryParams) (*atlasexec.ScriptExec, error)
		// ScriptLoop runs the `script loop` command.
		ScriptLoop(context.Context, *atlasexec.ScriptLoopParams) (*atlasexec.ScriptExec, error)
		// ScriptTest runs the `script test` command.
		ScriptTest(context.Context, *atlasexec.ScriptTestParams) (string, error)
		// ScriptPush runs the `script push` command.
		ScriptPush(context.Context, *atlasexec.ScriptPushParams) (*atlasexec.ScriptPush, error)
		// WhoAmI runs the `whoami` command.
		WhoAmI(context.Context, *atlasexec.WhoAmIParams) (*atlasexec.WhoAmI, error)
		// CloudRepoCreate runs the 'cloud repo create' command.
		CloudRepoCreate(ctx context.Context, params *atlasexec.CloudRepoCreateParams) (*atlasexec.CloudRepo, error)
		// SetStderr sets the standard error output for the client.
		SetStderr(io.Writer)
	}

	// SecurityScanner is implemented by the Atlas clients that run the `security scan` command.
	SecurityScanner interface {
		SecurityScan(context.Context, *atlasexec.SecurityScanParams) (*atlasexec.SecurityScan, error)
	}

	// CloudClient lets an action talk to Atlas Cloud.
	CloudClient interface {
		// SnapshotHash returns the latest snapshot hash for a monitored schema.
		SnapshotHash(context.Context, *cloud.SnapshotHashInput) (string, error)
		// PushSnapshot pushes a new snapshot version of a monitored schema to the cloud.
		PushSnapshot(context.Context, *cloud.PushSnapshotInput) (string, error)
	}

	// TriggerContext holds the context of the environment the action is running in.
	TriggerContext struct {
		Act           Action                    // Act is the action that is running.
		SCMType       atlasexec.SCMType         // Type of the SCM, e.g. "GITHUB" / "GITLAB" / "BITBUCKET".
		SCMClient     func() (SCMClient, error) // SCMClient returns a SCMClient for the current action.
		Repo          string                    // Repo is the repository name. e.g. "ariga/atlas-action".
		RepoURL       string                    // RepoURL is full URL of the repository. e.g. "https://github.com/ariga/atlas-action".
		DefaultBranch string                    // DefaultBranch is the default branch of the repository.
		Branch        string                    // Current Branch name.
		Commit        string                    // Commit SHA.
		Before        string                    // Commit SHA the branch pointed to before the push that triggered the action, if known.
		Actor         *Actor                    // Actor is the user who triggered the action.
		RerunCmd      string                    // RerunCmd is the command to rerun the action.

		PullRequest *PullRequest // PullRequest will be available if the event is "pull_request".
		Comment     *Comment     // Comment will be available if the event is "issue_comment".
	}

	// Actor holds the actor information.
	Actor struct {
		Name string // Username of the actor.
		ID   string // ID of the actor on the SCM.
	}

	// PullRequest holds the pull request information.
	PullRequest struct {
		Number int    // Pull Request Number
		URL    string // URL of the pull request. e.g "https://github.com/ariga/atlas-action/pull/1"
		Body   string // Body (description) of the pull request.
		Commit string // Latest commit SHA.
		Ref    string
		Base   string // Base branch of the pull request, if known.
		Stack  int    // Number of the stack the pull request belongs to, or 0 if it is not stacked.
	}
	// Stack is a stack of pull requests: a chain of pull requests in the same repository,
	// where the bottom one targets the stack base (its trunk), and each of the others
	// targets the head branch of the pull request below it.
	Stack struct {
		Number int          // Number of the stack.
		Base   string       // Base branch of the stack, its trunk.
		Layers []StackLayer // Pull requests of the stack, from the bottom to the top.
	}
	// BranchHistory is the record of the heads a branch had.
	BranchHistory struct {
		Heads     []string // Commits the branch pointed to before and after each recorded change, newest first.
		Created   bool     // Whether the record goes back to the creation of the branch, and so holds every head it had.
		Rewritten bool     // Whether the record has a force-push or a deletion of the branch.
	}
	// StackLayer is a pull request in a stack.
	StackLayer struct {
		Number int    // Pull request number.
		Branch string // Head branch of the pull request.
		Base   string // Base branch of the pull request.
		Open   bool   // Whether the pull request is open.
		Merged bool   // Whether the pull request was merged.
	}
	// Comment holds the comment information.
	Comment struct {
		Number int    // Pull Request Number
		URL    string // URL of the comment, e.g "https://github.com/ariga/atlas-action/pull/1#issuecomment-1234567890"
		Body   string // Body (description) of the comment
	}
	SchemaLintReport struct {
		URL []string `json:"URL,omitempty"` // Redacted schema URLs
		*atlasexec.SchemaLintReport
	}
	// MigrateLintReport is the data of the migrate lint comment.
	MigrateLintReport struct {
		DirName string // The dir-name input, which tells apart projects that lint the same path.
		*atlasexec.SummaryReport
	}
	// Copilot contains both the prompt and the response from Atlas Copilot.
	Copilot struct {
		Session, Prompt, Response string
	}
	// PlanApproval is a plan that schema/apply stopped on, as it was not approved.
	PlanApproval struct {
		Plan         *atlasexec.SchemaPlan // The plan. It has its lint report if this deployment created it.
		Origin       string                // How the plan was created, as its name tells, if it does. e.g. "in pull request #1".
		RerunCommand string                // The command that re-runs the deployment, if any.
	}
)

// AtlasDirectives returns the Atlas directives in the pull request body, and the other lines that start with
// "/atlas:", which are not directives. For example:
//
//	/atlas:nolint destructive
//
// A directive becomes a comment line in the migration of the plan, so only the directives the Atlas docs list for
// the description are taken, with plain values: any other character, such as a carriage return that some databases
// and tools take as the end of the comment, could make the rest of the line run as a statement.
func (p *PullRequest) AtlasDirectives() (ds, ignored []string) {
	if p == nil {
		return nil, nil
	}
	for l := range strings.SplitSeq(p.Body, "\n") {
		switch l = strings.TrimSpace(l); {
		case !strings.HasPrefix(l, "/atlas:"):
		case isDirective(l[1:]):
			ds = append(ds, l[1:])
		default:
			ignored = append(ignored, l)
		}
	}
	return ds, ignored
}

// reDirective matches the directives taken from a pull request description, and their arguments: nolint with analyzer
// names or check codes, and txmode.
var reDirective = regexp.MustCompile(`^atlas:(nolint|txmode)((?: +\w+)*)$`)

// isDirective reports whether the directive is taken from a pull request description, and Atlas reads it as such.
func isDirective(d string) bool {
	m := reDirective.FindStringSubmatch(d)
	if m == nil {
		return false
	}
	args := strings.Fields(m[2])
	// Atlas takes a single txmode of a file, none or file.
	if m[1] == "txmode" && (len(args) != 1 || args[0] != "none" && args[0] != "file") {
		return false
	}
	vs := migrate.NewLocalFile("directive.sql", []byte("-- "+d+"\n\n")).Directive(m[1])
	return len(vs) == 1 && slices.Equal(strings.Fields(vs[0]), args)
}

// New creates a new Actions based on the environment.
func New(opts ...Option) (*Actions, error) {
	cfg := &config{getenv: os.Getenv, out: os.Stdout}
	opts = append(opts, WithRuntimeAction())
	for _, o := range opts {
		o(cfg)
		if cfg.err != nil {
			return nil, cfg.err
		}
	}
	if cfg.action == nil {
		return nil, errors.New("atlasaction: no action found for the current environment")
	}
	return &Actions{
		Action:      cfg.action,
		Atlas:       cfg.atlas,
		CloudClient: cfg.cloudClient,
		CmdExecutor: cfg.CmdExecutor,
		Version:     cfg.version,
	}, nil
}

// WithGetenv specifies how to obtain environment variables.
func WithGetenv(getenv func(string) string) Option {
	return func(c *config) { c.getenv = getenv }
}

// WithOut specifies where to print to.
func WithOut(out io.Writer) Option {
	return func(c *config) { c.out = out }
}

// WithAction sets the Action to use.
func WithAction(a Action) Option {
	return func(c *config) { c.action = a }
}

// WithRuntimeAction detects the action based on the environment.
func WithRuntimeAction() Option {
	return func(c *config) {
		switch {
		case c.action != nil:
			// Do nothing. Action is already set.
		case c.getenv("GITHUB_ACTIONS") == "true":
			c.action = NewGitHub(c.getenv, c.out)
			// Forward all output from stderr to the action logger as warnings.
			c.atlas.SetStderr(logWriter(c.action.Warningf))
		case c.getenv("CIRCLECI") == "true":
			c.action = NewCircleCI(c.getenv, c.out)
		case c.getenv("GITLAB_CI") == "true":
			c.action = NewGitlab(c.getenv, c.out)
		case c.getenv("BITBUCKET_PIPELINE_UUID") != "":
			c.action = NewBitBucket(c.getenv, c.out)
		case c.getenv("TF_BUILD") == "True":
			c.action = NewAzure(c.getenv, c.out)
		case c.getenv("TEAMCITY_VERSION") != "":
			c.action = NewTeamCity(c.getenv, c.out)
		}
	}
}

// WithAtlasPath sets the path to the atlas binary.
func WithAtlasPath(bin string) Option {
	return func(c *config) {
		c.atlas, c.err = atlasexec.NewClient("", bin)
	}
}

// WithAtlas sets the AtlasExec to use.
func WithAtlas(a AtlasExec) Option {
	return func(c *config) { c.atlas = a }
}

// WithCloudClient specifies how to obtain a CloudClient given the name of the token input variable.
func WithCloudClient[T CloudClient](cc func(token, version, cliVersion string) T) Option {
	return func(c *config) {
		c.cloudClient = func(token, version string, v *atlasexec.Version) CloudClient {
			return cc(token, version, v.String())
		}
	}
}

// WithVersion specifies the version of the Actions.
func WithVersion(v string) Option {
	return func(c *config) { c.version = v }
}

// WithCmdExecutor specifies how to execute commands.
func WithCmdExecutor(exec func(ctx context.Context, name string, args ...string) *exec.Cmd) Option {
	return func(c *config) { c.CmdExecutor = exec }
}

type (
	config struct {
		getenv      func(string) string
		out         io.Writer
		action      Action
		atlas       AtlasExec
		CmdExecutor func(context.Context, string, ...string) *exec.Cmd
		cloudClient func(string, string, *atlasexec.Version) CloudClient
		version     string
		err         error // the error occurred during the configuration.
	}
	Option func(*config)
)

const (
	// Versioned workflow Commands
	CmdMigratePush       = "migrate/push"
	CmdMigrateLint       = "migrate/lint"
	CmdMigrateApply      = "migrate/apply"
	CmdMigrateDown       = "migrate/down"
	CmdMigrateTest       = "migrate/test"
	CmdMigrateAutoRebase = "migrate/autorebase"
	CmdMigrateHash       = "migrate/hash"
	CmdMigrateSet        = "migrate/set"
	CmdMigrateDiff       = "migrate/diff"
	CmdMigrateDrift      = "migrate/drift"
	// Declarative workflow Commands
	CmdSchemaPush        = "schema/push"
	CmdSchemaLint        = "schema/lint"
	CmdSchemaTest        = "schema/test"
	CmdSchemaPlan        = "schema/plan"
	CmdSchemaPlanApprove = "schema/plan/approve"
	CmdSchemaApply       = "schema/apply"
	// Script workflow Commands
	CmdScriptExec  = "script/exec"
	CmdScriptQuery = "script/query"
	CmdScriptLoop  = "script/loop"
	CmdScriptTest  = "script/test"
	CmdScriptPush  = "script/push"
	// Security Commands
	CmdSecurityScan = "security/scan"
	// Monitoring Commands
	CmdMonitorSchema = "monitor/schema"
	// Copilot Commands
	CmdCopilot = "copilot"
	// Misc Commands
	CmdCloudRepoCreate = "create-repo"
)

// Run runs the action based on the command name.
func (a *Actions) Run(ctx context.Context, act string) error {
	// Set the working directory if provided.
	if dir := a.WorkingDir(); dir != "" {
		if err := os.Chdir(dir); err != nil {
			return fmt.Errorf("failed to change working directory: %w", err)
		}
	}
	switch act {
	case CmdMigrateApply:
		return a.MigrateApply(ctx)
	case CmdMigrateDown:
		return a.MigrateDown(ctx)
	case CmdMigratePush:
		return a.MigratePush(ctx)
	case CmdMigrateLint:
		return a.MigrateLint(ctx)
	case CmdMigrateTest:
		return a.MigrateTest(ctx)
	case CmdMigrateAutoRebase:
		return a.MigrateAutoRebase(ctx)
	case CmdMigrateHash:
		return a.MigrateHash(ctx)
	case CmdMigrateSet:
		return a.MigrateSet(ctx)
	case CmdMigrateDiff:
		return a.MigrateDiff(ctx)
	case CmdMigrateDrift:
		return a.MigrateDrift(ctx)
	case CmdSchemaPush:
		return a.SchemaPush(ctx)
	case CmdSchemaLint:
		return a.SchemaLint(ctx)
	case CmdSchemaTest:
		return a.SchemaTest(ctx)
	case CmdSchemaPlan:
		return a.SchemaPlan(ctx)
	case CmdSchemaPlanApprove:
		return a.SchemaPlanApprove(ctx)
	case CmdSchemaApply:
		return a.SchemaApply(ctx)
	case CmdScriptExec:
		return a.ScriptExec(ctx)
	case CmdScriptQuery:
		return a.ScriptQuery(ctx)
	case CmdScriptLoop:
		return a.ScriptLoop(ctx)
	case CmdScriptTest:
		return a.ScriptTest(ctx)
	case CmdScriptPush:
		return a.ScriptPush(ctx)
	case CmdSecurityScan:
		return a.SecurityScan(ctx)
	case CmdMonitorSchema:
		return a.MonitorSchema(ctx)
	case CmdCopilot:
		return a.Copilot(ctx)
	case CmdCloudRepoCreate:
		return a.CloudRepoCreate(ctx)
	default:
		return fmt.Errorf("unknown action: %s", act)
	}
}

// MigrateApply runs the GitHub Action for "ariga/atlas-action/migrate/apply".
func (a *Actions) MigrateApply(ctx context.Context) error {
	params := &atlasexec.MigrateApplyParams{
		ConfigURL:       a.GetConfigURL(),
		Env:             a.GetInput("env"),
		Vars:            a.GetVarsInput("vars"),
		Context:         a.DeployRunContext(),
		DirURL:          a.GetInput("dir"),
		URL:             a.GetInput("url"),
		DryRun:          a.GetBoolInput("dry-run"),
		RevisionsSchema: a.GetInput("revisions-schema"),
		AllowDirty:      a.GetBoolInput("allow-dirty"),
		ToVersion:       a.GetInput("to-version"),
		Amount:          a.GetUin64Input("amount"),
		TxMode:          a.GetInput("tx-mode"),  // Hidden param.
		BaselineVersion: a.GetInput("baseline"), // Hidden param.
		ExecOrder:       atlasexec.MigrateExecOrder(a.GetInput("exec-order")),
	}
	runs, err := a.Atlas.MigrateApplySlice(ctx, params)
	if mErr := (&atlasexec.MigrateApplyError{}); errors.As(err, &mErr) {
		// If the error is a MigrateApplyError, we can still get the successful runs.
		runs = mErr.Result
	} else if err != nil {
		a.SetOutput("error", err.Error())
		return err
	}
	if len(runs) == 0 {
		return nil
	}
	type runOutput struct {
		Current      string   `json:"current"`
		Target       string   `json:"target"`
		AppliedCount int      `json:"applied_count"`
		PendingCount int      `json:"pending_count"`
		PendingFiles []string `json:"pending_files,omitempty"`
	}
	var runsOutput []runOutput
	for _, run := range runs {
		if r, ok := a.Action.(Reporter); ok {
			r.MigrateApply(ctx, run)
		}
		if run.Error != "" {
			a.SetOutput("error", run.Error)
			return errors.New(run.Error)
		}
		a.Infof(`"atlas migrate apply" completed successfully, applied to version %q`, run.Target)
		a.SetOutput("current", run.Current)
		a.SetOutput("target", run.Target)
		a.SetOutput("applied_count", strconv.Itoa(len(run.Applied)))
		a.SetOutput("pending_count", strconv.Itoa(len(run.Pending)))
		pendingFiles := make([]string, len(run.Pending))
		for i, p := range run.Pending {
			pendingFiles[i] = p.Name
		}
		runsOutput = append(runsOutput, runOutput{
			Current:      run.Current,
			Target:       run.Target,
			AppliedCount: len(run.Applied),
			PendingCount: len(run.Pending),
			PendingFiles: pendingFiles,
		})
	}
	if b, err := json.Marshal(runsOutput); err != nil {
		a.Warningf("failed to marshal runs output: %v", err)
	} else {
		a.SetOutput("runs", string(b))
	}
	return nil
}

const (
	StatePending  = "PENDING_USER"
	StateApproved = "APPROVED"
	StateAborted  = "ABORTED"
	StateApplied  = "APPLIED"
)

// MigrateDown runs the GitHub Action for "ariga/atlas-action/migrate/down".
func (a *Actions) MigrateDown(ctx context.Context) (err error) {
	params := &atlasexec.MigrateDownParams{
		ConfigURL:       a.GetConfigURL(),
		Env:             a.GetInput("env"),
		Vars:            a.GetVarsInput("vars"),
		Context:         a.DeployRunContext(),
		DevURL:          a.GetInput("dev-url"),
		URL:             a.GetInput("url"),
		DirURL:          a.GetInput("dir"),
		ToVersion:       a.GetInput("to-version"),
		ToTag:           a.GetInput("to-tag"),
		Amount:          a.GetUin64Input("amount"),
		RevisionsSchema: a.GetInput("revisions-schema"),
	}
	var run *atlasexec.MigrateDown
	printed := false
	if err := a.waitingForApproval(func() (bool, error) {
		run, err = a.Atlas.MigrateDown(ctx, params)
		if err != nil {
			a.SetOutput("error", err.Error())
			return false, err
		}
		if run.Error != "" {
			a.SetOutput("error", run.Error)
			return false, errors.New(run.Error)
		}
		if run.Status != StatePending {
			return true, nil
		}
		if !printed {
			printed = true
			a.Infof("plan approval pending, review here: %s", run.URL)
		}
		return false, nil
	}); err != nil {
		if !errors.Is(err, ErrApprovalTimeout) {
			return err
		}
		a.Warningf("plan has not been approved in configured waiting period, exiting")
	}
	if run.URL != "" {
		a.SetOutput("url", run.URL)
	}
	switch run.Status {
	case StatePending:
		return fmt.Errorf("plan approval pending, review here: %s", run.URL)
	case StateAborted:
		return fmt.Errorf("plan rejected, review here: %s", run.URL)
	case StateApplied, StateApproved:
		a.Infof(`"atlas migrate down" completed successfully, downgraded to version %q`, run.Target)
		a.SetOutput("current", run.Current)
		a.SetOutput("target", run.Target)
		a.SetOutput("planned_count", strconv.Itoa(len(run.Planned)))
		a.SetOutput("reverted_count", strconv.Itoa(len(run.Reverted)))
	}
	return nil
}

// MigratePush runs the GitHub Action for "ariga/atlas-action/migrate/push"
func (a *Actions) MigratePush(ctx context.Context) error {
	tc, err := a.GetTriggerContext(ctx)
	if err != nil {
		return err
	}
	rc := tc.GetRunContext()
	rc.Path = a.GetInput("dir")
	params := &atlasexec.MigratePushParams{
		ConfigURL: a.GetConfigURL(),
		Context:   rc,
		DevURL:    a.GetInput("dev-url"),
		DirURL:    a.GetInput("dir"),
		Env:       a.GetInput("env"),
		Name:      a.GetInput("dir-name"),
		Vars:      a.GetVarsInput("vars"),
	}
	if a.GetBoolInput("latest") {
		// Push the "latest" tag.
		_, err := a.Atlas.MigratePush(ctx, params)
		if err != nil {
			return fmt.Errorf("failed to push directory: %v", err)
		}
	}
	params.Tag = a.GetInput("tag")
	if params.Tag == "" {
		// If the tag is not provided, use the commit SHA.
		params.Tag = params.Context.Commit
	}
	resp, err := a.Atlas.MigratePush(ctx, params)
	if err != nil {
		return fmt.Errorf("failed to push dir tag: %w", err)
	}
	a.Infof(`"atlas migrate push" completed successfully, pushed directory %q to Atlas Cloud`, params.Name)
	a.SetOutput("url", resp)
	return nil
}

// MigrateLint runs the GitHub Action for "ariga/atlas-action/migrate/lint"
func (a *Actions) MigrateLint(ctx context.Context) error {
	dirName := a.GetInput("dir-name")
	if dirName == "" {
		return errors.New("atlasaction: missing required parameter dir-name")
	}
	tc, err := a.GetTriggerContext(ctx)
	if err != nil {
		return err
	}
	var (
		resp      bytes.Buffer
		isLintErr bool
	)
	rc := tc.GetRunContext()
	rc.Path = a.GetInput("dir")
	switch err := a.Atlas.MigrateLintError(ctx, &atlasexec.MigrateLintParams{
		Base:      a.GetAtlasURLInput("dir-name", "tag"),
		ConfigURL: a.GetConfigURL(),
		Context:   rc,
		DevURL:    a.GetInput("dev-url"),
		DirURL:    a.GetInput("dir"),
		Env:       a.GetInput("env"),
		GitBase:   a.GetInput("git-base"),
		GitDir:    a.GetInput("git-dir"),
		Vars:      a.GetVarsInput("vars"),
		Web:       true,
		Writer:    &resp,
	}); {
	case errors.Is(err, atlasexec.ErrLint):
		isLintErr = true
	case err != nil:
		return err // Non-lint error.
	}
	var payload atlasexec.SummaryReport
	if err := json.NewDecoder(&resp).Decode(&payload); err != nil {
		return fmt.Errorf("decoding payload: %w", err)
	}
	if payload.ReportError != "" {
		a.Warningf("`atlas migrate lint` report was not uploaded to Atlas Cloud: %s", payload.ReportError)
	}
	if payload.URL != "" {
		a.SetOutput("report-url", payload.URL)
	}
	if r, ok := a.Action.(Reporter); ok {
		r.MigrateLint(ctx, &payload)
	}
	if tc.PullRequest != nil {
		// In case of a pull request, we need to add comments and suggestion to the PR.
		c, err := tc.SCMClient()
		if err != nil {
			return err
		}
		if err = c.CommentLint(ctx, tc, &payload); err != nil {
			a.Errorf("failed to comment on the pull request: %v", err)
		}
	}
	if isLintErr {
		if payload.URL != "" {
			return fmt.Errorf("`atlas migrate lint` completed with errors, see report: %s", payload.URL)
		}
		return errors.New("`atlas migrate lint` completed with errors")
	}
	a.Infof("`atlas migrate lint` completed successfully, no issues found")
	return nil
}

// MigrateTest runs the GitHub Action for "ariga/atlas-action/migrate/test"
func (a *Actions) MigrateTest(ctx context.Context) error {
	result, err := a.Atlas.MigrateTest(ctx, &atlasexec.MigrateTestParams{
		ConfigURL:       a.GetConfigURL(),
		DirURL:          a.GetInput("dir"),
		DevURL:          a.GetInput("dev-url"),
		Run:             a.GetInput("run"),
		Env:             a.GetInput("env"),
		Vars:            a.GetVarsInput("vars"),
		RevisionsSchema: a.GetInput("revisions-schema"),
		Paths:           a.GetArrayInput("paths"),
	})
	if err != nil {
		return fmt.Errorf("`atlas migrate test` completed with errors:\n%s", err)
	}
	a.Infof("`atlas migrate test` completed successfully, no issues found")
	a.Infof("%s", result)
	return nil
}

// MigrateAutoRebase runs the Action for "ariga/atlas-action/migrate/autorebase"
func (a *Actions) MigrateAutoRebase(ctx context.Context) error {
	tc, err := a.GetTriggerContext(ctx)
	if err != nil {
		return err
	}
	if a.GetBoolInput("stack") {
		return a.migrateAutoRebaseStacks(ctx, tc)
	}
	return a.migrateAutoRebaseBranch(ctx, tc, "")
}

// migrateAutoRebaseBranch rebases the migration files of the branch onto the base branch. If head is set, the
// branch is pushed only if the remote branch still points to it.
func (a *Actions) migrateAutoRebaseBranch(ctx context.Context, tc *TriggerContext, head string) error {
	var (
		remote     = a.GetInputDefault("remote", "origin")
		currBranch = tc.Branch
	)
	// Base is either a SHA (base-sha input) or a branch (base-branch input).
	var baseRef, baseLabel string
	if baseSHA := strings.TrimSpace(a.GetInput("base-sha")); baseSHA != "" {
		if !isGitSHA(baseSHA) {
			return fmt.Errorf("base-sha %q is not a valid git SHA (7–40 hex characters)", baseSHA)
		}
		baseRef = baseSHA
		baseLabel = baseSHA
	} else {
		baseBranch := a.GetInputDefault("base-branch", tc.DefaultBranch)
		baseRef = fmt.Sprintf("%s/%s", remote, baseBranch)
		baseLabel = baseBranch
	}
	if v, err := a.exec(ctx, "git", "--version"); err != nil {
		return fmt.Errorf("failed to get git version: %w", err)
	} else {
		a.Infof("auto-rebase with %s", v)
	}
	// Fetch the base (branch or SHA). Fetching by SHA is supported by git when the server
	// allows it (e.g. uploadpack.allowReachableSHA1InWant); many hosts (GitHub, GitLab, etc.) support it.
	if _, err := a.exec(ctx, "git", "fetch", remote, baseLabel); err != nil {
		return fmt.Errorf("failed to fetch the base ref %s: %w", baseLabel, err)
	}
	// Since running in detached HEAD, we need to switch to the branch.
	if _, err := a.exec(ctx, "git", "checkout", currBranch); err != nil {
		return fmt.Errorf("failed to checkout to the branch: %w", err)
	}
	dirURL := a.GetInputDefault("dir", "file://migrations")
	u, err := url.Parse(dirURL)
	if err != nil {
		return fmt.Errorf("failed to parse dir URL: %w", err)
	}
	dirPath := filepath.Join(u.Host, u.Path)
	sumPath := filepath.Join(a.WorkingDir(), dirPath, migrate.HashFileName)
	baseHash, err := a.hashFileFrom(ctx, baseRef, sumPath)
	if err != nil {
		return fmt.Errorf("failed to get the atlas.sum file from the base: %w", err)
	}
	currRef := fmt.Sprintf("%s/%s", remote, currBranch)
	currHash, err := a.hashFileFrom(ctx, currRef, sumPath)
	if err != nil {
		return fmt.Errorf("failed to get the atlas.sum file from the current branch: %w", err)
	}
	files := newFiles(baseHash, currHash)
	if len(files) == 0 {
		a.Infof("No new migration files to rebase")
		a.SetOutput("rebased", "false")
		return nil
	}
	if !a.GetBoolInput("force-rebase") {
		// Try to merge the base into the current branch.
		if _, err := a.exec(ctx, "git", "merge", "--no-ff", baseRef); err == nil {
			a.Infof("No conflict found when merging %s into %s", baseLabel, currBranch)
			a.SetOutput("rebased", "false")
			return nil
		}
		// If merge failed due to conflict, check that the conflict is only in atlas.sum file.
		switch out, err := a.exec(ctx, "git", "diff", "--name-only", "--diff-filter=U"); {
		case err != nil:
			return fmt.Errorf("failed to get conflicting files: %w", err)
		case len(out) == 0:
			return errors.New("conflict found but no conflicting files found")
		case strings.TrimSpace(string(out)) != sumPath:
			a.Infof("Conflict files are:\n%s", out)
			return fmt.Errorf("conflict found in files other than %s", sumPath)
		}
	}
	// Re-hash the migrations and rebase the migrations.
	if err = a.Atlas.MigrateHash(ctx, &atlasexec.MigrateHashParams{
		DirURL: dirURL,
	}); err != nil {
		return fmt.Errorf("failed to run `atlas migrate hash`: %w", err)
	}
	if err = a.Atlas.MigrateRebase(ctx, &atlasexec.MigrateRebaseParams{
		DirURL: dirURL,
		Files:  files,
	}); err != nil {
		return fmt.Errorf("failed to rebase migrations: %w", err)
	}
	if _, err = a.exec(ctx, "git", "add", dirPath); err != nil {
		return fmt.Errorf("failed to stage changes: %w", err)
	}
	if _, err = a.exec(ctx, "git", "commit", "--message",
		fmt.Sprintf("%s: rebase migration files", dirPath)); err != nil {
		return fmt.Errorf("failed to commit changes: %w", err)
	}
	push := []string{"push", remote, currBranch}
	if head != "" {
		push = []string{"push", fmt.Sprintf("--force-with-lease=refs/heads/%s:%s", currBranch, head), remote, currBranch}
	}
	if _, err = a.exec(ctx, "git", push...); err != nil {
		return fmt.Errorf("failed to push changes: %w", err)
	}
	a.Infof("Migrations rebased successfully")
	a.SetOutput("rebased", "true")
	// Get the latest migration version from the directory
	if latest, err := a.Atlas.MigrateLs(ctx, &atlasexec.MigrateLsParams{
		DirURL: dirURL,
		Short:  true,
		Latest: true,
	}); err != nil {
		a.Warningf("failed to get latest migration version: %v", err)
	} else {
		a.SetOutput("latest_version", strings.TrimSpace(latest))
	}
	return nil
}

func (a *Actions) MigrateHash(ctx context.Context) error {
	tc, err := a.GetTriggerContext(ctx)
	if err != nil {
		return err
	}
	var (
		remote     = a.GetInputDefault("remote", "origin")
		baseBranch = a.GetInputDefault("base-branch", tc.DefaultBranch)
		currBranch = tc.Branch
	)
	if v, err := a.exec(ctx, "git", "--version"); err != nil {
		return fmt.Errorf("failed to get git version: %w", err)
	} else {
		a.Infof("migrate hash with %s", v)
	}
	if _, err := a.exec(ctx, "git", "fetch", remote, baseBranch); err != nil {
		return fmt.Errorf("failed to fetch the branch %s: %w", baseBranch, err)
	}
	// Since running in detached HEAD, we need to switch to the branch.
	if _, err := a.exec(ctx, "git", "checkout", currBranch); err != nil {
		return fmt.Errorf("failed to checkout to the branch: %w", err)
	}
	if err := a.Atlas.MigrateHash(ctx, &atlasexec.MigrateHashParams{
		ConfigURL: a.GetConfigURL(),
		DirURL:    a.GetInput("dir"),
		Env:       a.GetInput("env"),
	}); err != nil {
		return fmt.Errorf("failed to run `atlas migrate hash`: %w", err)
	}
	// If there is no diff, we can exit early.
	if _, err := a.exec(ctx, "git", "diff", "--exit-code"); err == nil {
		a.Infof("No changes to be made, `atlas migrate hash` completed successfully")
		return nil
	}
	if _, err = a.exec(ctx, "git", "add", "."); err != nil {
		return fmt.Errorf("failed to stage changes: %w", err)
	}
	if _, err = a.exec(ctx, "git", "commit", "--message", "run `atlas migrate hash`"); err != nil {
		return fmt.Errorf("failed to commit changes: %w", err)
	}
	if _, err = a.exec(ctx, "git", "push", remote, currBranch); err != nil {
		return fmt.Errorf("failed to push changes: %w", err)
	}
	a.Infof(`"atlas migrate hash" completed successfully`)
	return nil
}

// MigrateSet runs the GitHub Action for "ariga/atlas-action/migrate/set".
func (a *Actions) MigrateSet(ctx context.Context) error {
	params := &atlasexec.MigrateSetParams{
		ConfigURL:       a.GetConfigURL(),
		Env:             a.GetInput("env"),
		Vars:            a.GetVarsInput("vars"),
		URL:             a.GetInput("url"),
		DirURL:          a.GetInput("dir"),
		RevisionsSchema: a.GetInput("revisions-schema"),
		Version:         a.GetInput("version"),
	}
	if err := a.Atlas.MigrateSet(ctx, params); err != nil {
		a.SetOutput("error", err.Error())
		return err
	}
	a.Infof(`"atlas migrate set" completed successfully, set version to %q`, params.Version)
	return nil
}

// MigrateDiff runs the GitHub Action for "ariga/atlas-action/migrate/diff"
func (a *Actions) MigrateDiff(ctx context.Context) error {
	tc, err := a.GetTriggerContext(ctx)
	if err != nil {
		return err
	}
	var (
		remote     = a.GetInputDefault("remote", "origin")
		currBranch = tc.Branch
	)
	params := &atlasexec.MigrateDiffParams{
		ConfigURL: a.GetConfigURL(),
		DevURL:    a.GetInput("dev-url"),
		DirURL:    a.GetInput("dir"),
		Env:       a.GetInput("env"),
		ToURL:     a.GetInput("to"),
		Vars:      a.GetVarsInput("vars"),
	}
	diff, err := a.Atlas.MigrateDiff(ctx, params)
	if err != nil {
		return fmt.Errorf("failed to run `atlas migrate diff`: %w", err)
	}
	if len(diff.Files) == 0 {
		a.Infof("The migration directory is synced with the desired state, no changes to be made")
		return nil
	}
	if v, err := a.exec(ctx, "git", "--version"); err != nil {
		return fmt.Errorf("failed to get git version: %w", err)
	} else {
		a.Infof("migrate diff with %s", v)
	}
	if _, err := a.exec(ctx, "git", "fetch", remote, currBranch); err != nil {
		return fmt.Errorf("failed to fetch the branch %s: %w", currBranch, err)
	}
	// Since running in detached HEAD, we need to switch to the branch.
	if _, err := a.exec(ctx, "git", "checkout", currBranch); err != nil {
		return fmt.Errorf("failed to checkout to the branch: %w", err)
	}
	// If there is a diff, add the files to the migration directory, run `migrate hash` commit and push the changes.
	u, err := url.Parse(diff.Dir)
	if err != nil {
		return fmt.Errorf("failed to parse dir URL: %w", err)
	}
	dirPath := filepath.Join(u.Host, u.Path)
	for _, f := range diff.Files {
		if err := os.WriteFile(filepath.Join(dirPath, f.Name), []byte(f.Content), 0644); err != nil {
			return fmt.Errorf("failed to write file %s: %w", f.Name, err)
		}
	}
	if err = a.Atlas.MigrateHash(ctx, &atlasexec.MigrateHashParams{
		DirURL: diff.Dir,
	}); err != nil {
		return fmt.Errorf("failed to run `atlas migrate hash`: %w", err)
	}
	// Add the new migration files to the git index and commit the changes.
	if _, err = a.exec(ctx, "git", "add", dirPath); err != nil {
		return fmt.Errorf("failed to stage changes: %w", err)
	}
	if _, err = a.exec(ctx, "git", "commit", "--message",
		fmt.Sprintf("%s: add new migration file", dirPath)); err != nil {
		return fmt.Errorf("failed to commit changes: %w", err)
	}
	if _, err = a.exec(ctx, "git", "push", remote, currBranch); err != nil {
		return fmt.Errorf("failed to push changes: %w", err)
	}
	a.Infof("Run migrate/diff completed successfully")
	return nil
}

// MigrateDrift runs the Action for "ariga/atlas-action/migrate/drift".
func (a *Actions) MigrateDrift(ctx context.Context) error {
	reports, err := a.Atlas.MigrateDriftSlice(ctx, &atlasexec.MigrateDriftParams{
		ConfigURL:       a.GetConfigURL(),
		Env:             a.GetInput("env"),
		Vars:            a.GetVarsInput("vars"),
		URL:             a.GetInput("url"),
		DirURL:          a.GetInput("dir"),
		DevURL:          a.GetInput("dev-url"),
		RevisionsSchema: a.GetInput("revisions-schema"),
		Exclude:         a.GetArrayInput("exclude"),
	})
	// A check that could not be completed fails the run, but the CLI checks the
	// other targets: their reports come with the error.
	if derr, ok := errors.AsType[*atlasexec.MigrateDriftError](err); ok {
		reports = derr.Result
		if derr.Stderr != "" {
			a.Errorf("%s", derr.Stderr) // Output of the CLI that no report holds.
		}
	} else if err != nil {
		return fmt.Errorf("`atlas migrate drift` completed with errors:\n%s", err)
	}
	report, jsonErr := json.Marshal(reports)
	if jsonErr != nil {
		return fmt.Errorf("failed to marshal the drift report: %w", jsonErr)
	}
	a.SetOutput("report", string(report))
	var drifted, failed []string // URLs of the drifted databases and of those that could not be checked.
	for _, r := range reports {
		switch {
		case r.Error != "":
			failed = append(failed, r.URL)
			a.Errorf("%s could not be checked: %s", r.URL, r.Error)
		case r.Drifted:
			drifted = append(drifted, r.URL)
			a.Warningf("%s", driftHeader(r))
			for _, l := range driftLines(r) {
				a.Infof("%s", l)
			}
		default:
			a.Infof("%s matches the expected state at version %s", r.URL, r.Version)
		}
	}
	a.SetOutput("drifted", strconv.FormatBool(len(drifted) > 0))
	if r, ok := a.Action.(MigrateDriftReporter); ok {
		r.MigrateDrift(ctx, reports)
	}
	// The last line names every database to look at. One that could not be
	// checked leaves its state unknown.
	var problems []string
	if len(drifted) > 0 {
		problems = append(problems, fmt.Sprintf("detected drift in %d database(s): %s", len(drifted), strings.Join(drifted, ", ")))
	}
	if len(failed) > 0 {
		problems = append(problems, fmt.Sprintf("could not check %d database(s): %s", len(failed), strings.Join(failed, ", ")))
	}
	if len(problems) > 0 {
		return fmt.Errorf("`atlas migrate drift` %s", strings.Join(problems, "; "))
	}
	a.Infof("`atlas migrate drift` completed successfully, no drift detected")
	return nil
}

// hashFileFrom returns the hash file from the given ref (a branch ref like "origin/main" or a git SHA).
func (a *Actions) hashFileFrom(ctx context.Context, ref, path string) (migrate.HashFile, error) {
	data, err := a.exec(ctx, "git", "show", fmt.Sprintf("%s:%s", ref, path))
	if err != nil {
		return nil, err
	}
	var hf migrate.HashFile
	if err := hf.UnmarshalText(data); err != nil {
		return nil, fmt.Errorf("failed to unmarshal atlas.sum: %w", err)
	}
	return hf, nil
}

// isGitSHA reports whether s is a valid git SHA (7–40 hex characters).
func isGitSHA(s string) bool {
	s = strings.TrimSpace(s)
	if len(s) < 7 || len(s) > 40 {
		return false
	}
	for _, c := range s {
		if (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F') {
			continue
		}
		return false
	}
	return true
}

// exec runs the command and returns the output.
func (a *Actions) exec(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := a.CmdExecutor(ctx, name, args...)
	out, err := cmd.Output()
	switch err := err.(type) {
	case nil:
		return out, nil
	case *exec.ExitError:
		if err.Stderr != nil {
			a.Infof("Running %q got following error: %s", cmd.String(), string(err.Stderr))
		}
		return nil, fmt.Errorf("failed to run %s: %w", name, err)
	default:
		return nil, fmt.Errorf("failed to run %s: %w", name, err)
	}
}

// SchemaPush runs the GitHub Action for "ariga/atlas-action/schema/push"
func (a *Actions) SchemaPush(ctx context.Context) error {
	tc, err := a.GetTriggerContext(ctx)
	if err != nil {
		return err
	}
	params := &atlasexec.SchemaPushParams{
		ConfigURL:   a.GetConfigURL(),
		Context:     tc.GetRunContext(),
		Description: a.GetInput("description"),
		DevURL:      a.GetInput("dev-url"),
		Env:         a.GetInput("env"),
		Name:        a.GetInput("schema-name"),
		Schema:      a.GetArrayInput("schema"),
		URL:         a.GetArrayInput("url"),
		Vars:        a.GetVarsInput("vars"),
		Version:     a.GetInput("version"),
	}
	if a.GetBoolInput("latest") {
		// Push the "latest" tag.
		params.Tag = "latest"
		if _, err := a.Atlas.SchemaPush(ctx, params); err != nil {
			return fmt.Errorf("failed to push schema for latest tag: %v", err)
		}
	}
	params.Tag = a.GetInput("tag")
	if params.Tag == "" {
		// If the tag is not provided, use the commit SHA.
		params.Tag = params.Context.Commit
	}
	resp, err := a.Atlas.SchemaPush(ctx, params)
	if err != nil {
		return fmt.Errorf("failed to push schema tag: %w", err)
	}
	a.Infof(`"atlas schema push" completed successfully to: %s`, resp.Link)
	a.SetOutput("link", resp.Link)
	a.SetOutput("slug", resp.Slug)
	a.SetOutput("url", resp.URL)
	return nil
}

// SchemaLint runs the GitHub Action for "ariga/atlas-action/schema/lint"
func (a *Actions) SchemaLint(ctx context.Context) error {
	tc, err := a.GetTriggerContext(ctx)
	switch {
	case err != nil:
		return fmt.Errorf("unable to get the trigger context: %w", err)
	}
	params := &atlasexec.SchemaLintParams{
		ConfigURL: a.GetConfigURL(),
		DevURL:    a.GetInput("dev-url"),
		Env:       a.GetInput("env"),
		Schema:    a.GetArrayInput("schema"),
		URL:       a.GetArrayInput("url"),
		Vars:      a.GetVarsInput("vars"),
	}
	report, err := a.Atlas.SchemaLint(ctx, params)
	if err != nil {
		a.SetOutput("error", err.Error())
		return fmt.Errorf("`atlas schema lint` completed failed with errors:\n%s", err)
	}
	redactedURLs := make([]string, 0, len(params.URL))
	for _, u := range params.URL {
		redacted, err := redactedURL(u)
		if err != nil {
			a.Errorf("failed to redact URL: %v", err)
		} else {
			redactedURLs = append(redactedURLs, redacted)
		}
	}
	rp := &SchemaLintReport{
		URL:              redactedURLs,
		SchemaLintReport: report,
	}
	if len(report.Steps) == 0 {
		if tc.PullRequest != nil {
			c, err := tc.SCMClient()
			if err != nil {
				a.Errorf("failed to get SCM client: %v", err)
			} else if err = c.CommentSchemaLint(ctx, tc, rp); err != nil {
				a.Errorf("failed to comment on the pull request: %v", err)
			}
		}
		a.Infof("`atlas schema lint` completed successfully, no issues found")
		return nil
	}
	if r, ok := a.Action.(Reporter); ok {
		r.SchemaLint(ctx, rp)
	}
	if tc.PullRequest != nil {
		c, err := tc.SCMClient()
		if err != nil {
			a.Errorf("failed to get SCM client: %v", err)
		} else if err = c.CommentSchemaLint(ctx, tc, rp); err != nil {
			a.Errorf("failed to comment on the pull request: %v", err)
		}
	}
	errorCount, warningCount := 0, 0
	for _, step := range report.Steps {
		if step.Error {
			errorCount++
		} else {
			warningCount++
		}
	}
	if errorCount > 0 {
		return fmt.Errorf("`atlas schema lint` completed successfully with %d errors and %d warnings, check the annotations for details", errorCount, warningCount)
	}
	a.Infof("`atlas schema lint` completed successfully with %d warnings, check the annotations for details", warningCount)
	return nil
}

// SchemaTest runs the GitHub Action for "ariga/atlas-action/schema/test"
func (a *Actions) SchemaTest(ctx context.Context) error {
	result, err := a.Atlas.SchemaTest(ctx, &atlasexec.SchemaTestParams{
		ConfigURL: a.GetConfigURL(),
		DevURL:    a.GetInput("dev-url"),
		Env:       a.GetInput("env"),
		Paths:     a.GetArrayInput("paths"),
		Run:       a.GetInput("run"),
		URL:       a.GetInput("url"),
		Vars:      a.GetVarsInput("vars"),
	})
	if err != nil {
		return fmt.Errorf("`atlas schema test` completed with errors:\n%s", err)
	}
	a.Infof("`atlas schema test` completed successfully, no issues found")
	a.Infof("%s", result)
	return nil
}

// SchemaPlan runs the GitHub Action for "ariga/atlas-action/schema/plan"
func (a *Actions) SchemaPlan(ctx context.Context) error {
	// Check the inputs before creating the plan, as they are only read when reporting it.
	for _, in := range []struct{ name, v1, v2 string }{
		{"change-summary", summaryCollapsed, summaryHidden},
		{"migration-script", migrationExpanded, migrationCollapsed},
	} {
		if v := a.GetInput(in.name); v != "" && v != in.v1 && v != in.v2 {
			return fmt.Errorf("the input %q got invalid value %q, expected %q or %q", in.name, v, in.v1, in.v2)
		}
	}
	tc, err := a.GetTriggerContext(ctx)
	if err != nil {
		return fmt.Errorf("unable to get the trigger context: %w", err)
	}
	// Create the SCM client once, if needed: some CI setups have none, and a run without changes needs none.
	scmClient := sync.OnceValues(tc.SCMClient)
	// The directives Atlas takes, each once.
	directives, err := planDirectives("", a.pullRequestDirectives(ctx, tc, scmClient))
	if err != nil {
		return err
	}
	var (
		plan       *atlasexec.SchemaPlan
		name       = a.GetInput("name")
		nameFormat string
	)
	if name == "" {
		const hashTmpl = `{{ printf "%.8s" (base64url .FromHash) }}`
		if tc.PullRequest != nil {
			nameFormat = fmt.Sprintf("pr-%d-%s", tc.PullRequest.Number, hashTmpl)
		} else {
			nameFormat = fmt.Sprintf("ref-%.8s-%s", tc.Commit, hashTmpl)
		}
	}
	params := &atlasexec.SchemaPlanListParams{
		ConfigURL: a.GetConfigURL(),
		Context:   tc.GetRunContext(),
		DevURL:    a.GetInput("dev-url"),
		Env:       a.GetInput("env"),
		Exclude:   a.GetArrayInput("exclude"),
		From:      a.GetArrayInput("from"),
		Include:   a.GetArrayInput("include"),
		Pending:   true,
		Repo:      a.GetAtlasURLInput("schema-name"),
		Schema:    a.GetArrayInput("schema"),
		To:        a.GetArrayInput("to"),
		Vars:      a.GetVarsInput("vars"),
	}
	switch planFiles, err := a.Atlas.SchemaPlanList(ctx, params); {
	case err != nil:
		return fmt.Errorf("failed to list schema plans: %w", err)
	case len(planFiles) == 1:
		f := planFiles[0]
		// Atlas adds the directives to a plan when it creates it. The plan may have been created before they were
		// added to the description, as users do once the check fails, or by another pull request with the same change.
		// Only the plan this pull request creates, by the name input or by the pull request name format, is edited.
		// The plan of another pull request may still be in use by it, so it is linted as it is.
		m := rePRPlan.FindStringSubmatch(f.Name)
		switch add, err := planDirectives(f.Migration, directives); {
		case err == nil && len(add) == 0:
		case f.Name != name && (name != "" || m == nil || m[1] != strconv.Itoa(tc.PullRequest.Number)):
			a.Warningf("The schema plan %q for this change was not created by this pull request, so the directives %q of its description are not added to it: to apply them, delete the plan (atlas schema plan rm --url %s), or add them to it, and run the action again", f.Name, directives, f.URL)
		case err != nil:
			return fmt.Errorf("failed to add directives to the schema plan %q: %w", f.Name, err)
		default:
			a.Infof("Adding the directives %q of the pull request description to the schema plan %q", add, f.Name)
			if err := a.addSchemaPlanDirectives(ctx, params, f, directives); err != nil {
				return fmt.Errorf("failed to add directives to the schema plan %q: %w", f.Name, err)
			}
		}
		a.Infof("Schema plan already exists, linting the plan %q", f.Name)
		plan, err = a.Atlas.SchemaPlanLint(ctx, &atlasexec.SchemaPlanLintParams{
			ConfigURL: params.ConfigURL,
			Env:       params.Env,
			Vars:      params.Vars,
			Context:   params.Context,
			DevURL:    params.DevURL,
			Schema:    params.Schema,
			Include:   params.Include,
			Exclude:   params.Exclude,
			From:      params.From,
			To:        params.To,
			Repo:      params.Repo,
			File:      f.URL,
		})
		if err != nil {
			return fmt.Errorf("failed to get the schema plan: %w", err)
		}
	case len(planFiles) == 0:
		if name != "" {
			a.Infof("Schema plan does not exist, creating a new one with name %q", name)
		} else {
			a.Infof("Schema plan does not exist, creating a new one with name format %q", nameFormat)
		}
		switch plan, err = a.Atlas.SchemaPlan(ctx, &atlasexec.SchemaPlanParams{
			ConfigURL:  params.ConfigURL,
			Env:        params.Env,
			Vars:       params.Vars,
			Context:    params.Context,
			DevURL:     params.DevURL,
			Schema:     params.Schema,
			Include:    params.Include,
			Exclude:    params.Exclude,
			From:       params.From,
			To:         params.To,
			Repo:       params.Repo,
			Name:       name,
			NameFormat: nameFormat,
			Pending:    true,
			Directives: directives,
		}); {
		// The schema plan is already in sync.
		case err != nil && strings.Contains(err.Error(), "The current state is synced with the desired state, no changes to be made"):
			// Nothing to do.
			a.Infof("The current state is synced with the desired state, no changes to be made")
			return nil
		case err != nil:
			return fmt.Errorf("failed to save schema plan: %w", err)
		}
	default:
		for _, f := range planFiles {
			a.Infof("Found schema plan: %s", f.URL)
		}
		return fmt.Errorf("found multiple schema plans, please approve or delete the existing plans")
	}
	// Set the output values from the schema plan.
	a.SetOutput("link", plan.File.Link)
	a.SetOutput("plan", plan.File.URL)
	a.SetOutput("status", plan.File.Status)
	if r, ok := a.Action.(Reporter); ok {
		r.SchemaPlan(ctx, plan)
	}
	// Some CI setups have no SCM client to comment with.
	if tc.SCMClient != nil {
		c, err := scmClient()
		if err != nil {
			return err
		}
		if tc.PullRequest != nil {
			if err = c.CommentPlan(ctx, tc, plan); err != nil {
				// Don't fail the action if the comment fails.
				// It may be due to the missing permissions.
				a.Errorf("failed to comment on the pull request: %v", err)
			}
		}
	}
	if plan.Lint != nil {
		if errs := plan.Lint.Errors(); len(errs) > 0 {
			return fmt.Errorf("`atlas schema plan` completed with lint errors:\n%v", errors.Join(errs...))
		}
	}
	return nil
}

// pullRequestDirectives returns the Atlas directives in the description of the pull request of the run, if any.
func (a *Actions) pullRequestDirectives(ctx context.Context, tc *TriggerContext, scmClient func() (SCMClient, error)) []string {
	if tc.PullRequest == nil {
		return nil
	}
	// For a GitHub repository, read the description from the API. On GitHub Actions, the description comes from the
	// event that started the run, and a re-run replays that event: the API has the directives added since, as users add
	// them and re-run once the check fails. Other CI platforms do not provide the description.
	pr := tc.PullRequest
	if tc.SCMType == atlasexec.SCMTypeGithub && tc.SCMClient != nil {
		c, err := scmClient()
		if err == nil {
			var p *PullRequest
			if p, err = c.PullRequest(ctx, tc.PullRequest.Number); err == nil {
				pr = p
			}
		}
		if err != nil {
			a.Warningf("Failed to read the pull request description, using the one the CI provided: %v", err)
		}
	}
	ds, ignored := pr.AtlasDirectives()
	if len(ignored) > 0 {
		// The lines are quoted, so they cannot start a command of the CI log.
		a.Warningf("Ignoring the lines %q of the pull request description: the directives it takes are /atlas:nolint, with analyzer names or check codes, and /atlas:txmode none or file", ignored)
	}
	return ds
}

// planDirectives returns the directives to add to the migration, in their order, for it to have the ones of the pull
// request description as Atlas reads them, or an error if Atlas cannot take them with the ones it has. Atlas takes one
// txmode, and all nolint directives together: a nolint without arguments skips all checks, and a nolint with
// arguments skips the analyzers and checks it names. So a nolint is added only with the arguments the migration does
// not have, and not at all if the migration skips all checks.
func planDirectives(migration string, ds []string) (add []string, err error) {
	var (
		f       = migrate.NewLocalFile("plan.sql", []byte(migration))
		txmodes = f.Directive("txmode")
		nolints = f.Directive("nolint")
		all     = slices.Contains(nolints, "") || slices.Contains(ds, "atlas:nolint")
		skipped = make(map[string]bool)
		txmode  string // The txmode of the description.
	)
	for _, d := range nolints {
		for a := range strings.FieldsSeq(d) {
			skipped[a] = true
		}
	}
	for _, d := range ds {
		if !isDirective(d) {
			continue
		}
		m := reDirective.FindStringSubmatch(d)
		args := strings.Fields(m[2])
		switch {
		case m[1] == "txmode" && len(txmodes) > 0 && txmodes[0] != args[0]:
			return nil, fmt.Errorf("the plan has the directive %q, other than %q of the pull request description: change it in the plan, or delete the plan, and run the action again", "atlas:txmode "+txmodes[0], d)
		case m[1] == "txmode" && txmode != "" && txmode != args[0]:
			return nil, fmt.Errorf("the pull request description has the directives %q and %q, and Atlas takes one txmode", "atlas:txmode "+txmode, d)
		case m[1] == "txmode" && len(txmodes) == 0 && txmode == "":
			txmode = args[0]
			add = append(add, "atlas:txmode "+txmode)
		case m[1] == "nolint" && len(args) == 0 && !slices.Contains(nolints, "") && !slices.Contains(add, "atlas:nolint"):
			add = append(add, "atlas:nolint")
		case m[1] == "nolint" && !all:
			args = slices.DeleteFunc(args, func(a string) bool {
				s := skipped[a]
				skipped[a] = true
				return s
			})
			if len(args) > 0 {
				add = append(add, "atlas:nolint "+strings.Join(args, " "))
			}
		}
	}
	return add, nil
}

// addSchemaPlanDirectives adds the directives to the migration of the schema plan in the registry. As Atlas documents
// editing a plan, it pulls the plan file, edits its migration and pushes it back, keeping the other edits of the plan.
func (a *Actions) addSchemaPlanDirectives(ctx context.Context, p *atlasexec.SchemaPlanListParams, f atlasexec.SchemaPlanFile, ds []string) error {
	pf, err := a.Atlas.SchemaPlanPull(ctx, &atlasexec.SchemaPlanPullParams{
		ConfigURL: p.ConfigURL,
		Env:       p.Env,
		Vars:      p.Vars,
		URL:       f.URL,
	})
	if err != nil {
		return err
	}
	b, err := addPlanDirectives([]byte(pf), f.Migration, ds)
	if err != nil || b == nil {
		return err
	}
	dir, err := os.MkdirTemp("", "atlas-plan-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	name := filepath.Join(dir, "plan.hcl")
	if err := os.WriteFile(name, b, 0o600); err != nil {
		return err
	}
	// The file keeps the name of the plan, so the push replaces the plan in the registry.
	_, err = a.Atlas.SchemaPlanPush(ctx, &atlasexec.SchemaPlanPushParams{
		ConfigURL: p.ConfigURL,
		Env:       p.Env,
		Vars:      p.Vars,
		Context:   p.Context,
		DevURL:    p.DevURL,
		Schema:    p.Schema,
		Include:   p.Include,
		Exclude:   p.Exclude,
		From:      p.From,
		To:        p.To,
		Repo:      p.Repo,
		File:      "file://" + filepath.ToSlash(name),
		Pending:   true, // Without it, the push approves the plan.
	})
	return err
}

// addPlanDirectives returns the pulled schema plan file with the directives its migration does not have added to the
// top of the migration, or nil if it has them all. The listed migration is the one of the plan in the registry.
func addPlanDirectives(pf []byte, listed string, ds []string) ([]byte, error) {
	// The decoder reads the migration, and the writer edits it in the file, keeping the rest of the file as is.
	var spec struct {
		Plan struct {
			Name      string   `hcl:"name,label"`
			Migration string   `hcl:"migration"`
			Rest      hcl.Body `hcl:",remain"`
		} `hcl:"plan,block"`
	}
	if err := hclsimple.Decode("plan.hcl", pf, nil, &spec); err != nil {
		return nil, err
	}
	wf, diags := hclwrite.ParseConfig(pf, "", hcl.InitialPos)
	if diags.HasErrors() {
		return nil, diags
	}
	// The plan may have changed since it was listed, for example by another run that added the directives.
	ds, err := planDirectives(spec.Plan.Migration, ds)
	if err != nil || len(ds) == 0 {
		return nil, err
	}
	// The pushed migration is the one in the registry with the directives on top, if the pull has it. Atlas pulls it
	// in a heredoc, which ends with a newline, and Unicode text in NFC form: such a migration does not pull as it is.
	if spec.Plan.Migration != listed && spec.Plan.Migration != listed+"\n" {
		return nil, errors.New("the migration of the plan changed since it was listed, or does not pull as it is, for example, with Unicode text that is not in NFC form: run the action again, and if it fails again, delete the plan, which drops the edits made to it, and run the action again")
	}
	m := migrate.NewLocalFile("plan.sql", []byte(listed))
	// Each directive is added on top of the file.
	for _, d := range slices.Backward(ds) {
		m.AddDirective(strings.TrimPrefix(d, "atlas:")) // The name of the directive, followed by its arguments.
	}
	wf.Body().Blocks()[0].Body().SetAttributeValue("migration", cty.StringVal(string(m.Bytes())))
	return wf.Bytes(), nil
}

// SchemaPlanApprove runs the GitHub Action for "ariga/atlas-action/schema/plan/approve"
func (a *Actions) SchemaPlanApprove(ctx context.Context) error {
	tc, err := a.GetTriggerContext(ctx)
	switch {
	case err != nil:
		return fmt.Errorf("unable to get the trigger context: %w", err)
	case tc.PullRequest != nil:
		return fmt.Errorf("the action should be run in a branch context")
	}
	params := &atlasexec.SchemaPlanApproveParams{
		ConfigURL: a.GetConfigURL(),
		Env:       a.GetInput("env"),
		Vars:      a.GetVarsInput("vars"),
		URL:       a.GetInput("plan"),
	}
	if params.URL == "" {
		a.Infof("No plan URL provided, searching for the pending plan")
		planFiles, err := a.Atlas.SchemaPlanList(ctx, &atlasexec.SchemaPlanListParams{
			Context:   tc.GetRunContext(),
			ConfigURL: params.ConfigURL,
			Env:       params.Env,
			Vars:      params.Vars,
			Repo:      a.GetAtlasURLInput("schema-name"),
			DevURL:    a.GetInput("dev-url"),
			Schema:    a.GetArrayInput("schema"),
			Include:   a.GetArrayInput("include"),
			Exclude:   a.GetArrayInput("exclude"),
			From:      a.GetArrayInput("from"),
			To:        a.GetArrayInput("to"),
			Pending:   true,
		})
		if err != nil {
			// On the first merge of a new project, the schema repository does not exist yet.
			// The schema/push step that follows creates it, so there is nothing to approve.
			if m := reRepoNotFound.FindStringSubmatch(err.Error()); m != nil {
				a.Warningf("No schema plan to approve: the schema repository %q was not found. "+
					"On the first merge of a new project, the schema/push step creates it", m[1])
				return nil
			}
			return fmt.Errorf("failed to list schema plans: %w", err)
		}
		if len(planFiles) == 0 {
			a.Infof("No pending schema plan found. If this commit has schema changes and no approved plan exists, " +
				"`schema/apply` will fail. Re-run the schema/plan step to create a new plan")
			return nil
		}
		// A plan that schema/apply created for a deployment must be approved on purpose: in Atlas
		// Cloud, or with `atlas schema plan approve` for a repository in another registry, such as
		// GHCR. Approving it here would let a re-run of the deployment approve its own plan.
		plans := make([]atlasexec.SchemaPlanFile, 0, len(planFiles))
		for _, f := range planFiles {
			if isDeployPlan(f.Name) {
				a.Warningf("Skipping schema plan %s: by its name, schema/apply created it for a deployment, "+
					"so it is approved only through the plan input", f.URL)
				continue
			}
			plans = append(plans, f)
		}
		switch len(plans) {
		case 0:
			a.Warningf("No schema plan was approved. To approve one of the plans above, approve it in Atlas Cloud " +
				"or with \"atlas schema plan approve --url <plan>\", or set the plan input to its URL")
			return nil
		case 1:
			params.URL = plans[0].URL
		default:
			for _, f := range plans {
				a.Infof("Found schema plan: %s", f.URL)
			}
			return fmt.Errorf("found multiple schema plans, please approve or delete the existing plans")
		}
	}
	result, err := a.Atlas.SchemaPlanApprove(ctx, params)
	if err != nil {
		return fmt.Errorf("failed to approve the schema plan: %w", err)
	}
	// Successfully approved the plan. Plans that are not in Atlas Cloud have no link.
	a.Infof("Schema plan approved successfully: %s", cmp.Or(result.Link, result.URL))
	a.SetOutput("link", result.Link)
	a.SetOutput("plan", result.URL)
	a.SetOutput("status", result.Status)
	return nil
}

// reRepoNotFound matches the error of listing the plans of a schema repository that does
// not exist. Unlike the error of inspecting a database schema that does not exist, such as
// `postgres: schema "public" was not found`, it is the whole line.
var reRepoNotFound = regexp.MustCompile(`(?m)^(?:Error: )?schema "([^"]+)" was not found$`)

// isDeployPlan reports whether the plan has the name that schema/apply gives the plans it
// creates for a deployment outside a pull request, "commit-<commit>-<random>", when the
// lint-review input requires an approval. Plans are told apart by their names alone, and
// the ones it creates in a pull request, "pr-<number>-<random>", look like schema/plan's.
func isDeployPlan(name string) bool {
	return strings.HasPrefix(name, "commit-")
}

// SchemaApply runs the GitHub Action for "ariga/atlas-action/schema/apply"
func (a *Actions) SchemaApply(ctx context.Context) (err error) {
	var results []*atlasexec.SchemaApply
	// Determine if the approval process should be used.
	useApproval :=
		a.GetInput("lint-review") != "" &&
			!a.GetBoolInput("auto-approve") &&
			!a.GetBoolInput("dry-run") &&
			a.GetInput("plan") == ""
	if useApproval {
		results, err = a.schemaApplyWithApproval(ctx)
	} else {
		results, err = a.Atlas.SchemaApplySlice(ctx, a.schemaApplyParams())
	}
	// Any errors will print at the end of execution.
	if mErr := (&atlasexec.SchemaApplyError{}); errors.As(err, &mErr) {
		// If the error is a SchemaApplyError, we can still get the successful runs.
		results = mErr.Result
	}
	for _, result := range results {
		if r, ok := a.Action.(Reporter); ok {
			r.SchemaApply(ctx, result)
		}
		if result.Error != "" {
			a.SetOutput("error", result.Error)
			return errors.New(result.Error)
		}
		a.Infof(`"atlas schema apply" completed successfully on the target %q`, result.URL)
	}
	// We generate summary for the successful runs.
	// Then fail the action if there is an error.
	if err != nil {
		a.SetOutput("error", err.Error())
		return err
	}
	return nil
}

// schemaApplyWithApproval applies schema changes with an approval process.
// It waits for the schema plan to be approved before applying the changes.
func (a *Actions) schemaApplyWithApproval(ctx context.Context) ([]*atlasexec.SchemaApply, error) {
	tc, err := a.GetTriggerContext(ctx)
	if err != nil {
		return nil, err
	}
	// Repo names may nest: "atlas://team/app?tag=x" is the repo "atlas://team/app".
	u, err := a.GetURLInput("to")
	if err != nil {
		return nil, err
	}
	var repo string
	if u.Scheme == "atlas" {
		repo = "atlas://" + path.Join(u.Host, u.Path)
	}
	// Wait for the schema plan to be approved and apply the changes. Without the
	// wait-timeout input, the plan is checked once, and applying a plan that is
	// not approved fails.
	waitAndApplyPlan := func(plan *atlasexec.SchemaPlan, origin string) ([]*atlasexec.SchemaApply, error) {
		var (
			f       = plan.File
			printed bool
		)
		a.SetOutput("plan", f.URL)
		err := a.waitingForApproval(func() (bool, error) {
			plans, err := a.Atlas.SchemaPlanList(ctx, a.schemaPlanListParams(
				func(p *atlasexec.SchemaPlanListParams) {
					p.From = a.GetArrayInput("url")
					p.To = a.GetArrayInput("to")
					p.Repo = repo
				},
			))
			if err != nil {
				return false, err
			}
			// Check the created plan exists and is approved.
			var cloudPlan *atlasexec.SchemaPlanFile
			for _, p := range plans {
				if p.URL == f.URL {
					cloudPlan = &p
					break
				}
			}
			if cloudPlan == nil {
				return false, errors.New("schema plan not found")
			}
			if f.Status = cloudPlan.Status; f.Status == "APPROVED" {
				return true, nil
			}
			if !printed {
				printed = true
				if f.Link != "" {
					a.Warningf("Schema plan %q is pending approval, review here: %s", f.Name, f.Link)
				} else {
					a.Warningf("Schema plan %q is pending approval, approve it with: %s", f.Name, approveCommand(f))
				}
			}
			return false, nil
		})
		if f.Status != "" {
			a.SetOutput("plan-status", f.Status)
		}
		// The deployment stops before the plan is approved.
		if (err == nil && f.Status != "APPROVED") || errors.Is(err, ErrApprovalTimeout) {
			if r, ok := a.Action.(PlanApprovalReporter); ok {
				r.PlanApproval(ctx, &PlanApproval{Plan: plan, Origin: origin, RerunCommand: tc.RerunCmd})
			}
		}
		switch {
		case errors.Is(err, ErrApprovalTimeout) && f.Link != "":
			return nil, fmt.Errorf(
				`the schema plan %q was not approved within the specified waiting period. Please review the plan and re-run the action.
You can approve the plan by visiting: %s`, f.Name, f.Link)
		case errors.Is(err, ErrApprovalTimeout):
			return nil, fmt.Errorf(
				`the schema plan %q was not approved within the specified waiting period. Please review the plan and re-run the action.
You can approve the plan by running: %s`, f.Name, approveCommand(f))
		case err != nil:
			return nil, err
		}
		return a.Atlas.SchemaApplySlice(ctx, a.schemaApplyParams(
			func(p *atlasexec.SchemaApplyParams) {
				p.PlanURL = f.URL
			},
		))
	}
	// Create a new approval plan
	createApprovalPlan := func() ([]*atlasexec.SchemaApply, error) {
		hash := generateRandomHash()
		// Build plan name based on the pull request number or commit SHA.
		// Commit SHA is used as a fallback if user setups the action to run on push event.
		name := fmt.Sprintf("commit-%.8s-%s", tc.Commit, hash)
		if tc.PullRequest != nil {
			name = fmt.Sprintf("pr-%d-%s", tc.PullRequest.Number, hash)
		}
		plan, err := a.Atlas.SchemaPlan(ctx, a.schemaPlanParams(
			func(p *atlasexec.SchemaPlanParams) {
				p.From = a.GetArrayInput("url")
				p.To = a.GetArrayInput("to")
				p.Repo = repo
				p.Name = name
				p.Pending = true
			},
		))
		if err != nil {
			if strings.Contains(err.Error(), "The current state is synced with the desired state, no changes to be made") {
				// Nothing to do.
				a.Infof("The current state is synced with the desired state, no changes to be made")
				return nil, nil
			}
			return nil, fmt.Errorf("failed to create schema plan: %w", err)
		}
		a.Infof("Created schema plan %q for this deployment: %s", plan.File.Name, plan.File.URL)
		return waitAndApplyPlan(plan, "by schema/apply for this deployment")
	}
	// Check existing plans and decide to create a new plan.
	review := a.GetInput("lint-review")
	switch plans, err := a.Atlas.SchemaPlanList(ctx, a.schemaPlanListParams(
		func(p *atlasexec.SchemaPlanListParams) {
			p.From = a.GetArrayInput("url")
			p.To = a.GetArrayInput("to")
			p.Repo = repo
		},
	)); {
	case err != nil:
		return nil, fmt.Errorf("failed to list schema plans: %w", err)
	// Let Atlas decide what to do with the existing plans.
	case len(plans) > 1:
		return a.Atlas.SchemaApplySlice(ctx, a.schemaApplyParams())
	// There are no pending plans or the policy is set to "ALWAYS". Create a new plan.
	case len(plans) == 0 && review == "ALWAYS":
		return createApprovalPlan()
	// There are no pending plans and the review policy is set to "WARNING" or "ERROR".
	// In this case, we need plan the changes and check for errors.
	case len(plans) == 0 && (review == "WARNING" || review == "ERROR"):
		plan, err := a.Atlas.SchemaPlan(ctx, a.schemaPlanParams(
			func(p *atlasexec.SchemaPlanParams) {
				p.From = a.GetArrayInput("url")
				p.To = a.GetArrayInput("to")
				p.Repo = repo
				p.DryRun = true
			},
		))
		switch {
		case err != nil && strings.Contains(err.Error(), "The current state is synced with the desired state, no changes to be made"):
			// Nothing to do.
			a.Infof("The current state is synced with the desired state, no changes to be made")
			return nil, nil
		case err != nil:
			return nil, fmt.Errorf("failed to plan schema changes: %w", err)
		}
		if plan.Lint == nil {
			return a.Atlas.SchemaApplySlice(ctx, a.schemaApplyParams())
		}
		needApproval := false
		switch review {
		case "WARNING":
			needApproval = plan.Lint.DiagnosticsCount() > 0
		case "ERROR":
			needApproval = len(plan.Lint.Errors()) > 0
		}
		if !needApproval {
			return a.Atlas.SchemaApplySlice(ctx, a.schemaApplyParams())
		}
		return createApprovalPlan()
	case len(plans) == 1:
		f := &plans[0]
		origin := planOrigin(f.Name)
		if origin != "" {
			a.Infof("Found schema plan %q, created %s: %s", f.Name, origin, f.URL)
		} else {
			a.Infof("Found schema plan %q: %s", f.Name, f.URL)
		}
		return waitAndApplyPlan(&atlasexec.SchemaPlan{File: f}, origin)
	default:
		return nil, errors.New("unexpected state")
	}
}

// rePRPlan matches the name that schema/plan gives the plans it creates in a pull request,
// "pr-<number>-<hash>", unless its name input sets another name.
var rePRPlan = regexp.MustCompile(`^pr-(\d+)-`)

// planOrigin returns how the plan was created as its name tells, or an empty string if
// the name tells nothing. A plan named after a pull request may come from schema/plan, or
// from schema/apply in a deployment that runs in the pull request.
func planOrigin(name string) string {
	switch m := rePRPlan.FindStringSubmatch(name); {
	case isDeployPlan(name):
		return "by schema/apply for a deployment"
	case m != nil:
		return "in pull request #" + m[1]
	case strings.HasPrefix(name, "ref-"):
		return "by schema/plan outside a pull request"
	default:
		return ""
	}
}

// approveCommand returns the Atlas CLI command that approves the plan.
func approveCommand(f *atlasexec.SchemaPlanFile) string {
	return "atlas schema plan approve --url " + f.URL
}

// ScriptExec runs the Action for "ariga/atlas-action/script/exec"
func (a *Actions) ScriptExec(ctx context.Context) error {
	run, err := a.Atlas.ScriptExec(ctx, &atlasexec.ScriptExecParams{
		ConfigURL: a.GetConfigURL(),
		Env:       a.GetInput("env"),
		Vars:      a.GetVarsInput("vars"),
		URL:       a.GetInput("url"),
		Files:     a.GetArrayInput("files"),
		Match:     a.GetInput("match"),
	})
	if err != nil {
		return fmt.Errorf("`atlas script exec` completed with errors:\n%s", err)
	}
	return a.reportScriptRun("exec", run)
}

// ScriptQuery runs the Action for "ariga/atlas-action/script/query"
func (a *Actions) ScriptQuery(ctx context.Context) error {
	run, err := a.Atlas.ScriptQuery(ctx, &atlasexec.ScriptQueryParams{
		ConfigURL: a.GetConfigURL(),
		Env:       a.GetInput("env"),
		Vars:      a.GetVarsInput("vars"),
		URL:       a.GetInput("url"),
		Files:     a.GetArrayInput("files"),
		Match:     a.GetInput("match"),
	})
	if err != nil {
		return fmt.Errorf("`atlas script query` completed with errors:\n%s", err)
	}
	return a.reportScriptRun("query", run)
}

// ScriptLoop runs the Action for "ariga/atlas-action/script/loop"
func (a *Actions) ScriptLoop(ctx context.Context) error {
	run, err := a.Atlas.ScriptLoop(ctx, &atlasexec.ScriptLoopParams{
		ConfigURL: a.GetConfigURL(),
		Env:       a.GetInput("env"),
		Vars:      a.GetVarsInput("vars"),
		URL:       a.GetInput("url"),
		Files:     a.GetArrayInput("files"),
		Match:     a.GetInput("match"),
	})
	if err != nil {
		return fmt.Errorf("`atlas script loop` completed with errors:\n%s", err)
	}
	return a.reportScriptRun("loop", run)
}

// ScriptTest runs the Action for "ariga/atlas-action/script/test"
func (a *Actions) ScriptTest(ctx context.Context) error {
	result, err := a.Atlas.ScriptTest(ctx, &atlasexec.ScriptTestParams{
		ConfigURL: a.GetConfigURL(),
		DevURL:    a.GetInput("dev-url"),
		Env:       a.GetInput("env"),
		Paths:     a.GetArrayInput("paths"),
		Run:       a.GetInput("run"),
		Vars:      a.GetVarsInput("vars"),
	})
	if err != nil {
		return fmt.Errorf("`atlas script test` completed with errors:\n%s", err)
	}
	a.Infof("`atlas script test` completed successfully, no issues found")
	a.Infof("%s", result)
	return nil
}

// ScriptPush runs the Action for "ariga/atlas-action/script/push"
func (a *Actions) ScriptPush(ctx context.Context) error {
	rsp, err := a.Atlas.ScriptPush(ctx, &atlasexec.ScriptPushParams{
		ConfigURL: a.GetConfigURL(),
		Env:       a.GetInput("env"),
		Vars:      a.GetVarsInput("vars"),
		Name:      a.GetInput("script-name"),
		Files:     a.GetArrayInput("files"),
	})
	if err != nil {
		return fmt.Errorf("`atlas script push` completed with errors:\n%s", err)
	}
	if rsp.Error != "" {
		return fmt.Errorf("`atlas script push` completed with errors:\n%s", rsp.Error)
	}
	// Backups are replicated on a best-effort basis, a failure to
	// replicate one of them does not fail the push itself.
	for _, b := range rsp.Backups {
		if b.Error != "" {
			a.Warningf("failed to back up the scripts to %s: %s", b.URL, b.Error)
		}
	}
	a.SetOutput("name", rsp.Name)
	a.SetOutput("files", strconv.Itoa(rsp.Files))
	a.SetOutput("link", rsp.Link)
	a.Infof("`atlas script push` completed successfully, pushed %d file(s) to: %s", rsp.Files, rsp.Link)
	return nil
}

// reportScriptRun logs the report of a "script exec|query|loop" run, sets the
// action outputs and reports an error if the run, or any script in it, failed.
func (a *Actions) reportScriptRun(cmd string, run *atlasexec.ScriptExec) error {
	report, err := json.Marshal(run)
	if err != nil {
		return fmt.Errorf("failed to marshal the script report: %w", err)
	}
	a.SetOutput("report", string(report))
	var outputs, failures []string
	// detail describes a failed step of a script, with its error or diff, if any.
	detail := func(name, kind, step, err, diff string) string {
		msg := fmt.Sprintf("%s: %s %q failed", name, kind, step)
		switch {
		case err != "":
			return msg + ": " + err
		case diff != "":
			return msg + ":\n" + diff
		}
		return msg
	}
	if run.Error != "" {
		failures = append(failures, run.Error)
	}
	for _, s := range run.Scripts {
		for _, m := range s.Messages {
			a.Infof("%s: %s", s.Name, m)
		}
		outputs = append(outputs, s.Outputs...)
		for _, q := range s.Queries {
			outputs = append(outputs, q.Out)
		}
		if s.Error != "" {
			failures = append(failures, fmt.Sprintf("%s: %s", s.Name, s.Error))
		}
		for _, c := range s.Conditions {
			switch {
			case c.Error != "":
				failures = append(failures, detail(s.Name, "condition", c.Name, c.Error, ""))
			case !c.Passed:
				// An unmet condition stops the script gracefully, it is not a failure.
				a.Infof("%s: skipped, condition %q was not met", s.Name, c.Name)
			}
		}
		for _, as := range s.Asserts {
			if !as.Passed {
				failures = append(failures, detail(s.Name, "assert", as.Name, as.Error, ""))
			}
		}
		for _, c := range s.Checks {
			if !c.Passed {
				failures = append(failures, detail(s.Name, "check", c.Name, c.Error, c.Diff))
			}
		}
	}
	a.SetOutput("output", strings.Join(outputs, "\n"))
	if len(failures) > 0 {
		return fmt.Errorf("`atlas script %s` completed with errors:\n%s", cmd, strings.Join(failures, "\n"))
	}
	a.Infof("`atlas script %s` completed successfully, %d script(s) were executed", cmd, len(run.Scripts))
	return nil
}

// SecurityScan runs the Action for "ariga/atlas-action/security/scan"
func (a *Actions) SecurityScan(ctx context.Context) error {
	c, ok := a.Atlas.(SecurityScanner)
	if !ok {
		return errors.New("security scan is not supported by the configured atlas client")
	}
	scan, err := c.SecurityScan(ctx, &atlasexec.SecurityScanParams{
		ConfigURL:   a.GetConfigURL(),
		Env:         a.GetInput("env"),
		Vars:        a.GetVarsInput("vars"),
		URL:         a.GetArrayInput("urls"),
		MinSeverity: a.GetInput("min-severity"),
		FailOn:      a.GetInput("fail-on"),
		Ignore:      a.GetArrayInput("ignore"),
	})
	// The command prints its report before failing on it, or on a step that
	// follows it. e.g., a notify block. Its findings are reported either way.
	if scan == nil {
		return fmt.Errorf("`atlas security scan` completed with errors:\n%s", err)
	}
	report, jsonErr := json.Marshal(scan)
	if jsonErr != nil {
		return fmt.Errorf("failed to marshal the scan report: %w", jsonErr)
	}
	a.SetOutput("report", string(report))
	count, failed := scan.Count(), scan.Failures()
	a.SetOutput("count", strconv.Itoa(count))
	a.SetOutput("failures", strconv.Itoa(len(failed)))
	for _, t := range scan.Targets {
		switch {
		case t.Error != "":
			a.Errorf("%s could not be scanned: %s", t.URL, t.Error)
		case len(t.Vulnerabilities) == 0 && len(t.Extensions) == 0:
			a.Infof("%s: no issues found in the server version", t.URL)
		case len(t.Vulnerabilities) == 0:
			a.Infof("%s: no issues found in the server version and %d extension(s)", t.URL, len(t.Extensions))
		}
		for _, v := range t.Vulnerabilities {
			a.Warningf("%s: %s", t.URL, v.LevelText())
		}
	}
	if r, ok := a.Action.(SecurityScanReporter); ok {
		r.SecurityScan(ctx, scan)
	}
	// issues summarizes the reported issues. e.g., "3 issue(s): 1 critical, 2 high".
	issues := func() string {
		reported := scan.Levels()
		levels := make([]string, 0, len(reported))
		for _, l := range reported {
			levels = append(levels, fmt.Sprintf("%d %s", l.Count, strings.ToLower(l.Level)))
		}
		return fmt.Sprintf("%d issue(s): %s", count, strings.Join(levels, ", "))
	}
	switch {
	// Anything but a failing result failed the command itself.
	case err != nil && !errors.Is(err, atlasexec.ErrSecurityScan):
		return fmt.Errorf("`atlas security scan` completed with errors:\n%s", err)
	// A database that was not scanned leaves its state unknown.
	case len(failed) > 0:
		urls := make([]string, 0, len(failed))
		for _, t := range failed {
			urls = append(urls, t.URL)
		}
		msg := fmt.Sprintf("`atlas security scan` could not scan %d database(s): %s", len(failed), strings.Join(urls, ", "))
		if count > 0 {
			msg += "; also reported " + issues()
		}
		return errors.New(msg)
	case err != nil:
		return fmt.Errorf("`atlas security scan` completed with %s, check the annotations for details", issues())
	case count > 0:
		a.Infof("`atlas security scan` completed successfully with %s, check the annotations for details", issues())
	default:
		a.Infof("`atlas security scan` completed successfully, no issues found")
	}
	return nil
}

// MonitorSchema runs the Action for "ariga/atlas-action/monitor/schema"
func (a *Actions) MonitorSchema(ctx context.Context) error {
	if err := a.RequiredInputs("cloud-token"); err != nil {
		return err
	}
	if err := a.Atlas.Login(ctx, &atlasexec.LoginParams{
		Token: a.GetInput("cloud-token"),
	}); err != nil {
		return fmt.Errorf("failed to login to Atlas Cloud: %w", err)
	}
	params := &atlasexec.SchemaInspectParams{
		ConfigURL: a.GetConfigURL(),
		Env:       a.GetInput("env"),
		Exclude:   a.GetArrayInput("exclude"),
		Include:   a.GetArrayInput("include"),
		Schema:    a.GetArrayInput("schemas"),
		URL:       a.GetInput("url"),
		Format:    `{{ printf "# %s\n# %s\n%s" .RedactedURL .Hash .MarshalHCL }}`,
	}
	if (params.ConfigURL != "" || params.Env != "") && params.URL != "" {
		return errors.New("only one of the inputs 'config' or 'url' must be given")
	}
	hcl, err := a.Atlas.SchemaInspect(ctx, params)
	if err != nil {
		return fmt.Errorf("failed to inspect the schema: %w", err)
	}
	var redactedURL, hash string
	if parts := strings.SplitN(hcl, "\n", 3); len(parts) != 3 {
		return fmt.Errorf("invalid inspect output, expect 3 lines, got %d", len(parts))
	} else {
		redactedURL = strings.TrimPrefix(parts[0], "# ")
		hash = strings.TrimPrefix(parts[1], "# ")
		hcl = parts[2]
	}
	cc, err := a.cloudClient(ctx, "cloud-token")
	if err != nil {
		return err
	}
	id := cloud.ScopeIdent{
		URL:     redactedURL,
		Schemas: params.Schema,
		Exclude: params.Exclude,
		ExtID:   a.GetInput("slug"),
	}
	h, err := cc.SnapshotHash(ctx, &cloud.SnapshotHashInput{ScopeIdent: id})
	if err != nil {
		return fmt.Errorf("failed to get the schema snapshot hash: %w", err)
	}
	input := &cloud.PushSnapshotInput{
		ScopeIdent: id,
		HashMatch:  strings.HasPrefix(h, "h1:") && OldAgentHash(hcl) == h || hash == h,
	}
	if !input.HashMatch {
		input.Snapshot = &cloud.SnapshotInput{Hash: hash, HCL: hcl}
	}
	if a.GetBoolInput("collect-stats") {
		statsParams := &atlasexec.SchemaStatsInspectParams{
			ConfigURL: a.GetConfigURL(),
			Env:       a.GetInput("env"),
			Exclude:   a.GetArrayInput("exclude"),
			Include:   a.GetArrayInput("include"),
			Schema:    a.GetArrayInput("schemas"),
			URL:       a.GetInput("url"),
		}
		stats, err := a.Atlas.SchemaStatsInspect(ctx, statsParams)
		if err != nil {
			return fmt.Errorf("failed to inspect the schema stats: %w", err)
		}
		input.Stats = &cloud.PushSnapshotStatsInput{
			Stats: stats,
			Time:  time.Now(),
		}
	}
	u, err := cc.PushSnapshot(ctx, input)
	if err != nil {
		return fmt.Errorf("failed to push the schema snapshot: %w", err)
	}
	a.SetOutput("url", u)
	a.Infof(`"atlas monitor schema" completed successfully, see the schema in Atlas Cloud: %s`, u)
	return nil
}

// CloudRepoCreate runs the Action for "ariga/atlas-action/create-repo".
func (a *Actions) CloudRepoCreate(ctx context.Context) error {
	params := &atlasexec.CloudRepoCreateParams{
		Name:   a.GetInput("name"),
		Type:   a.GetInput("type"),
		Driver: a.GetInput("driver"),
	}
	rsp, err := a.Atlas.CloudRepoCreate(ctx, params)
	if err != nil {
		return fmt.Errorf("failed to create the repo: %w", err)
	}
	a.SetOutput("url", rsp.URL)
	a.Infof(`"atlas create repo" completed successfully, see the repo in Atlas Cloud: %s`, rsp.URL)
	return nil
}

func (a *Actions) cloudClient(ctx context.Context, tokenInput string) (CloudClient, error) {
	t := a.GetInput(tokenInput)
	if t == "" {
		return nil, fmt.Errorf("missing required input: %q", tokenInput)
	}
	v, err := a.Atlas.Version(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get the atlas version: %w", err)
	}
	return a.CloudClient(t, a.Version, v), nil
}

// ErrApprovalTimeout is returned when the timeout is exceeded in the approval process.
var ErrApprovalTimeout = errors.New("approval process timed out")

// waitingForApproval waits for the plan to be approved.
func (a *Actions) waitingForApproval(isStop func() (bool, error)) error {
	// Based on the retry configuration values, retry the action if there is an error.
	var (
		interval = a.GetDurationInput("wait-interval")
		timeout  = a.GetDurationInput("wait-timeout")
	)
	if interval == 0 {
		interval = time.Second // Default interval is 1 second.
	}
	for started := time.Now(); ; {
		stop, err := isStop()
		if err != nil {
			return err
		}
		if stop || timeout == 0 {
			break
		}
		if time.Since(started) >= timeout {
			return ErrApprovalTimeout
		}
		time.Sleep(interval)
	}
	return nil
}

// OldAgentHash computes a hash of the input. Used by the agent to determine if a new snapshot is needed.
//
// Only here for backwards compatability as for new snapshots the Atlas CLI computed hash is used.
func OldAgentHash(src string) string {
	sha := sha256.New()
	sha.Write([]byte(src))
	return "h1:" + base64.StdEncoding.EncodeToString(sha.Sum(nil))
}

// WorkingDir returns the working directory for the action.
func (a *Actions) WorkingDir() string {
	return a.GetInput("working-directory")
}

// GetConfigURL returns the config URL input.
// It joins multiple config URLs with a comma.
func (a *Actions) GetConfigURL() string {
	return strings.Join(a.GetArrayInput("config"), ",")
}

// GetBoolInput returns the boolean input with the given name.
// The input should be a string representation of boolean. (e.g. "true" or "false")
func (a *Actions) GetBoolInput(name string) bool {
	if s := strings.TrimSpace(a.GetInput(name)); s != "" {
		v, err := strconv.ParseBool(s)
		if err == nil {
			return v
		}
		// Exit the action if got invalid input.
		a.Fatalf("the input %q got invalid value for boolean: %v", name, err)
	}
	return false
}

// GetUin64Input returns the uint64 input with the given name.
// The input should be a string representation of uint64. (e.g. "123")
func (a *Actions) GetUin64Input(name string) uint64 {
	if s := strings.TrimSpace(a.GetInput(name)); s != "" {
		v, err := strconv.ParseUint(s, 10, 64)
		if err == nil {
			return v
		}
		// Exit the action if got invalid input.
		a.Fatalf("the input %q got invalid value for uint64: %v", name, err)
	}
	return 0
}

// GetDurationInput returns the duration input with the given name.
// The input should be a string representation of time.Duration. (e.g. "1s")
func (a *Actions) GetDurationInput(name string) time.Duration {
	if s := strings.TrimSpace(a.GetInput(name)); s != "" {
		v, err := time.ParseDuration(s)
		if err == nil {
			return v
		}
		// Exit the action if got invalid input.
		a.Fatalf("the input %q got invalid value for duration: %v", name, err)
	}
	return 0
}

// GetAtlasURLInput returns the atlas URL input with the given name.
// paramsName is List of input names to be added as query parameters.
func (a *Actions) GetAtlasURLInput(name string, paramsName ...string) string {
	v := a.GetInput(name)
	if v == "" {
		return ""
	}
	u := (&url.URL{Scheme: "atlas", Path: v})
	if len(paramsName) > 0 {
		q := u.Query()
		for _, p := range paramsName {
			if v := a.GetInput(p); v != "" {
				q.Set(p, v)
			}
		}
		u.RawQuery = q.Encode()
	}
	return u.String()
}

// GetURLInput tries to parse the input as URL. In case of a parsing error,
// this function ensures the error does not leak any sensitive information.
func (a *Actions) GetURLInput(name string) (*url.URL, error) {
	u, err := url.Parse(a.GetInput(name))
	if err != nil {
		// Ensure to not leak any sensitive information into logs.
		if uerr := new(url.Error); errors.As(err, &uerr) {
			err = uerr.Err
		}
		a.Fatalf("the input %q is not a valid URL string: %v", name, err)
	}
	return u, nil
}

// GetVarsInput returns the vars input with the given name.
// The input should be a JSON string.
// Example:
// ```yaml
//
//	input: |-
//	  {
//	    "key1": "value1",
//	    "key2": "value2"
//	  }
//
// ```
func (a *Actions) GetVarsInput(name string) atlasexec.VarArgs {
	if s := strings.TrimSpace(a.GetInput(name)); s != "" {
		var v atlasexec.Vars2
		err := json.Unmarshal([]byte(s), &v)
		if err == nil {
			return v
		}
		// Exit the action if got invalid input.
		a.Fatalf("the input %q is not a valid JSON string: %v", name, err)
	}
	return nil
}

// GetArrayInput returns the array input with the given name.
// The input should be a string with new line separated values.
// Example:
// ```yaml
//
//	input: |-
//	  value1
//	  value2
//
// ```
func (a *Actions) GetArrayInput(name string) []string {
	vars := strings.Split(a.GetInput(name), "\n")
	for i, v := range vars {
		vars[i] = strings.TrimSpace(v)
	}
	return slices.DeleteFunc(vars, func(s string) bool {
		return s == ""
	})
}

// GetInputDefault returns the input with the given name.
// If the input is empty, it returns the default value.
func (a *Actions) GetInputDefault(name, def string) string {
	if v := a.GetInput(name); v != "" {
		return v
	}
	return def
}

// DeployRunContext returns the run context for the `migrate/apply`, and `migrate/down` actions.
func (a *Actions) DeployRunContext() *atlasexec.DeployRunContext {
	return &atlasexec.DeployRunContext{
		TriggerType:    a.GetType(),
		TriggerVersion: a.Version,
	}
}

// RequiredInputs returns an error if any of the given inputs are missing.
func (a *Actions) RequiredInputs(input ...string) error {
	for _, in := range input {
		if strings.TrimSpace(a.GetInput(in)) == "" {
			return fmt.Errorf("required input %q is missing", in)
		}
	}
	return nil
}

// schemaApplyParams returns the parameters for the schema apply action based on the inputs.
func (a *Actions) schemaApplyParams(withParams ...func(*atlasexec.SchemaApplyParams)) *atlasexec.SchemaApplyParams {
	params := &atlasexec.SchemaApplyParams{
		ConfigURL:   a.GetConfigURL(),
		Env:         a.GetInput("env"),
		Vars:        a.GetVarsInput("vars"),
		DevURL:      a.GetInput("dev-url"),
		URL:         a.GetInput("url"),
		To:          a.GetInput("to"),
		Schema:      a.GetArrayInput("schema"),
		Include:     a.GetArrayInput("include"),
		Exclude:     a.GetArrayInput("exclude"),
		DryRun:      a.GetBoolInput("dry-run"),
		AutoApprove: a.GetBoolInput("auto-approve"),
		PlanURL:     a.GetInput("plan"),
		TxMode:      a.GetInput("tx-mode"), // Hidden param.
	}
	for _, f := range withParams {
		f(params)
	}
	return params
}

// schemaPlanListParams returns the parameters for the schema plan list action based on the inputs.
func (a *Actions) schemaPlanListParams(
	withParams ...func(*atlasexec.SchemaPlanListParams),
) *atlasexec.SchemaPlanListParams {
	params := &atlasexec.SchemaPlanListParams{
		ConfigURL: a.GetConfigURL(),
		Env:       a.GetInput("env"),
		Vars:      a.GetVarsInput("vars"),
		Repo:      a.GetInput("repo"),
		DevURL:    a.GetInput("dev-url"),
		Schema:    a.GetArrayInput("schema"),
		From:      a.GetArrayInput("from"),
		To:        a.GetArrayInput("to"),
	}
	for _, f := range withParams {
		f(params)
	}
	return params
}

// schemaPlanParams returns the parameters for the schema plan action based on the inputs.
func (a *Actions) schemaPlanParams(
	withParams ...func(*atlasexec.SchemaPlanParams),
) *atlasexec.SchemaPlanParams {
	params := &atlasexec.SchemaPlanParams{
		ConfigURL: a.GetConfigURL(),
		Env:       a.GetInput("env"),
		Vars:      a.GetVarsInput("vars"),
		Schema:    a.GetArrayInput("schema"),
		From:      a.GetArrayInput("from"),
		To:        a.GetArrayInput("to"),
		DevURL:    a.GetInput("dev-url"),
		Repo:      a.GetInput("repo"),
		Name:      a.GetInput("name"),
	}
	for _, f := range withParams {
		f(params)
	}
	return params
}

// GetRunContext returns the run context for the action.
func (tc *TriggerContext) GetRunContext() *atlasexec.RunContext {
	rc := &atlasexec.RunContext{
		URL:     tc.RepoURL,
		Repo:    tc.Repo,
		Branch:  tc.Branch,
		Commit:  tc.Commit,
		SCMType: tc.SCMType,
	}
	if pr := tc.PullRequest; pr != nil {
		rc.URL = pr.URL
	}
	if a := tc.Actor; a != nil {
		rc.Username, rc.UserID = a.Name, a.ID
	}
	return rc
}

// newFiles returns the files that only exists in the current hash.
func newFiles(base, current migrate.HashFile) []string {
	m := maps.Collect(hashIter(current))
	for k := range hashIter(base) {
		delete(m, k)
	}
	return slices.Sorted(maps.Keys(m))
}

func hashIter(hf migrate.HashFile) iter.Seq2[string, string] {
	return func(yield func(string, string) bool) {
		for _, v := range hf {
			if !yield(v.N, v.H) {
				return
			}
		}
	}
}

func execTime(start, end time.Time) string {
	return end.Sub(start).String()
}

func appliedStmts(a *atlasexec.MigrateApply) int {
	total := 0
	for _, file := range a.Applied {
		total += len(file.Applied)
	}
	return total
}

// driftChanges summarizes the changes of a drift report by their kind.
// e.g., "3 change(s): 1 extra, 2 modified".
func driftChanges(s *atlasexec.MigrateDriftSummary) string {
	if s == nil {
		return "0 change(s)"
	}
	kinds := make([]string, 0, 3)
	for _, k := range []struct {
		n    int
		kind string
	}{{s.Extra, "extra"}, {s.Missing, "missing"}, {s.Modified, "modified"}} {
		if k.n > 0 {
			kinds = append(kinds, fmt.Sprintf("%d %s", k.n, k.kind))
		}
	}
	return fmt.Sprintf("%d change(s): %s", s.Total, strings.Join(kinds, ", "))
}

// driftHeader returns the line a drifted database is reported with.
func driftHeader(r *atlasexec.MigrateDrift) string {
	return fmt.Sprintf("%s drifted from the expected state at version %s with %s", r.URL, r.Version, driftChanges(r.Summary))
}

// driftLines returns the changes of a drifted database, as the CLI prints them.
func driftLines(r *atlasexec.MigrateDrift) []string {
	var lines []string
	for _, ch := range r.Changes {
		lines = append(lines, fmt.Sprintf("  -- %s %s:", ch.Kind, ch.Object))
		for _, cmd := range ch.Cmds {
			// Statements over multiple lines are aligned with their first line.
			lines = append(lines, fmt.Sprintf("    -> %s;", strings.ReplaceAll(cmd, "\n", "\n       ")))
		}
	}
	return lines
}

func filterIssues(steps []*atlasexec.StepReport) []*atlasexec.StepReport {
	result := make([]*atlasexec.StepReport, 0, len(steps))
	for _, s := range steps {
		switch {
		case s.Error != "":
			result = append(result, s)
		case s.Result == nil: // No result.
		case s.Result.Error != "" || len(s.Result.Reports) > 0:
			result = append(result, s)
		}
	}
	return result
}

func stepIsError(s *atlasexec.StepReport) bool {
	return s.Error != "" || (s.Result != nil && s.Result.Error != "")
}

// Values of the change-summary and migration-script inputs of schema/plan. By default,
// the change summary is open, unless it lists more than 15 objects, and the migration
// script is collapsed below it. Without a summary, the script is shown as is.
const (
	summaryCollapsed   = "collapsed" // The change summary is collapsed, and the migration script open.
	summaryHidden      = "hidden"    // The comment has no change summary, as on other SCMs.
	migrationExpanded  = "expanded"  // The migration script is open.
	migrationCollapsed = "collapsed" // The migration script is collapsed, even without a summary.
)

// PlanComment is the data of the schema plan comment template.
type PlanComment struct {
	Plan          *atlasexec.SchemaPlan
	RerunCommand  string
	SummaryView   string // The change-summary input: "", "collapsed" or "hidden".
	MigrationView string // The migration-script input: "", "expanded" or "collapsed".
	Summary       bool   // Add the change summary of the plan, if it has one.
	SummarySQL    bool   // Show the statements of each object in the summary.
}

// MigrationOpen reports if the migration script section starts open: as the
// migration-script input sets, or if the change-summary input collapses the summary.
func (c PlanComment) MigrationOpen() bool {
	switch c.MigrationView {
	case migrationExpanded:
		return true
	case migrationCollapsed:
		return false
	default:
		return c.SummaryView == summaryCollapsed
	}
}

// Changes returns the change summary the comment adds, if any.
func (c PlanComment) Changes() *atlasexec.ChangeSummary {
	if !c.Summary || c.SummaryView == summaryHidden || c.Plan == nil || c.Plan.File == nil {
		return nil
	}
	if s := c.Plan.File.Changes; s != nil && len(s.Objects)+len(s.Other) > 0 {
		return s
	}
	return nil
}

// SQL returns the plan statements at the given indexes.
func (c PlanComment) SQL(idx []int) string {
	f := c.Plan.File
	return stmtsText(f.Name, f.Migration, f.Stmts, idx)
}

// renderPlanComment renders the schema plan comment with the change summary of the plan,
// if it has one, it is not hidden, and the comment fits in limit: first with the statements
// of each object, then with their counts only. Otherwise, the comment is rendered as before
// the change summary. Sizes are measured in bytes, which never undercounts the characters
// GitHub limits.
func renderPlanComment(tc *TriggerContext, c *PlanComment, limit int) (string, error) {
	for _, sql := range []bool{true, false} {
		if c.Summary, c.SummarySQL = true, sql; c.Changes() == nil {
			break
		}
		// A summary that fails to render is left out, not the comment.
		if s, err := RenderTemplate("schema-plan.tmpl", c, tc); err == nil && len(s) <= limit {
			return s, nil
		}
	}
	c.Summary, c.SummarySQL = false, false
	return RenderTemplate("schema-plan.tmpl", c, tc)
}

// openObjects is the number of changed objects a lint comment shows open. The files
// past them start collapsed.
const openObjects = 15

// LintComment is the data of the migrate lint comment on GitHub, which adds a change summary.
type LintComment struct {
	Report     *MigrateLintReport
	SummarySQL bool // Show the statements of each object in the summary.
}

// LintFile is a linted file in the change summary of the lint comment.
type LintFile struct {
	*atlasexec.FileReport
	Open bool // Show the summary of the file open.
}

// ChangedFiles returns the files that change schema objects, in lint order. Files that
// change none, such as data-only files, are left out. A file is open if its objects fit
// in the openObjects rows, counted across files.
func (c LintComment) ChangedFiles() []LintFile {
	if c.Report == nil {
		return nil
	}
	var (
		fs   []LintFile
		rows = openObjects
	)
	for _, f := range c.Report.Files {
		if f == nil || f.Changes == nil || len(f.Changes.Objects) == 0 {
			continue
		}
		open := len(f.Changes.Objects) <= rows
		if open {
			rows -= len(f.Changes.Objects)
		}
		fs = append(fs, LintFile{FileReport: f, Open: open})
	}
	return fs
}

// HasStmts reports if any object of the file has statements. The objects of a file
// that runs as one batch have none.
func (f LintFile) HasStmts() bool {
	if f.FileReport == nil || f.Changes == nil {
		return false
	}
	return slices.ContainsFunc(f.Changes.Objects, func(o *atlasexec.ObjectChange) bool {
		return o != nil && len(o.Stmts) > 0
	})
}

// SQL returns the file statements at the given indexes.
func (f LintFile) SQL(idx []int) string {
	return stmtsText(f.Name, f.Text, f.Stmts, idx)
}

// stmtsText returns the statements at the given indexes, joined by newlines. A file
// with a delimiter other than ";", such as "GO", has its statements parsed without
// it, so it is added back to each statement.
func stmtsText(name, text string, stmts []*migrate.Stmt, idx []int) string {
	var (
		delim string
		lines = make([]string, 0, len(idx))
	)
	if ds := migrate.NewLocalFile(name, []byte(text)).Directive("delimiter"); len(ds) > 0 {
		if d := strings.NewReplacer(`\n`, "\n", `\r`, "\r", `\t`, "\t").Replace(ds[0]); d != ";" {
			delim = d
		}
	}
	for _, i := range idx {
		if i >= 0 && i < len(stmts) && stmts[i] != nil {
			lines = append(lines, stmts[i].Text+delim)
		}
	}
	return strings.Join(lines, "\n")
}

// renderLintComment renders the migrate lint comment as other SCMs do, and adds the
// change summary of the linted files, if they have one and it fits in limit: first with
// the statements of each object, then with their counts only. Sizes are measured in
// bytes, which never undercounts the characters GitHub limits.
func renderLintComment(tc *TriggerContext, c *LintComment, limit int) (string, error) {
	comment, err := RenderTemplate("migrate-lint.tmpl", c.Report, tc)
	if err != nil || len(c.ChangedFiles()) == 0 {
		return comment, err
	}
	for _, sql := range []bool{true, false} {
		c.SummarySQL = sql
		// A summary that fails to render is left out, not the comment.
		if s, err := RenderTemplate("lint-changes.tmpl", c, tc); err == nil && len(comment)+len(s) <= limit {
			return comment + s, nil
		}
	}
	return comment, nil
}

// diffStat holds the line counts of an object diff.
type diffStat struct {
	Added, Deleted, Lines int
}

// newDiffStat counts the lines of a diff, and the ones it adds and deletes.
func newDiffStat(diff string) diffStat {
	var s diffStat
	for _, l := range strings.Split(strings.Trim(diff, "\n"), "\n") {
		s.Lines++
		switch {
		case strings.HasPrefix(l, "+"):
			s.Added++
		case strings.HasPrefix(l, "-"):
			s.Deleted++
		}
	}
	return s
}

// Keycaps returns the added and deleted line counts as keycaps. They are plain, as
// GitHub strips CSS from comments, and its math renderer, the only way to color
// them, shows an error on GitHub Enterprise Server and raw markup on mobile.
func (s diffStat) Keycaps() string {
	var caps []string
	for _, c := range []struct {
		n    int
		sign string
	}{{s.Added, "+"}, {s.Deleted, "-"}} {
		if c.n != 0 {
			caps = append(caps, fmt.Sprintf("<kbd>%s%s</kbd>", c.sign, thousands(c.n)))
		}
	}
	return strings.Join(caps, " ")
}

// changeKinds counts the changed objects by their operation, e.g. "1 added, 3 modified".
func changeKinds(objs []*atlasexec.ObjectChange) string {
	counts := make(map[string]int)
	for _, o := range objs {
		switch o.Op {
		case "add", "drop", "rename":
			counts[o.Op]++
		default:
			counts["modify"]++
		}
	}
	var kinds []string
	for _, k := range [][2]string{{"add", "added"}, {"modify", "modified"}, {"rename", "renamed"}, {"drop", "dropped"}} {
		if n := counts[k[0]]; n > 0 {
			kinds = append(kinds, thousands(n)+" "+k[1])
		}
	}
	return strings.Join(kinds, ", ")
}

// plural returns the count and the word, in plural unless the count is 1.
func plural(n int, word string) string {
	if n != 1 {
		word += "s"
	}
	return thousands(n) + " " + word
}

// thousands formats n with a comma between each group of three digits.
func thousands(n int) string {
	s := strconv.Itoa(n)
	for i := len(s) - 3; i > 0 && s[i-1] != '-'; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

// fence returns the code in a fenced code block. The fence is longer than any line
// of backticks in the code, as such a line would otherwise close the block early.
func fence(lang, code string) string {
	code = strings.Trim(code, "\n")
	n := 3
	for _, m := range reFenceLine.FindAllStringSubmatch(code, -1) {
		n = max(n, len(m[1])+1)
	}
	f := strings.Repeat("`", n)
	return f + lang + "\n" + code + "\n" + f
}

// reFenceLine matches the lines that close a fenced code block.
var reFenceLine = regexp.MustCompile("(?m)^ {0,3}(`{3,})[ \t\r]*$")

var (
	//go:embed comments
	comments embed.FS
)

// RenderTemplate renders the given template with the data.
func RenderTemplate(name string, data any, tc *TriggerContext) (string, error) {
	tmpl := template.Must(
		template.New("comments").
			Funcs(template.FuncMap{
				"execTime":     execTime,
				"appliedStmts": appliedStmts,
				"driftChanges": driftChanges,
				"filterIssues": filterIssues,
				"stepIsError":  stepIsError,
				"repoLink": func(planLink string) string {
					// Extract repository link from plan link
					// e.g. "https://ariga-atlas.atlasgo.cloud/schemas/1/plans/2"
					// becomes "https://ariga-atlas.atlasgo.cloud/schemas/1"
					if i := strings.LastIndex(planLink, "/plans/"); i != -1 {
						return planLink[:i]
					}
					return planLink
				},
				"stmtsDetected": func(plan *atlasexec.SchemaPlanFile) string {
					switch l := len(plan.Stmts); l {
					case 0:
						return "No statements detected"
					case 1:
						return "1 new statement detected"
					default:
						return fmt.Sprintf("%d new statements detected", l)
					}
				},
				"filesDetected": func(files []*atlasexec.FileReport) string {
					switch l := len(files); l {
					case 0:
						return "No migration files detected"
					case 1:
						return "1 new migration file detected"
					default:
						return fmt.Sprintf("%d new migration files detected", l)
					}
				},
				"fileNames": func(files []*atlasexec.FileReport) []string {
					names := make([]string, len(files))
					for i, f := range files {
						names[i] = f.Name
					}
					return names
				},
				"stepSummary": func(s *atlasexec.StepReport) string {
					if s.Text == "" {
						return s.Name
					}
					return s.Name + "\n" + s.Text
				},
				"stepDetails": func(s *atlasexec.StepReport) string {
					if s.Result == nil {
						return s.Error
					}
					var details []string
					for _, r := range s.Result.Reports {
						if t := r.Text; t != "" {
							details = append(details, fmt.Sprintf("**%s%s**", strings.ToUpper(t[:1]), t[1:]))
						}
						for _, d := range r.Diagnostics {
							if d.Code == "" {
								details = append(details, d.Text)
							} else {
								details = append(details, fmt.Sprintf("%[1]s [(%[2]s)](https://atlasgo.io/lint/analyzers#%[2]s)", d.Text, d.Code))
							}
						}
					}
					return strings.Join(details, "\n")
				},
				"firstUpper": func(s string) string {
					if s == "" {
						return ""
					}
					return strings.ToUpper(s[:1]) + s[1:]
				},
				"assetsImage": func(s string) (string, error) {
					u, err := url.Parse("https://release.ariga.io/images/assets")
					if err != nil {
						return "", err
					}
					u = u.JoinPath(s)
					u.RawQuery = "v=1" // Cache buster.
					return u.String(), nil
				},
				"join": strings.Join,
				"codeblock": func(lang, code string) string {
					return fmt.Sprintf("\n\n```%s\n%s\n```\n\n", lang, strings.Trim(code, "\n"))
				},
				"details": func(label, details string) string {
					return fmt.Sprintf("<details><summary>%s</summary>%s</details>", label, details)
				},
				"link": func(text, href string) string {
					return fmt.Sprintf(`<a href=%q target="_blank">%s</a>`, href, text)
				},
				"image": func(args ...any) (string, error) {
					var attrs string
					var src any
					switch len(args) {
					case 1:
						src, attrs = args[0], fmt.Sprintf("src=%q", args...)
					case 2:
						src, attrs = args[1], fmt.Sprintf("width=%[1]q height=%[1]q src=%[2]q", args...)
					case 3:
						src, attrs = args[2], fmt.Sprintf("width=%q height=%q src=%q", args...)
					case 4:
						src, attrs = args[3], fmt.Sprintf("width=%q height=%q alt=%q src=%q", args...)
					default:
						return "", fmt.Errorf("invalid number of arguments %d", len(args))
					}
					// Some SCMs, like Azure DevOps, don't support <picture> tags and don't allow clicking to view the full size.
					// We can simply use the <img> tag instead.
					if tc != nil && tc.SCMType == atlasexec.SCMTypeAzureDevOps {
						return fmt.Sprintf(`<img %s/>`, attrs), nil
					}
					// Wrap the image in a picture element to avoid
					// clicking on the image to view the full size.
					return fmt.Sprintf(`<picture><source media="(prefers-color-scheme: light)" srcset=%q><img %s/></picture>`, src, attrs), nil
				},
				"nl2br": func(s string) string { return strings.ReplaceAll(s, "\n", "<br/>") },
				"nl2sp": func(s string) string { return strings.ReplaceAll(s, "\n", " ") },
				// codefence is like codeblock, with a fence longer than any line of backticks in the code.
				"codefence": func(lang, code string) string {
					return "\n\n" + fence(lang, code) + "\n\n"
				},
				// escape escapes the text characters that HTML would read as markup.
				"escape": strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace,
				// changeSign marks the operation of a changed object in the plan summary.
				"changeSign": func(op string) string {
					switch op {
					case "add":
						return "+"
					case "drop":
						return "-"
					default:
						return "~"
					}
				},
				"num":         thousands,
				"plural":      plural,
				"changeKinds": changeKinds,
				"diffStat":    newDiffStat,
				"lines": func(s string) int {
					return strings.Count(strings.Trim(s, "\n"), "\n") + 1
				},
				// planComment returns the plan comment data. Other data the template took
				// before PlanComment, such as a map holding the plan, has no change summary.
				"planComment": func(data any) *PlanComment {
					if c, ok := data.(*PlanComment); ok {
						return c
					}
					return &PlanComment{}
				},
				"approveCommand": approveCommand,
			}).
			ParseFS(comments, "comments/*"),
	)
	var buf bytes.Buffer
	if err := tmpl.ExecuteTemplate(&buf, name, data); err != nil {
		return "", err
	}
	return buf.String(), nil
}

// toEnvName converts the given string to an environment variable name.
func toEnvName(s string) string {
	return strings.ToUpper(strings.NewReplacer(
		" ", "_", "-", "_", "/", "_",
	).Replace(s))
}

// toInputVarName converts the given string to an input variable name.
func toInputVarName(input string) string {
	return "ATLAS_INPUT_" + toEnvName(input)
}

// ToInputVarName converts the given string to an input variable name.
func toOutputVarName(action, output string) string {
	return "ATLAS_OUTPUT_" + toEnvName(action+"_"+output)
}

// toDotenvVar returns the line that sets the output variable in a GitLab
// dotenv report: NAME=value, unquoted, because GitLab keeps quotes as part of
// the value.
//
// A later job reads the value only after these expansion passes:
//
//  1. Only when a trigger job forwards it to a downstream pipeline
//     (trigger:forward:pipeline_variables), GitLab expands $NAME, ${NAME} and
//     %NAME%, with no escape: in $$NAME it expands $NAME (ExpandVariables).
//  2. GitLab expands $NAME, ${NAME} and %NAME%, and keeps $$, %% and ${} as
//     they are (Gitlab::Ci::Variables::Collection#expand_value).
//  3. The runner expands the result again with Go's os.Expand, where $$ becomes
//     $, and ${} expands to nothing (Variables.ExpandValue in GitLab Runner).
//
// So every $ is written as $$, and ${} goes after a $ that comes before a name
// or "{", and after a % that comes before a name, so that no pass sees a
// reference. A value read from the database therefore never expands into a
// CI/CD variable, such as a secret, and comes out of the expansion unchanged.
//
// Carriage returns and newlines are written as \r and \n, because a dotenv
// value cannot span lines. GitLab also trims leading and trailing whitespace.
// Invalid UTF-8 is replaced, because GitLab reads the whole file in another
// encoding when it finds any.
func toDotenvVar(action, output, value string) string {
	value = strings.ToValidUTF8(value, "\uFFFD")
	var b strings.Builder
	b.WriteString(toOutputVarName(action, output))
	b.WriteByte('=')
	for i := 0; i < len(value); i++ {
		var next byte
		if i+1 < len(value) {
			next = value[i+1]
		}
		switch c := value[i]; {
		case c == '$' && (isNameStart(next) || next == '{'):
			b.WriteString("$$${}")
		case c == '$':
			b.WriteString("$$")
		case c == '%' && isNameStart(next):
			b.WriteString("%${}")
		case c == '\r':
			b.WriteString(`\r`)
		case c == '\n':
			b.WriteString(`\n`)
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}

// isNameStart reports whether c can start a CI/CD variable name.
func isNameStart(c byte) bool {
	return c == '_' || 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z'
}

// toShellExport returns a shell command that exports the output variable,
// for files that a shell later sources: `export NAME='value'`.
//
// Inside single quotes the shell runs and expands nothing, so sourcing the
// line restores the value byte for byte, newlines included. A single quote
// cannot appear inside single quotes, so each one ends the quoted text, adds
// an escaped quote and starts a new quoted text.
func toShellExport(action, output, value string) string {
	return fmt.Sprintf("export %s='%s'", toOutputVarName(action, output),
		strings.ReplaceAll(value, "'", `'\''`))
}

// fprintln writes the given values to the file using fmt.Fprintln.
func fprintln(name string, val ...any) error {
	// Write the output to a file.
	f, err := os.OpenFile(name, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
	if err != nil {
		return fmt.Errorf("failed to open file: %w", err)
	}
	defer f.Close()
	_, err = fmt.Fprintln(f, val...)
	return err
}

func redactedURL(s string) (string, error) {
	u, err := sqlclient.ParseURL(s)
	if err != nil {
		return "", err
	}
	return u.Redacted(), nil
}

// commentMarker creates a hidden marker to identify the comment as one created by this action.
func commentMarker(id string) string {
	return fmt.Sprintf(`<!-- generated by ariga/atlas-action for %v -->`, id)
}

func schemaLintCommentID(tc *TriggerContext) string {
	id := "schema-lint"
	if url := tc.Act.GetInput("url"); url != "" {
		id = url
	}
	return id
}

// generateRandomHash generates a random 32-bit hash.
func generateRandomHash() string {
	n := make([]byte, 4)
	_, err := rand.Read(n)
	if err != nil {
		panic(err)
	}
	return fmt.Sprintf("%08x", n)
}

type coloredLogger struct {
	w io.Writer
	// colors turns the colors on for a CI that shows them in its log, although
	// the job has no terminal for the color package to detect.
	colors bool
}

// Infof implements the Logger interface.
func (l *coloredLogger) Infof(msg string, args ...any) {
	l.printf(color.FgCyan, msg, args...)
}

// Warningf implements the Logger interface.
func (l *coloredLogger) Warningf(msg string, args ...any) {
	l.printf(color.FgYellow, msg, args...)
}

// Errorf implements the Logger interface.
func (l *coloredLogger) Errorf(msg string, args ...any) {
	l.printf(color.FgRed, msg, args...)
}

// printf writes the message in the color, as the <Color>String functions of
// the color package do.
func (l *coloredLogger) printf(attr color.Attribute, msg string, args ...any) {
	c := color.New(attr)
	if l.colors {
		c.EnableColor()
	}
	if len(args) > 0 {
		msg = fmt.Sprintf(msg, args...)
	}
	fmt.Fprintln(l.w, c.Sprint(msg))
}

// Fatalf implements the Logger interface.
func (l *coloredLogger) Fatalf(msg string, args ...any) {
	l.Errorf(msg, args...)
	os.Exit(1)
}

var _ Logger = (*coloredLogger)(nil)

type logWriter func(string, ...any)

var _ io.Writer = (*logWriter)(nil)

// Write implements the io.Writer interface for logWriter.
// It writes p to the log using the logWriter function.
func (s logWriter) Write(p []byte) (int, error) {
	s("%s", string(p))
	return len(p), nil
}
