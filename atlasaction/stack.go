// Copyright 2021-present The Atlas Authors. All rights reserved.
// This source code is licensed under the Apache 2.0 license found
// in the LICENSE file in the root directory of this source tree.

package atlasaction

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"ariga.io/atlas-action/internal/github"
	"ariga.io/atlas/atlasexec"
	"ariga.io/atlas/sql/migrate"
)

const (
	// sumMergeDriver is the name of the merge driver that resolves the conflicts in
	// atlas.sum while the commits of a layer are replayed. The file is regenerated
	// after the replay, so the driver keeps whichever version is checked out.
	sumMergeDriver = "atlas-sum"
	// maxClockWait is the longest the action waits for the clock to pass a migration
	// version, before it moves the migrations above it.
	maxClockWait = 5 * time.Minute
	// versionLayout is the layout of the versions `atlas migrate rebase` writes.
	versionLayout = "20060102150405"
	// stackHint is appended to the errors that leave a stack untouched.
	stackHint = "Nothing was pushed. Restack it locally with `gh stack rebase`, then push it with `gh stack push`"
)

type (
	// restacker restacks stacked pull requests whose migration directories conflict.
	restacker struct {
		*Actions
		tc      *TriggerContext
		sc      StackClient
		remote  string
		dirURL  string
		dir     string // Migration directory, relative to the working directory.
		abs     string // Migration directory, as an absolute path.
		wd      string // Working directory of the git commands, as an absolute path.
		rel     string // Migration directory, relative to the repository root.
		atlas   bool   // Whether the directory has the default Atlas format.
		message string // Message of the commits that fix the migration directory.
		// moved holds the heads the branches had before this run restacked them,
		// for the stacks that are based on them.
		moved map[string]string
		// hasPR caches whether each base branch has an open pull request.
		hasPR map[string]bool
		// history caches the heads each branch had, for the stacks that share the
		// branch, like the trunk of several stacks. It is nil if unknown.
		history map[string]*BranchHistory
		// fetched holds the local refs the run fetched at once for the stacks it found first, and did
		// not push since: the remote-tracking refs of their branches, and the heads of their merged pull
		// requests. A stack whose refs all are in it checks its migrations without a fetch of its own.
		fetched map[string]bool
	}
	// layerState is the state of a layer while its stack is restacked.
	layerState struct {
		StackLayer
		old, new string // Head commit before and after the restack.
		fork     *fork  // Where the own commits of the layer start.
	}
	// fork is the commit a layer was built on: the newest commit of the
	// layer below it, or of the trunk, that the layer has.
	fork struct {
		commit   string // The fork point.
		upstream string // The upstream to replay the commits after the fork point from.
		reason   string // Why the fork point is not trusted, empty if it is known to be exact.
		// others holds the heads of the branch below that the layer also has, which neither contain the fork point nor
		// each other, like after the layer merged an old copy of that branch. The replay skips their commits too.
		others []string
	}
)

// migrateAutoRebaseStacks restacks the stack of the branch the action runs on, and the stacks
// that target the branch. A pull request of the branch that is not stacked and targets the base
// branch is rebased onto it first, as without the "stack" input.
func (a *Actions) migrateAutoRebaseStacks(ctx context.Context, tc *TriggerContext) error {
	if t := a.GetType(); t != atlasexec.TriggerTypeGithubAction {
		return fmt.Errorf(`the "stack" input is supported only on GitHub Actions, not on %s`, t)
	}
	if strings.TrimSpace(a.GetInput("base-sha")) != "" || a.GetBoolInput("force-rebase") {
		return errors.New(`the "stack" input cannot be used with "base-sha" or "force-rebase"`)
	}
	var sc StackClient
	if tc.SCMClient != nil {
		c, err := tc.SCMClient()
		if err != nil {
			return fmt.Errorf("failed to create the SCM client: %w", err)
		}
		sc, _ = c.(StackClient)
	}
	if sc == nil {
		return errors.New(`the "stack" input is supported only for repositories hosted on GitHub`)
	}
	if tc.Branch == "" {
		return errors.New("failed to determine the branch the action runs on")
	}
	stacks, single, lookupErr, err := a.branchStacks(ctx, sc, tc)
	if err != nil {
		return err
	}
	var (
		r         *restacker
		rerr      error
		branchErr error
		// Head of the branch before its rebase. The commit of the run is not one on pull_request events: it is
		// the test merge of the pull request, or the head of the base branch.
		head string
		// Whether the checkout had changes before the rebase of the branch. The restack refuses them, and a failed
		// rebase must not discard them.
		dirty bool
	)
	if len(stacks) > 0 {
		if r, rerr = a.newRestacker(ctx, tc, sc); rerr == nil && single {
			dirty = r.checkClean(ctx) != nil
		}
	}
	if single {
		remote := a.GetInputDefault("remote", "origin")
		if out, err := a.exec(ctx, "git", "rev-parse", "--verify", "--quiet", "refs/remotes/"+remote+"/"+tc.Branch+"^{commit}"); err == nil {
			head = strings.TrimSpace(string(out))
		}
		// A queued run may start after its branch moved again, like after a force-push that dropped the commit of its
		// push. The rebase merges into the head of the checkout, and its push would bring back what the branch dropped.
		if head != "" {
			out, err := a.exec(ctx, "git", "ls-remote", remote, "refs/heads/"+tc.Branch)
			var now string
			for line := range strings.SplitSeq(string(out), "\n") {
				if sha, ref, ok := strings.Cut(line, "\t"); ok && ref == "refs/heads/"+tc.Branch {
					now = sha
				}
			}
			// The rebase merges into the local branch, which an earlier step of the job may have left without the head, like
			// a "git fetch" that moved the remote-tracking branch after the checkout. Its leased push would replace the head.
			behind := false
			if local, err := a.exec(ctx, "git", "rev-parse", "--verify", "--quiet", "refs/heads/"+tc.Branch+"^{commit}"); err == nil {
				_, err = a.exec(ctx, "git", "merge-base", "--is-ancestor", head, strings.TrimSpace(string(local)))
				behind = err != nil
			}
			switch {
			case err != nil:
				branchErr = fmt.Errorf("failed to read the head of %q: %w", tc.Branch, err)
			case now != head:
				a.Warningf("%q moved since it was checked out at %s, skipping its rebase. The run of the push that moved it rebases it", tc.Branch, short(head))
				single = false
			case behind:
				a.Warningf("%q is checked out at a commit without its head %s, skipping its rebase. The run of the push that moved it rebases it", tc.Branch, short(head))
				single = false
			}
		}
		if single && branchErr == nil {
			// A force-push after the check above, that drops commits of the head, must not get them back.
			if branchErr = a.migrateAutoRebaseBranch(ctx, tc, head); branchErr != nil && len(stacks) > 0 {
				a.Warningf("failed to rebase %q, restacking the stacks that target it: %v", tc.Branch, branchErr)
			}
		}
	}
	if len(stacks) == 0 {
		if !single {
			a.SetOutput("rebased", "false")
		}
		return errors.Join(branchErr, lookupErr)
	}
	if rerr != nil {
		return errors.Join(branchErr, lookupErr, rerr)
	}
	switch {
	case branchErr != nil && !dirty:
		// Leave the merge that the failed rebase may have left in progress.
		if err := r.discard(ctx); err != nil {
			return errors.Join(branchErr, lookupErr, err)
		}
	case branchErr == nil && single && head != "":
		// The rebase of the branch moves it like a restack, and the stacks on it are built on the head it had.
		if h, err := r.git(ctx, "rev-parse", "--verify", "--quiet", r.remoteRef(tc.Branch)); err == nil && h != head {
			r.moved[tc.Branch] = head
		}
	}
	pushed, current, err := r.run(ctx, stacks)
	// Keep the output of the rebase of the branch, unless the stacks were pushed.
	if pushed || !single || branchErr != nil {
		a.SetOutput("rebased", strconv.FormatBool(pushed))
	}
	if current != "" {
		if latest, err := a.Atlas.MigrateLs(ctx, &atlasexec.MigrateLsParams{
			DirURL: r.dirURL,
			Short:  true,
			Latest: true,
		}); err != nil {
			a.Warningf("failed to get latest migration version: %v", err)
		} else {
			a.SetOutput("latest_version", strings.TrimSpace(latest))
		}
	}
	return errors.Join(branchErr, lookupErr, err)
}

// branchStacks returns the stacks to restack for the branch: its own stack, if one of its open pull
// requests is stacked, and the open stacks that target the branch. single reports whether the branch
// has an open pull request that is not stacked and targets the base branch, which is rebased onto it
// as without the "stack" input. Failed lookups of stacks are returned in lookupErr, and do not stop
// the others.
func (a *Actions) branchStacks(ctx context.Context, sc StackClient, tc *TriggerContext) (stacks []*Stack, single bool, lookupErr, _ error) {
	prs, err := sc.OpenPullRequests(ctx, tc.Branch, "")
	if err != nil {
		return nil, false, nil, fmt.Errorf("failed to list the open pull requests of %q: %w", tc.Branch, err)
	}
	var nums []int
	for _, pr := range prs {
		if pr.Stack != 0 && !slices.Contains(nums, pr.Stack) {
			nums = append(nums, pr.Stack)
		}
	}
	if len(nums) > 1 {
		slices.Sort(nums)
		return nil, false, nil, fmt.Errorf("branch %q belongs to more than one stack (%s), restack them manually", tc.Branch, stackNumbers(nums))
	}
	var errs []error
	if len(nums) == 1 {
		switch s, err := sc.Stack(ctx, nums[0]); {
		case err != nil:
			errs = append(errs, fmt.Errorf("failed to get stack #%d: %w", nums[0], err))
		case s == nil:
			// The pull request was unstacked after it was listed.
			a.Warningf("Stack #%d of %q was not found, skipping it", nums[0], tc.Branch)
			nums = nil
		default:
			stacks = append(stacks, s)
		}
	}
	if len(nums) == 0 && len(prs) > 0 {
		switch base := a.GetInputDefault("base-branch", tc.DefaultBranch); {
		case base == "":
			a.Warningf(`Pull request #%d of %q is not stacked, set the "base-branch" input to rebase it`, prs[0].Number, tc.Branch)
		case slices.ContainsFunc(prs, func(pr *PullRequest) bool { return pr.Base == base }):
			single = true
		default:
			a.Infof("Pull request #%d of %q targets %q and is not stacked", prs[0].Number, tc.Branch, prs[0].Base)
		}
	}
	// The branch may be the trunk of stacks, like main, a long-lived branch, or a branch of a stack.
	seen := make(map[int]bool)
	for _, s := range stacks {
		seen[s.Number] = true
	}
	more, err := a.targetStacks(ctx, sc, tc.Branch, seen)
	if _, ok := errors.AsType[*listError](err); ok {
		return nil, false, nil, err
	}
	stacks = append(stacks, more...)
	if len(stacks) == 0 && !single && err == nil && len(errs) == 0 {
		a.Infof("No stacks target %q, nothing to restack", tc.Branch)
	}
	return stacks, single, errors.Join(append(errs, err)...), nil
}

// listError is returned when the pull requests that target a branch cannot be listed.
type listError struct{ error }

func (e *listError) Unwrap() error { return e.error }

// targetStacks returns the stacks that target the branch and are not seen yet, sorted by their
// numbers, and marks them as seen. It skips the stacks that are not found, unless none of them is.
func (a *Actions) targetStacks(ctx context.Context, sc StackClient, branch string, seen map[int]bool) ([]*Stack, error) {
	prs, err := sc.OpenPullRequests(ctx, "", branch)
	if err != nil {
		return nil, &listError{fmt.Errorf("failed to list the open pull requests that target %q: %w", branch, err)}
	}
	var (
		stacks  []*Stack
		errs    []error
		missing []int
		lookups int
	)
	for _, pr := range prs {
		if pr.Stack == 0 || seen[pr.Stack] {
			continue
		}
		seen[pr.Stack] = true
		lookups++
		switch s, err := sc.Stack(ctx, pr.Stack); {
		case err != nil:
			errs = append(errs, fmt.Errorf("failed to get stack #%d: %w", pr.Stack, err))
		case s == nil:
			// The pull request was unstacked after it was listed.
			a.Warningf("Stack #%d of pull request #%d was not found, skipping it", pr.Stack, pr.Number)
			missing = append(missing, pr.Stack)
		case s.Base == branch:
			stacks = append(stacks, s)
		}
	}
	if len(missing) > 0 && len(missing) == lookups {
		slices.Sort(missing)
		errs = append(errs, fmt.Errorf("none of the stacks of the pull requests that target %q was found (%s)", branch, stackNumbers(missing)))
	}
	slices.SortFunc(stacks, func(x, y *Stack) int { return cmp.Compare(x.Number, y.Number) })
	return stacks, errors.Join(errs...)
}

func (a *Actions) newRestacker(ctx context.Context, tc *TriggerContext, sc StackClient) (*restacker, error) {
	u, err := url.Parse(a.GetInputDefault("dir", "file://migrations"))
	if err != nil {
		return nil, fmt.Errorf("failed to parse dir URL: %w", err)
	}
	if u.Scheme != "file" {
		return nil, fmt.Errorf(`the "stack" input requires a local migration directory (file://), got %q`, u.Redacted())
	}
	r := &restacker{
		Actions: a,
		tc:      tc,
		sc:      sc,
		remote:  a.GetInputDefault("remote", "origin"),
		dirURL:  u.String(),
		dir:     filepath.Join(u.Host, u.Path),
		atlas:   u.Query().Get("format") == "" || u.Query().Get("format") == formatAtlas,
		moved:   make(map[string]string),
		hasPR:   make(map[string]bool),
		history: make(map[string]*BranchHistory),
		fetched: make(map[string]bool),
	}
	r.message = fmt.Sprintf("%s: rebase migration files", r.dir)
	v, err := r.git(ctx, "--version")
	if err != nil {
		return nil, err
	}
	a.Infof("auto-rebase stacks with %s", v)
	switch out, err := r.git(ctx, "rev-parse", "--is-shallow-repository"); {
	case err != nil:
		return nil, err
	case out == "true":
		return nil, errors.New("restacking requires the full git history, set `fetch-depth: 0` in actions/checkout")
	}
	top, err := r.git(ctx, "rev-parse", "--show-toplevel")
	if err != nil {
		return nil, err
	}
	// The working directory of git, instead of the one of the process, as the commands may run elsewhere.
	prefix, err := r.git(ctx, "rev-parse", "--show-prefix")
	if err != nil {
		return nil, err
	}
	r.wd = filepath.Join(top, filepath.FromSlash(prefix))
	if r.abs = r.dir; !filepath.IsAbs(r.abs) {
		r.abs = filepath.Join(r.wd, r.dir)
	}
	if r.rel, err = repoPath(top, r.wd, r.dir); err != nil {
		return nil, err
	}
	return r, nil
}

const formatAtlas = "atlas"

// repoPath returns the path of the migration directory relative to the repository root.
// A relative dir is relative to the working directory cwd.
func repoPath(top, cwd, dir string) (string, error) {
	abs := dir
	if !filepath.IsAbs(abs) {
		// Git reports the root with symbolic links resolved.
		if c, err := filepath.EvalSymlinks(cwd); err == nil {
			cwd = c
		}
		abs = filepath.Join(cwd, dir)
		// The directory is hashed in the working tree, but git does not follow symbolic links.
		if resolved, err := filepath.EvalSymlinks(abs); err == nil && resolved != abs {
			return "", fmt.Errorf("restacking does not support a migration directory that is a symbolic link, or under one: %q", dir)
		}
	} else if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		abs = resolved
	}
	if t, err := filepath.EvalSymlinks(top); err == nil {
		top = t
	}
	rel, err := filepath.Rel(top, abs)
	if err != nil || !filepath.IsLocal(rel) {
		return "", fmt.Errorf("migration directory %q is outside of the git repository", dir)
	}
	if strings.ContainsAny(rel, " \t\r\n\"'\\*?[]!#:") {
		return "", fmt.Errorf("restacking does not support migration directories with spaces or special characters in their path: %q", rel)
	}
	return filepath.ToSlash(rel), nil
}

// run restacks the given stacks, and reports whether it pushed any branch, and the new head
// of the branch the action runs on, if it was restacked. Each stack is pushed on its own, all
// its branches at once, so a failure leaves its branches as they were and does not stop the
// other stacks.
func (r *restacker) run(ctx context.Context, stacks []*Stack) (pushed bool, current string, err error) {
	// Restore the branch, or the detached commit, the action started on.
	start := []string{"switch", "--quiet", "--discard-changes"}
	if ref, err := r.git(ctx, "symbolic-ref", "--quiet", "HEAD"); err == nil && strings.HasPrefix(ref, "refs/heads/") {
		start = append(start, strings.TrimPrefix(ref, "refs/heads/"))
	} else if sha, err := r.git(ctx, "rev-parse", "HEAD"); err == nil {
		start = append(start, "--detach", sha)
	} else {
		return false, "", err
	}
	if err := r.checkClean(ctx); err != nil {
		return false, "", err
	}
	restore, err := r.installMergeDriver(ctx)
	if err != nil {
		return false, "", err
	}
	defer func() {
		rerr := restore()
		args := start
		if current != "" {
			args = []string{"switch", "--quiet", "--discard-changes", "--force-create", r.tc.Branch, current}
		}
		_, cerr := r.git(ctx, args...)
		err = errors.Join(err, rerr, cerr, r.clean(ctx))
	}()
	var errs []error
	seen := make(map[int]bool)
	for _, s := range stacks {
		seen[s.Number] = true
	}
	r.prefetch(ctx, stacks)
	// The list grows with the stacks based on the branches that are restacked.
	for i := 0; i < len(stacks); i++ {
		s := stacks[i]
		layers, err := r.restack(ctx, s)
		if err != nil {
			errs = append(errs, fmt.Errorf("stack #%d: %w", s.Number, err))
			continue
		}
		for _, l := range layers {
			if l.old == l.new {
				continue
			}
			pushed = true
			if l.Branch == r.tc.Branch {
				current = l.new
			}
			r.moved[l.Branch] = l.old
			// Stacks based on the branch, like a stack based on a branch of another stack.
			more, err := r.targetStacks(ctx, r.sc, l.Branch, seen)
			if err != nil {
				errs = append(errs, err)
			}
			stacks = append(stacks, more...)
		}
	}
	return pushed, current, errors.Join(errs...)
}

// restack restacks the open layers of the stack whose migration directories
// conflict, and the layers above them. All the restacked branches are pushed
// at once, and nothing is pushed if one of them fails.
func (r *restacker) restack(ctx context.Context, s *Stack) ([]*layerState, error) {
	merged, layers, end := openLayers(s)
	// Pull requests above a closed one cannot merge, until it is reopened or unstacked.
	if end >= 0 {
		if above := len(s.Layers) - end - 1; above > 0 {
			r.Warningf("Stack #%d: pull request #%d is closed, skipping the %d pull request(s) above it", s.Number, s.Layers[end].Number, above)
		}
	}
	if len(layers) == 0 {
		r.Infof("Stack #%d has no open pull requests, nothing to restack", s.Number)
		return nil, nil
	}
	// The layers are rebased in the order GitHub lists them, from the bottom up.
	for i, l := range layers[1:] {
		if below := layers[i]; l.Base != below.Branch {
			return nil, fmt.Errorf("pull request #%d targets %q, not the branch of #%d (%s) listed below it", l.Number, l.Base, below.Number, below.Branch)
		}
	}
	// The bottom one targets the base of the stack, or, until GitHub retargets it, the branch that merged below it.
	if l := layers[0]; l.Base != s.Base && (merged == nil || l.Base != merged.Branch) {
		return nil, fmt.Errorf("pull request #%d targets %q, not the base of the stack %q", l.Number, l.Base, s.Base)
	}
	r.Infof("Stack #%d: %s", s.Number, describeStack(s.Base, layers))
	// Most runs find nothing to restack, and need neither the history of the branches nor the fork points.
	// The check reads the branches the run fetched at once, if it did. As they may have moved since, a stack
	// that needs a restack fetches them again, and is restacked on their latest heads.
	prefetched := r.prefetched(s.Base, merged, layers)
	trunk, ok, err := r.check(ctx, s.Base, merged, layers, !prefetched)
	if err == nil && !ok && prefetched {
		trunk, ok, err = r.check(ctx, s.Base, merged, layers, true)
	}
	switch {
	case err != nil:
		return nil, err
	case ok:
		r.Infof("Migrations of all the pull requests are up to date, nothing to restack")
		return layers, nil
	}
	// The branches below the layers.
	var branches []string
	if merged != nil {
		branches = append(branches, merged.Branch)
	}
	for _, l := range layers[:len(layers)-1] {
		branches = append(branches, l.Branch)
	}
	switch ok, err := r.baseHasPR(ctx, s.Base); {
	case err != nil:
		return nil, err
	case ok:
		branches = append(branches, s.Base)
	}
	history := r.histories(ctx, branches)
	for i, l := range layers {
		var below *layerState
		if i > 0 {
			below = layers[i-1]
		}
		if l.fork, err = r.forkPoint(ctx, s, l, below, merged, trunk, history); err != nil {
			return nil, err
		}
	}
	start, err := r.firstConflict(ctx, s.Base, trunk, layers)
	if err != nil || start < 0 {
		return layers, err
	}
	for i := start; i < len(layers); i++ {
		l, parent, parentName := layers[i], trunk, s.Base
		var below *layerState
		if i > 0 {
			below = layers[i-1]
			parent, parentName = below.new, fmt.Sprintf("#%d (%s)", below.Number, below.Branch)
		}
		if l.fork.reason != "" {
			return nil, fmt.Errorf("#%d (%s): %s. %s", l.Number, l.Branch, l.fork.reason, stackHint)
		}
		if l.new, err = r.restackLayer(ctx, l, parent, parentName); err != nil {
			// Discard the changes of the failed layer, before the next stack is restacked.
			err = errors.Join(err, r.discard(ctx))
			return nil, fmt.Errorf("#%d (%s): %w. %s", l.Number, l.Branch, err, stackHint)
		}
	}
	return layers, r.push(ctx, s, trunk, layers)
}

// openLayers returns the open layers of the stack from the bottom up, the top merged layer below them, if any, and
// the index of the layer that ends the stack, or -1 if none does. Only a merged pull request below the open ones is
// their base. A closed one, or a merged one above them, like after its commits were pushed to the branch below it,
// ends the stack.
func openLayers(s *Stack) (merged *StackLayer, layers []*layerState, end int) {
	for i, l := range s.Layers {
		switch {
		case l.Merged && len(layers) == 0:
			merged = &s.Layers[i]
		case l.Open:
			layers = append(layers, &layerState{StackLayer: l})
		default:
			return merged, layers, i
		}
	}
	return merged, layers, -1
}

// belowName names what the layer was built on.
func belowName(base string, below *layerState, merged *StackLayer) string {
	switch {
	case below != nil:
		return fmt.Sprintf("#%d (%s)", below.Number, below.Branch)
	case merged != nil:
		return fmt.Sprintf("the merged #%d (%s)", merged.Number, merged.Branch)
	default:
		return base
	}
}

// baseHasPR reports whether the base branch has an open pull request. Such
// a base branch may be rewritten, like the branches of a stack.
func (r *restacker) baseHasPR(ctx context.Context, base string) (bool, error) {
	if ok, cached := r.hasPR[base]; cached {
		return ok, nil
	}
	prs, err := r.sc.OpenPullRequests(ctx, base, "")
	if err != nil {
		return false, fmt.Errorf("failed to list the open pull requests of the base branch %q: %w", base, err)
	}
	r.hasPR[base] = len(prs) > 0
	return len(prs) > 0, nil
}

// histories returns the heads the given branches had, as the activity of the repository records
// them. The branches whose activity cannot be read have no history.
func (r *restacker) histories(ctx context.Context, branches []string) map[string]*BranchHistory {
	history := make(map[string]*BranchHistory, len(branches))
	for _, b := range branches {
		h, ok := r.history[b]
		if !ok {
			var err error
			if h, err = r.sc.BranchHistory(ctx, b); err != nil {
				r.Warningf("failed to read the activity of branch %q: %v", b, err)
			}
			r.history[b] = h
		}
		history[b] = h
	}
	return history
}

// forkPoint returns where the own commits of the layer start: the newest merge-base of the layer
// with the heads the branch below it had. For the bottom layer, these are the trunk, the heads of
// the merged pull request below it, if any, the head the trunk had before the push that triggered
// the run, and the heads of the trunk: all of them if it has a pull request of its own, and the ones
// around its force-pushes otherwise. For the others, the head the layer below has, and the heads its
// branch had. The heads that were force-pushed away are fetched by their SHA, as a clone does not
// have them, and the fork point is not trusted if one of them cannot be fetched, except the ones of a
// trunk without a pull request, which are left out.
//
// The activity of a branch records every head it had since it was created, so with it the fork point
// is exact. An activity that does not go back that far is enough when it records no force-push, and
// goes back to a head the layer has. Otherwise, the commits the branch below rewrote cannot be told
// from the own commits of the layer, and the fork point is trusted only if it is the latest head of the
// branch below, so the layer has all of it. In both cases, commits the branch below dropped before the
// recorded activity, if any, stay in the layer. Like `gh stack rebase`, the restack does not replay the
// commits of the branch below into the layer, but it refuses when the branch below no longer has some
// of them in any form, as they may have been moved to the layer, like when a branch is split into a
// stack. Commits the branch below had only locally are the layer's own.
func (r *restacker) forkPoint(ctx context.Context, s *Stack, l, below *layerState, merged *StackLayer, trunk string, history map[string]*BranchHistory) (*fork, error) {
	var (
		f    = &fork{}
		base string   // Merge-base of the bottom layer with the trunk.
		tips []string // Heads the branches below had.
		now  []string // Heads the branches below have now.
		held []string // Latest heads of the branches below, known without their activity.
		skip string   // Head of the branch below, whose patches the replay skips.
		gaps []string // Why the activity of the branches below may miss heads the layer was built on.
		more []string // Heads of the trunk that may not be fetched.
		lost error    // Why heads of the trunk cannot be fetched, other than the remote no longer having them.
		hist = func(branch, head string) {
			h := history[branch]
			if h != nil {
				tips = append(tips, h.Heads...)
			}
			if gap := r.activityGap(ctx, h, branch, head, l.old); gap != "" {
				gaps = append(gaps, gap)
			}
		}
	)
	switch {
	case below != nil:
		tips, skip = append(tips, below.old), below.old
		now, held = append(now, below.old), append(held, below.old)
		// The push that triggered the run may have rewritten the branch below, after the layer was built on it.
		if r.tc.Before != "" && r.tc.Branch == below.Branch && r.tc.Commit == below.old {
			tips, held = append(tips, r.tc.Before), append(held, r.tc.Before)
		}
		hist(below.Branch, below.old)
	default:
		now, held = append(now, trunk), append(held, trunk)
		if merged != nil {
			head, err := r.git(ctx, "rev-parse", "--verify", "--quiet", r.mergedRef(merged)+"^{commit}")
			if err == nil {
				tips, now, held = append(tips, head), append(now, head), append(held, head)
			}
			hist(merged.Branch, head)
		}
		// A trunk without a pull request is expected to only move forward, but the layer may
		// hold commits of the merged pull request below it, that are not in the trunk.
		mb, err := r.git(ctx, "merge-base", trunk, l.old)
		if exit, ok := errors.AsType[*exec.ExitError](err); ok && exit.ExitCode() == 1 {
			return nil, fmt.Errorf("#%d (%s): no commit in common with %s", l.Number, l.Branch, s.Base)
		}
		if err != nil {
			return nil, err
		}
		f.commit, f.upstream, base = mb, trunk, mb
		// The head the trunk had before this run restacked it, as a branch of another stack.
		start := trunk
		if old, ok := r.moved[s.Base]; ok {
			start = old
			tips, held, skip = append(tips, old), append(held, old), old
		}
		// The push that triggered the run may have rewritten the trunk, even one without a pull request.
		if r.tc.Before != "" && r.tc.Branch == s.Base && r.tc.Commit == start {
			tips, held = append(tips, r.tc.Before), append(held, r.tc.Before)
		}
		ok, err := r.baseHasPR(ctx, s.Base)
		if err != nil {
			return nil, err
		}
		if ok {
			// The trunk is the branch of a pull request, that may be rewritten.
			hist(s.Base, trunk)
		} else {
			// A trunk without a pull request is expected to only move forward, but it may have been force-pushed
			// before the push of this run, and the layer may still have commits it dropped.
			var gap string
			if more, gap, lost = r.trunkRewrites(ctx, s.Base); gap != "" {
				gaps = append(gaps, gap)
			}
		}
	}
	fetchErr := errors.Join(r.fetchMissing(ctx, tips), lost)
	tips = append(tips, more...)
	cands, err := r.forkCandidates(ctx, l.old, tips)
	if err != nil {
		return nil, err
	}
	var skipBase string // The merge-base of the layer with the head whose patches the replay skips.
	if skip != "" {
		skipBase, _ = r.git(ctx, "merge-base", skip, l.old)
	}
	for _, c := range cands {
		if c == f.commit {
			continue
		}
		if f.commit != "" {
			if newer, err := r.gitTest(ctx, "merge-base", "--is-ancestor", f.commit, c); err != nil || !newer {
				// A head of the branch below that the trunk does not have wins over the merge-base with the
				// trunk, like when the layer merged the trunk after it was built on the merged pull request.
				if f.commit != base {
					continue
				}
				if older, err := r.gitTest(ctx, "merge-base", "--is-ancestor", c, base); err != nil || older {
					continue
				}
			}
		}
		// Replaying from a head of the branch below also skips the commits it has the patches of.
		f.commit, f.upstream = c, c
		if c == skipBase {
			f.upstream = skip
		}
	}
	name := belowName(s.Base, below, merged)
	if f.commit == "" {
		return nil, fmt.Errorf("#%d (%s): no commit in common with %s", l.Number, l.Branch, name)
	}
	if fetchErr != nil {
		f.reason = fmt.Sprintf("cannot fetch the heads %s had: %v", name, fetchErr)
		return f, nil
	}
	// The layer may also have heads of the branch below that do not contain the fork point, like after it merged an
	// old copy of that branch. Their commits are not the layer's either, so they are checked like the ones up to it.
	if len(cands) > 1 {
		out, err := r.git(ctx, append([]string{"merge-base", "--independent", f.commit}, cands...)...)
		if err != nil {
			return nil, err
		}
		for h := range strings.FieldsSeq(out) {
			if h == f.commit {
				continue
			}
			// The commits of the trunk are never replayed, nor lost.
			if inTrunk, err := r.gitTest(ctx, "merge-base", "--is-ancestor", h, trunk); err != nil {
				return nil, err
			} else if !inTrunk {
				f.others = append(f.others, h)
			}
		}
	}
	// The branch below dropped these commits, or they were moved to the layer. Git cannot tell which.
	var dropped []string
	for _, h := range append([]string{f.commit}, f.others...) {
		d, err := r.dropped(ctx, h, now, trunk)
		if err != nil {
			return nil, err
		}
		for _, c := range d {
			if !slices.Contains(dropped, c) {
				dropped = append(dropped, c)
			}
		}
	}
	if len(dropped) > 0 {
		f.reason = fmt.Sprintf("it has commits that %s no longer has, which a restack would drop: %s", name, strings.Join(dropped, ", "))
		return f, nil
	}
	if len(gaps) > 0 {
		gap := strings.Join(gaps, "; ")
		if !slices.Contains(held, f.commit) {
			f.reason = fmt.Sprintf("%s. It is not built on the latest head of %s, so its commits cannot be told from the ones %s had", gap, name, name)
			return f, nil
		}
		r.Warningf("#%d (%s): %s. It is built on the latest head of %s, so its own commits start there, and the commits %s dropped before, if any, stay in it",
			l.Number, l.Branch, gap, name, name)
	}
	return f, nil
}

// trunkRewrites returns the heads the trunk had around its force-pushes, and fetches the ones the clone does not
// have. As a trunk without a pull request is expected to only move forward, heads the remote no longer has are left
// out, and so are all of them if the activity is not available (404). If reading the activity fails otherwise,
// it returns why, as a gap in the history of the trunk. If fetching the heads fails otherwise, like on a network
// error, it returns the error, as the heads it cannot fetch may hide the commits the trunk dropped.
func (r *restacker) trunkRewrites(ctx context.Context, branch string) (heads []string, gap string, _ error) {
	// Not cached for the run: the trunk may be force-pushed while the stacks on it are restacked.
	heads, err := r.sc.ForcePushes(ctx, branch)
	switch {
	case err != nil:
		r.Warningf("failed to read the force-pushes of branch %q: %v", branch, err)
		if !errors.Is(err, github.ErrNotFound) {
			return nil, fmt.Sprintf("the force-pushes of branch %q cannot be read", branch), nil
		}
	default:
		if err := r.fetchMissing(ctx, heads); err != nil {
			if !notOurRef(err) {
				return heads, "", err
			}
			r.Warningf("failed to fetch some of the heads branch %q was force-pushed from: %v", branch, err)
		}
	}
	return heads, "", nil
}

// notOurRef reports whether each failed fetch of fetchMissing is of a commit the remote does not have.
func notOurRef(err error) bool {
	errs := []error{err}
	if j, ok := err.(interface{ Unwrap() []error }); ok {
		errs = j.Unwrap()
	}
	return !slices.ContainsFunc(errs, func(e error) bool { return !strings.Contains(e.Error(), "not our ref") })
}

// forkCandidates returns the newest commits of the layer that one of the heads has, in a single walk of the
// history, or the head of the layer if one of the heads has all of it. Heads the repository does not have,
// like the ones that cannot be fetched, and heads with a history unrelated to the layer's, are ignored.
func (r *restacker) forkCandidates(ctx context.Context, layer string, heads []string) ([]string, error) {
	if len(heads) == 0 {
		return nil, nil
	}
	var in strings.Builder
	for _, h := range heads {
		// "--not" does not apply to the revisions read from the standard input.
		fmt.Fprintf(&in, "^%s\n", h)
	}
	out, err := r.gitInput(ctx, strings.NewReader(in.String()), "rev-list", "--boundary", "--ignore-missing", layer, "--stdin")
	if err != nil {
		return nil, err
	}
	if len(bytes.TrimSpace(out)) == 0 {
		return []string{layer}, nil
	}
	var cands []string
	// The boundary commits are the ones the heads have, whose children only the layer has.
	for l := range strings.SplitSeq(string(out), "\n") {
		if c, ok := strings.CutPrefix(l, "-"); ok {
			cands = append(cands, c)
		}
	}
	return cands, nil
}

// activityGap returns why the activity of a branch below the layer may miss the heads the layer was built
// on, or an empty string if it has them all: it goes back to the creation of the branch, or the branch only
// moved forward since a head the layer has.
func (r *restacker) activityGap(ctx context.Context, h *BranchHistory, branch, head, layer string) string {
	switch {
	case h == nil:
		return fmt.Sprintf("the activity of branch %q cannot be read", branch)
	case h.Created:
		return ""
	case h.Rewritten:
		return fmt.Sprintf("the activity of branch %q does not go back to its creation, and has force-pushes", branch)
	case len(h.Heads) > 0 && head != "":
		mb, err := r.git(ctx, "merge-base", head, layer)
		if err != nil {
			break
		}
		// The layer has the oldest head recorded, and the branch only moved forward since.
		if ok, err := r.gitTest(ctx, "merge-base", "--is-ancestor", h.Heads[len(h.Heads)-1], mb); err == nil && ok {
			return ""
		}
	}
	return fmt.Sprintf("the activity of branch %q does not go back to the head the layer was built on", branch)
}

// fetchMissing fetches the given commits that the repository does not have, like the heads a branch
// had before it was force-pushed, which GitHub serves by their SHA.
func (r *restacker) fetchMissing(ctx context.Context, commits []string) error {
	if len(commits) == 0 {
		return nil
	}
	out, err := r.gitInput(ctx, strings.NewReader(strings.Join(commits, "\n")+"\n"), "cat-file", "--batch-check=%(objectname)")
	if err != nil {
		return err
	}
	var missing []string
	for l := range strings.SplitSeq(string(out), "\n") {
		if c, ok := strings.CutSuffix(l, " missing"); ok && !slices.Contains(missing, c) {
			missing = append(missing, c)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	// A commit the remote does not have fails the fetch of all of them, so they are fetched one by one then.
	// The commits come from the API, and must not be read as options.
	args := []string{"fetch", "--quiet", "--no-tags", "--no-recurse-submodules", r.remote, "--"}
	if _, err = r.git(ctx, append(args, missing...)...); err == nil || len(missing) == 1 {
		return err
	}
	var errs []error
	for _, c := range missing {
		if _, err := r.git(ctx, append(args, c)...); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// dropped returns the commits up to the fork point that none of the given heads has, nor a counterpart
// of: a commit with the same patch, like after a rebase, or with the same author, author date, subject and
// files, like after an amend, or the same contents of the files it changes, like after a squash. The commits of the action
// and the changes of atlas.sum are left out, as each restack rewrites them.
func (r *restacker) dropped(ctx context.Context, fork string, heads []string, trunk string) ([]string, error) {
	// The commits the trunk has are not lost, even when the branch below no longer has them. A NUL separates the subject,
	// which may be empty, and lose its space to the trimmed output. An amend keeps the author, the author date and the
	// subject, the key that follows the hash.
	format := "--format=%H %ae %at%x00%s"
	out, err := r.git(ctx, append([]string{"log", "--no-show-signature", "--no-merges", format, fork, "--not", trunk}, heads...)...)
	if err != nil || out == "" {
		return nil, err
	}
	// Commits whose patch is on the other side: the ones up to the fork point that a head has, like after a rebase, and
	// the ones of the heads that the fork point has, like the replays of a rebase.
	twins := make(map[string]bool)
	for _, h := range heads {
		c, err := r.git(ctx, "log", "--no-show-signature", "--no-merges", "--cherry-mark", "--format=%m%H", fork+"..."+h)
		if err != nil {
			return nil, err
		}
		for l := range strings.SplitSeq(c, "\n") {
			if sha, ok := strings.CutPrefix(l, "="); ok {
				twins[sha] = true
			}
		}
	}
	s, err := r.git(ctx, append(append([]string{"log", "--no-show-signature", "--no-merges", format}, heads...), "--not", fork)...)
	if err != nil {
		return nil, err
	}
	// Commits the heads have since the fork point, by their keys. A replayed commit stands in for its own original only.
	amends := make(map[string][]string)
	for l := range strings.SplitSeq(s, "\n") {
		if c, k, ok := strings.Cut(l, " "); ok && !twins[c] {
			amends[k] = append(amends[k], c)
		}
	}
	// Commits with the same key, like after `git rebase --reset-author-date`, cannot be told apart by an amend: each
	// of them is kept only by its patch, or by its files.
	same := make(map[string]int)
	for l := range strings.SplitSeq(out, "\n") {
		_, k, _ := strings.Cut(l, " ")
		if same[k]++; same[k] > 1 {
			delete(amends, k)
		}
	}
	var lost []string
	for l := range strings.SplitSeq(out, "\n") {
		c, k, _ := strings.Cut(l, " ")
		_, subject, _ := strings.Cut(k, "\x00")
		if twins[c] {
			continue
		}
		// Each restack makes the commits of the action again, unless someone added changes of their own to one.
		if subject == r.message {
			if ok, err := r.actionCommit(ctx, c); err != nil {
				return nil, err
			} else if ok {
				continue
			}
		}
		files, err := r.changedFiles(ctx, c)
		if err != nil {
			return nil, err
		}
		// An amend keeps the key and the files, but may add files, like a test asked for in a review, and move the
		// migration files to other versions. Another commit with the same subject and files, like a second "Update
		// README.md", is not the same change.
		amended := false
		for i, h := range amends[k] {
			hfiles, err := r.changedFiles(ctx, h)
			if err != nil {
				return nil, err
			}
			hu := r.unversioned(hfiles)
			if amended = !slices.ContainsFunc(r.unversioned(files), func(f string) bool { return !slices.Contains(hu, f) }); amended {
				// A commit of the heads stands in for one commit only.
				amends[k] = slices.Delete(amends[k], i, i+1)
				break
			}
		}
		if amended {
			continue
		}
		// Whether a head has the files the commit changes as they are at the fork point.
		kept := len(files) == 0
		for i := 0; !kept && i < len(heads); i++ {
			if kept, err = r.kept(ctx, fork, heads[i], files); err != nil {
				return nil, err
			}
		}
		if !kept {
			lost = append(lost, fmt.Sprintf("%s (%s)", short(c), subject))
		}
	}
	return lost, nil
}

// kept reports whether the head has the files as they are at the fork point. The migration files may have other
// versions in the head, like after a restack, or a squash that moved them on top.
func (r *restacker) kept(ctx context.Context, fork, head string, files []string) (bool, error) {
	fb, err := r.blobs(ctx, fork)
	if err != nil {
		return false, err
	}
	hb, err := r.blobs(ctx, head)
	if err != nil {
		return false, err
	}
	// The blobs of the migration files with the given name, whatever their versions.
	named := func(blobs map[string]string, name string) []string {
		var bs []string
		for n, b := range blobs {
			if r.unversioned([]string{path.Join(r.rel, n)})[0] == name {
				bs = append(bs, b)
			}
		}
		slices.Sort(bs)
		return bs
	}
	var specs []string
	for _, f := range files {
		if !r.migrationFile(f) {
			specs = append(specs, ":(top,literal)"+f)
			continue
		}
		if name := r.unversioned([]string{f})[0]; !slices.Equal(named(fb, name), named(hb, name)) {
			return false, nil
		}
	}
	if len(specs) == 0 {
		return true, nil
	}
	return r.gitTest(ctx, append([]string{"diff-tree", "-r", "--quiet", fork, head, "--"}, specs...)...)
}

// changedFiles returns the files the commit changes, other than atlas.sum.
func (r *restacker) changedFiles(ctx context.Context, c string) ([]string, error) {
	b, err := r.gitRaw(ctx, "diff-tree", "--no-commit-id", "--name-only", "-r", "-z", "--no-renames", "--root", c)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(splitNUL(b), func(f string) bool { return f == r.sumPath() }), nil
}

// unversioned returns the sorted files, with the versions of the migration files left out.
func (r *restacker) unversioned(files []string) []string {
	s := make([]string, len(files))
	for i, f := range files {
		if s[i] = f; path.Dir(f) == r.rel && path.Ext(f) == ".sql" {
			_, name, _ := strings.Cut(path.Base(f), "_")
			s[i] = path.Join(r.rel, "_"+name)
		}
	}
	slices.Sort(s)
	return s
}

// splitNUL splits the NUL-terminated output of a git command.
func splitNUL(b []byte) []string {
	return strings.FieldsFunc(string(b), func(r rune) bool { return r == 0 })
}

// firstConflict returns the index of the lowest layer whose migration directory does not
// extend the directory of the layer below it (or of the trunk), or -1 if there is none.
// A layer whose directory only lags behind the layer below it, because the trunk moved,
// conflicts only if a layer at or above it adds migrations of its own. Otherwise, GitHub
// can rebase the stack without conflicts, and the action leaves it to GitHub.
func (r *restacker) firstConflict(ctx context.Context, base, trunk string, layers []*layerState) (int, error) {
	first := -1
	for i, l := range layers {
		parent, parentName := trunk, base
		if i > 0 {
			parent, parentName = layers[i-1].old, fmt.Sprintf("#%d (%s)", layers[i-1].Number, layers[i-1].Branch)
		}
		ok, err := r.upToDate(ctx, parent, l)
		if err != nil {
			return 0, err
		}
		if !ok && first < 0 {
			r.Infof("#%d (%s): migrations conflict with %s", l.Number, l.Branch, parentName)
			first = i
		}
		if !ok {
			// The branch below did not only move forward since the layer was built on it, like a branch of another stack
			// that was restacked, or a layer below that was amended. The layer has the migrations it had, under their old
			// versions or contents, also above a layer that only lags behind the one below it.
			switch forward, err := r.gitTest(ctx, "merge-base", "--is-ancestor", l.fork.commit, parent); {
			case err != nil:
				return 0, err
			case !forward:
				if i != first {
					r.Infof("#%d (%s): migrations conflict with %s", l.Number, l.Branch, parentName)
				}
				return first, nil
			}
		}
		if first >= 0 {
			// Whether the own commits of the layer change its migrations.
			same, err := r.gitTest(ctx, "diff-tree", "-r", "--quiet", l.fork.commit, l.old, "--", r.sqlSpec(), r.sumSpec())
			if err != nil {
				return 0, err
			}
			if !same {
				return first, nil
			}
		}
	}
	if first >= 0 {
		r.Infof("No pull request at or above #%d adds migrations, GitHub can rebase the stack without conflicts", layers[first].Number)
	} else {
		r.Infof("Migrations of all the pull requests are up to date, nothing to restack")
	}
	return -1, nil
}

// allOnTop reports whether the migrations of each layer are on top of the ones of the layer below
// it, or of the trunk, with the same hashes. Then firstConflict finds no conflict either.
func (r *restacker) allOnTop(ctx context.Context, trunk string, merged *StackLayer, layers []*layerState) (bool, error) {
	parent := trunk
	for i, l := range layers {
		ps, err := r.sumAt(ctx, parent)
		if err != nil {
			return false, err
		}
		cs, err := r.sumAt(ctx, l.old)
		if err != nil {
			return false, err
		}
		if !r.onTop(ps, cs, true) {
			return false, nil
		}
		if ok, err := r.orderedAt(ctx, parent, l.old); err != nil || !ok {
			return false, err
		}
		// Only the trunk is known to move forward without the history. The layer must have the head of the branch below,
		// which may have been rewritten since the layer was built on it.
		if i > 0 {
			if linear, err := r.gitTest(ctx, "merge-base", "--is-ancestor", parent, l.old); err != nil || !linear {
				return false, err
			}
		}
		mb, err := r.git(ctx, "merge-base", parent, l.old)
		if err != nil {
			return false, nil
		}
		if stale, err := r.stale(ctx, mb, parent, l.old, ps, cs); err != nil || stale {
			return false, err
		}
		if i == 0 && merged != nil {
			// The trunk may have only a copy of the merged pull request below, like after a squash merge, without the
			// migrations its head removed. Only the files on top of the trunk are compared with the ones it was built on.
			mb, err := r.git(ctx, "merge-base", r.mergedRef(merged), l.old)
			if err != nil {
				return false, nil
			}
			if stale, err := r.stale(ctx, mb, mb, l.old, ps, cs); err != nil || stale {
				return false, err
			}
		}
		parent = l.old
	}
	return true, nil
}

// upToDate reports whether the migrations of the layer are on top of the ones of the parent commit:
// its atlas.sum starts with all the files of the parent's, and the files it adds have later versions.
// Atlas chains the hashes of the files, so a layer that edits a migration file of the parent has other
// hashes for the files from it on. Such a layer is up to date, as long as the migrations of the parent
// did not change since the layer was built on it.
func (r *restacker) upToDate(ctx context.Context, parent string, l *layerState) (bool, error) {
	ps, err := r.sumAt(ctx, parent)
	if err != nil {
		return false, err
	}
	cs, err := r.sumAt(ctx, l.old)
	if err != nil {
		return false, err
	}
	if ok, err := r.orderedAt(ctx, parent, l.old); err != nil || !ok {
		return false, err
	}
	switch {
	case !r.onTop(ps, cs, false):
		return false, nil
	case r.onTop(ps, cs, true):
		stale, err := r.stale(ctx, l.fork.commit, parent, l.old, ps, cs)
		return !stale, err
	default:
		return r.gitTest(ctx, "diff-tree", "-r", "--quiet", l.fork.commit, parent, "--", r.sqlSpec(), r.sumSpec())
	}
}

// onTop reports whether the hash file c starts with all the files of p, with the same hashes
// if requested. The callers check the versions of the files c adds with ordered.
func (r *restacker) onTop(p, c migrate.HashFile, hashes bool) bool {
	if len(p) > len(c) {
		return false
	}
	for i := range p {
		if p[i].N != c[i].N || hashes && p[i].H != c[i].H {
			return false
		}
	}
	return true
}

// stale reports whether the parent changed migrations since the commit the layer (head c) was built on, in a way its
// sums do not show: the layer has files on top of the ones of the parent that the commit it was built on already had,
// like when the parent removed its last migrations since; or the parent added or removed a file that the layer did not,
// like a file atlas.sum leaves out, whose name Atlas still chains into the hashes of the files after it.
func (r *restacker) stale(ctx context.Context, base, parent, c string, ps, cs migrate.HashFile) (bool, error) {
	bs, err := r.sumAt(ctx, base)
	if err != nil {
		return false, err
	}
	if slices.ContainsFunc(cs[len(ps):], func(f struct{ N, H string }) bool {
		return slices.ContainsFunc(bs, func(b struct{ N, H string }) bool { return b.N == f.N })
	}) {
		return true, nil
	}
	out, err := r.gitRaw(ctx, "diff-tree", "-r", "--name-status", "-z", "--no-renames", base, parent, "--", r.sqlSpec())
	if err != nil {
		return false, err
	}
	for _, ch := range changes(out) {
		if ch.status == "A" || ch.status == "D" {
			has, err := r.gitTest(ctx, "rev-parse", "--quiet", "--verify", c+":"+ch.to)
			if err != nil {
				return false, err
			}
			if has != (ch.status == "A") {
				return true, nil
			}
		}
	}
	return false, nil
}

// fileVersion returns the version of a migration file in the Atlas format.
func fileVersion(name string) string {
	return migrate.NewLocalFile(name, nil).Version()
}

// sumAt returns the atlas.sum of the migration directory at the given commit, or nil if it has none.
func (r *restacker) sumAt(ctx context.Context, c string) (migrate.HashFile, error) {
	name := r.sumPath()
	ok, err := r.gitTest(ctx, "rev-parse", "--quiet", "--verify", c+":"+name)
	if err != nil || !ok {
		return nil, err
	}
	return r.hashFileFrom(ctx, c, name)
}

// restackLayer replays the own commits of the layer onto the parent commit, and moves its
// own migration files on top of the parent's ones. It returns the new head of the layer.
func (r *restacker) restackLayer(ctx context.Context, l *layerState, parent, parentName string) (string, error) {
	// The rebase skips the commits its upstream has, but not the ones of the commit it replays onto.
	// An upstream that merges both also skips the commits the parent has, like the ones of the trunk
	// that the layer merged, which the trunk may have reverted since.
	args := []string{"commit-tree", "-p", l.fork.upstream}
	for _, h := range l.fork.others {
		args = append(args, "-p", h)
	}
	upstream, err := r.git(ctx, append(args, "-p", parent, "-m", "upstream", parent+"^{tree}")...)
	if err != nil {
		return "", err
	}
	if err := r.checkMerges(ctx, upstream, l); err != nil {
		return "", err
	}
	commits, err := r.git(ctx, "rev-list", "--count", "--no-merges", upstream+".."+l.old)
	if err != nil {
		return "", err
	}
	r.Infof("#%d (%s): replaying %s commit(s) onto %s (%s)", l.Number, l.Branch, commits, parentName, short(parent))
	// The configuration of the machine must not keep the merge commits, or move the local branches.
	if _, err := r.git(ctx, "-c", "merge."+sumMergeDriver+".name=atlas-action", "-c", "merge."+sumMergeDriver+".driver=true",
		"-c", "rebase.rebaseMerges=false", "-c", "rebase.updateRefs=false",
		"rebase", "--quiet", "--onto", parent, upstream, l.old); err != nil {
		out, _ := r.gitRaw(ctx, "diff-files", "--name-only", "-z", "--diff-filter=U")
		if _, aerr := r.git(ctx, "rebase", "--abort"); aerr != nil {
			// Do not leave the rebase in progress for the next stack.
			_, qerr := r.git(ctx, "rebase", "--quit")
			return "", errors.Join(fmt.Errorf("failed to replay its commits onto %s: %w", parentName, err), aerr, qerr)
		}
		if files := splitNUL(out); len(files) > 0 {
			msg := fmt.Sprintf("conflicts with %s in %s", parentName, strings.Join(files, ", "))
			if slices.ContainsFunc(files, func(f string) bool { return path.Base(f) == migrate.HashFileName && f != r.sumPath() }) {
				msg += fmt.Sprintf(". Restacks resolve only %s, and not the %s files of other migration directories", r.sumPath(), migrate.HashFileName)
			}
			return "", errors.New(msg)
		}
		return "", fmt.Errorf("failed to replay its commits onto %s: %w", parentName, err)
	}
	if err := r.Atlas.MigrateHash(ctx, &atlasexec.MigrateHashParams{DirURL: r.dirURL}); err != nil {
		return "", fmt.Errorf("failed to run `atlas migrate hash`: %w", err)
	}
	ps, err := r.sumAt(ctx, parent)
	if err != nil {
		return "", err
	}
	cs, err := r.sumFile()
	if err != nil {
		return "", err
	}
	pnames, err := r.names(ctx, parent)
	if err != nil {
		return "", err
	}
	cnames, err := r.names(ctx, "HEAD")
	if err != nil {
		return "", err
	}
	// A new database starts from the last checkpoint, which holds the schema of the migrations before it. A checkpoint
	// the layer adds lacks the migrations the parent got since the layer was built, wherever it is placed.
	for _, n := range cnames {
		if !r.atlas || slices.Contains(pnames, n) {
			continue
		}
		b, err := os.ReadFile(filepath.Join(r.abs, n))
		if err != nil {
			return "", err
		}
		// Atlas reads the directive also with CRLF line endings.
		if migrate.NewLocalFile(n, bytes.ReplaceAll(b, []byte("\r\n"), []byte("\n"))).IsCheckpoint() {
			return "", fmt.Errorf("it adds the checkpoint %s, which must be recreated on top of the migrations of %s", n, parentName)
		}
	}
	if err := r.copies(ctx, l, parent, parentName, cs); err != nil {
		return "", err
	}
	if !r.onTop(ps, cs, true) || !r.ordered(pnames, cnames) {
		if !r.atlas {
			return "", fmt.Errorf("its migrations must be moved on top of the ones of %s, which `atlas migrate rebase` supports only for the %q format", parentName, formatAtlas)
		}
		own, err := r.ownFiles(ctx, parent, parentName, ps)
		if err != nil {
			return "", err
		}
		if err := r.waitClock(ctx, pnames, parentName); err != nil {
			return "", err
		}
		files, err := r.renameDuplicates(ctx, own, cnames)
		if err != nil {
			return "", err
		}
		if err := r.Atlas.MigrateRebase(ctx, &atlasexec.MigrateRebaseParams{DirURL: r.dirURL, Files: files}); err != nil {
			return "", fmt.Errorf("failed to rebase migrations: %w", err)
		}
		if cs, err = r.sumFile(); err != nil {
			return "", err
		}
		// The renames are not staged yet: the names are read from the working tree.
		wnames, err := r.dirNames()
		if err != nil {
			return "", err
		}
		if !r.onTop(ps, cs, true) || !r.ordered(pnames, wnames) {
			return "", fmt.Errorf("its migrations are not on top of the ones of %s after `atlas migrate rebase`", parentName)
		}
		moved := slices.Clone(own)
		// The files keep their order, after the ones of the parent.
		if added := cs[len(ps):]; len(added) == len(own) {
			for i := range moved {
				moved[i] = fmt.Sprintf("%s to %s", own[i], added[i].N)
			}
		}
		r.Infof("#%d (%s): renamed %s, to place them on top of %s", l.Number, l.Branch, strings.Join(moved, ", "), parentName)
	}
	// A new name may match .gitignore, while atlas.sum lists it.
	if _, err := r.git(ctx, "add", "--all", "--force", "--", r.sqlSpec(), r.sumSpec()); err != nil {
		return "", fmt.Errorf("failed to stage changes: %w", err)
	}
	switch same, err := r.gitTest(ctx, "diff-index", "--cached", "--quiet", "HEAD", "--"); {
	case err != nil:
		return "", err
	case same:
	default:
		head, err := r.git(ctx, "rev-parse", "HEAD")
		if err != nil {
			return "", err
		}
		args := []string{"commit", "--quiet", "--message", r.message}
		// Amend the commit of an earlier run, so each layer keeps a single commit of the action.
		if subject, err := r.git(ctx, "log", "--no-show-signature", "--max-count=1", "--format=%s", "HEAD"); err == nil && subject == r.message && head != parent {
			args = []string{"commit", "--quiet", "--amend", "--no-edit"}
		}
		if _, err := r.git(ctx, args...); err != nil {
			return "", fmt.Errorf("failed to commit changes: %w", err)
		}
	}
	if err := r.checkoutSum(ctx); err != nil {
		return "", err
	}
	return r.git(ctx, "rev-parse", "HEAD")
}

// checkoutSum reports an error if the atlas.sum of HEAD does not match the migration files as a checkout of HEAD writes
// them, which `atlas migrate validate` checks on a clone. Git attributes, like line endings or filters, may write other
// bytes than the ones Atlas hashed in the clone of the run.
func (r *restacker) checkoutSum(ctx context.Context) error {
	tmp, err := os.MkdirTemp("", "atlas-restack-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	out, err := r.gitRaw(ctx, "ls-files", "-z", "--", r.sqlSpec(), r.sumSpec())
	if err != nil {
		return err
	}
	// The paths are relative to the working directory, and checked out under the prefix by their paths in the repository.
	// A fresh clone does not have the line-ending settings of the machine of the run.
	noEOL := []string{"-c", "core.autocrlf=false", "-c", "core.eol=lf"}
	if _, err := r.gitInput(ctx, bytes.NewReader(out), append(noEOL, "checkout-index", "-z", "--stdin", "--ignore-skip-worktree-bits",
		"--prefix="+tmp+string(filepath.Separator))...); err != nil {
		return err
	}
	dir := filepath.Join(tmp, filepath.FromSlash(r.rel))
	top, err := r.git(ctx, "rev-parse", "--show-toplevel")
	if err != nil {
		return err
	}
	if t, err := filepath.EvalSymlinks(top); err == nil {
		top = t
	}
	// A symbolic link to a file outside of the directory does not resolve in the checkout. Write the file it links to
	// as a checkout writes it, or as the working tree has it if git does not track it. The working tree has the links
	// of HEAD, and resolves a chain of links, or a link to a directory, as a clone does.
	err = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.Type()&fs.ModeSymlink == 0 {
			return err
		}
		if _, err := os.Stat(p); err == nil {
			return nil
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		var (
			b       []byte
			tracked bool
			link    = filepath.Join(r.abs, rel)
		)
		if t, err := filepath.EvalSymlinks(link); err == nil {
			if rt, err := filepath.Rel(top, t); err == nil && filepath.IsLocal(rt) {
				b, err = r.gitRaw(ctx, append(noEOL, "cat-file", "--filters", "HEAD:"+filepath.ToSlash(rt))...)
				tracked = err == nil
			}
		}
		if !tracked {
			if b, err = os.ReadFile(link); err != nil {
				return err
			}
		}
		if err := os.Remove(p); err != nil {
			return err
		}
		return os.WriteFile(p, b, 0o644)
	})
	if err != nil {
		return err
	}
	want, err := os.ReadFile(filepath.Join(dir, migrate.HashFileName))
	if err != nil {
		return err
	}
	u, err := url.Parse(r.dirURL)
	if err != nil {
		return err
	}
	u.Host, u.Path = "", filepath.ToSlash(dir)
	if err := r.Atlas.MigrateHash(ctx, &atlasexec.MigrateHashParams{DirURL: u.String()}); err != nil {
		return fmt.Errorf("failed to run `atlas migrate hash` on a checkout: %w", err)
	}
	got, err := os.ReadFile(filepath.Join(dir, migrate.HashFileName))
	if err != nil {
		return err
	}
	if !bytes.Equal(bytes.ReplaceAll(want, []byte("\r\n"), []byte("\n")), got) {
		return fmt.Errorf("its %s would not match the migration files of a checkout, which git attributes like line endings change", migrate.HashFileName)
	}
	return nil
}

// renameDuplicates gives the own files that have the version of another file a temporary version,
// as Atlas cannot read a directory with two files of the same version, and returns the new names of
// the own files. `atlas migrate rebase` then moves them on top, like the others.
func (r *restacker) renameDuplicates(ctx context.Context, own, names []string) ([]string, error) {
	files := slices.Clone(own)
	// Files per version, of all the migration files of the directory, including the ones excluded from atlas.sum.
	count := make(map[string]int, len(names))
	for _, name := range names {
		count[fileVersion(name)]++
	}
	renamed := false
	for i, name := range own {
		v := fileVersion(name)
		if count[v] < 2 {
			continue
		}
		next := v + "0"
		for count[next] > 0 {
			next += "0"
		}
		count[v]--
		count[next]++
		files[i] = next + strings.TrimPrefix(name, v)
		if err := os.Rename(filepath.Join(r.abs, name), filepath.Join(r.abs, files[i])); err != nil {
			return nil, err
		}
		renamed = true
	}
	if renamed {
		if err := r.Atlas.MigrateHash(ctx, &atlasexec.MigrateHashParams{DirURL: r.dirURL}); err != nil {
			return nil, fmt.Errorf("failed to run `atlas migrate hash`: %w", err)
		}
	}
	return files, nil
}

// checkMerges fails if a merge commit that the restack replays has changes of its own, as
// a rebase drops merge commits, and replays only the commits they merged.
func (r *restacker) checkMerges(ctx context.Context, upstream string, l *layerState) error {
	out, err := r.git(ctx, "rev-list", "--merges", "--parents", upstream+".."+l.old)
	if err != nil {
		return err
	}
	for line := range strings.SplitSeq(out, "\n") {
		m, parents, _ := strings.Cut(line, " ")
		if m == "" {
			continue
		}
		// Git cannot merge the parents of an octopus merge again, to find its own changes.
		if n := len(strings.Fields(parents)); n > 2 {
			return fmt.Errorf("merge commit %s merges %d commits, and a restack drops it without checking it for changes of its own", short(m), n)
		}
		// The changes of a merge commit, compared with merging its parents again. Exact renames of migration files, like
		// the ones of the action's rebase of a pull request that is not stacked, are left out: the restack moves them again.
		b, err := r.gitRaw(ctx, "show", "--no-show-signature", "--no-relative", "--remerge-diff", "--format=", "--name-status", "-M100%", "-z", m)
		if err != nil {
			return fmt.Errorf("failed to check merge commit %s, which a restack drops (git 2.36 or later is required): %w", short(m), err)
		}
		var files []string
		for _, c := range changes(b) {
			if r.migrationRename(c) {
				// A file of the merged branch, like a migration of the trunk, is not the layer's to rename.
				if merged, err := r.gitTest(ctx, "rev-parse", "--verify", "--quiet", m+"^2:"+c.from); err != nil {
					return err
				} else if !merged {
					continue
				}
			}
			if c.to != r.sumPath() {
				files = append(files, c.to)
			}
		}
		if len(files) > 0 {
			return fmt.Errorf("merge commit %s has changes of its own in %s, which a restack drops", short(m), strings.Join(files, ", "))
		}
	}
	return nil
}

// ownFiles returns the migration files the layer adds on top of the parent, and fails if
// the layer edits or removes the parent's migration files, as these cannot be fixed by
// moving the layer's files.
func (r *restacker) ownFiles(ctx context.Context, parent, parentName string, ps migrate.HashFile) ([]string, error) {
	ptree, err := r.blobs(ctx, parent)
	if err != nil {
		return nil, err
	}
	ctree, err := r.blobs(ctx, "HEAD")
	if err != nil {
		return nil, err
	}
	var own, edited, removed []string
	for _, f := range ps {
		switch b, ok := ctree[f.N]; {
		case !ok:
			removed = append(removed, f.N)
		case b != ptree[f.N]:
			edited = append(edited, f.N)
		}
	}
	// Including the files excluded from atlas.sum, as their versions still sort them.
	for name := range ctree {
		if _, ok := ptree[name]; !ok && path.Ext(name) == ".sql" {
			own = append(own, name)
		}
	}
	switch {
	case len(edited) > 0:
		return nil, fmt.Errorf("it edits migration files of %s: %s", parentName, strings.Join(edited, ", "))
	case len(removed) > 0:
		return nil, fmt.Errorf("it removes migration files of %s: %s", parentName, strings.Join(removed, ", "))
	case len(own) == 0:
		return nil, fmt.Errorf("its migration directory does not extend the one of %s", parentName)
	}
	slices.Sort(own)
	return own, nil
}

// copies fails if the replay gave the layer a copy of a migration file of the parent, including the ones atlas.sum
// leaves out, which Atlas still runs. A layer may have copies of its own, like a migration it adds again: a file is a
// copy if the layer has more files with its contents than before. Empty files do nothing, and are not copies. In other
// formats, only the files of atlas.sum (cs) are compared, as files that do not run up may have the same contents, like
// the down files of golang-migrate.
func (r *restacker) copies(ctx context.Context, l *layerState, parent, parentName string, cs migrate.HashFile) error {
	ptree, err := r.blobs(ctx, parent)
	if err != nil {
		return err
	}
	ctree, err := r.blobs(ctx, "HEAD")
	if err != nil {
		return err
	}
	otree, err := r.blobs(ctx, l.old)
	if err != nil {
		return err
	}
	count := func(tree map[string]string, blob string) (n int) {
		for _, b := range tree {
			if b == blob {
				n++
			}
		}
		return n
	}
	if !r.atlas {
		for _, tree := range []map[string]string{ptree, ctree, otree} {
			maps.DeleteFunc(tree, func(name, _ string) bool {
				return !slices.ContainsFunc(cs, func(f struct{ N, H string }) bool { return f.N == name })
			})
		}
	}
	var dups []string
	for name, b := range ctree {
		if _, ok := ptree[name]; ok || path.Ext(name) != ".sql" || count(ctree, b) <= count(otree, b) {
			continue
		}
		if fi, err := os.Stat(filepath.Join(r.abs, name)); err == nil && fi.Size() == 0 {
			continue
		}
		for _, n := range slices.Sorted(maps.Keys(ptree)) {
			if ptree[n] == b && path.Ext(n) == ".sql" {
				dups = append(dups, fmt.Sprintf("%s (same as %s)", name, n))
				break
			}
		}
	}
	if len(dups) > 0 {
		slices.Sort(dups)
		return fmt.Errorf("it has copies of migration files of %s: %s", parentName, strings.Join(dups, ", "))
	}
	return nil
}

// blobs returns the blob of each file in the migration directory at the given commit.
func (r *restacker) blobs(ctx context.Context, c string) (map[string]string, error) {
	args := []string{"ls-tree", "-z", "--full-tree", c}
	if r.rel != "." {
		args = append(args, "--", r.rel+"/")
	}
	out, err := r.gitRaw(ctx, args...)
	if err != nil {
		return nil, err
	}
	blobs := make(map[string]string)
	for e := range bytes.SplitSeq(out, []byte{0}) {
		// <mode> SP <type> SP <object> TAB <file>
		meta, name, ok := strings.Cut(string(e), "\t")
		if f := strings.Fields(meta); ok && len(f) == 3 && f[1] == "blob" {
			blobs[path.Base(name)] = f[2]
		}
	}
	return blobs, nil
}

// waitClock waits for the clock to pass the latest migration version of the parent, because
// `atlas migrate rebase` versions the files it moves from the current time. The versions it
// writes for many files run ahead of the clock, and may overflow their fields, like
// 20261123222860, but they still sort after the versions of earlier times.
func (r *restacker) waitClock(ctx context.Context, pnames []string, parentName string) error {
	if len(pnames) == 0 {
		return nil
	}
	latest := slices.Max(pnames)
	// Versions that are not timestamps are not waited for. The files may then not end up on top.
	v := fileVersion(latest)
	if len(v) != len(versionLayout) || strings.Trim(v, "0123456789") != "" {
		return nil
	}
	if v >= time.Now().UTC().Add(maxClockWait).Format(versionLayout) {
		return fmt.Errorf("the latest migration of %s, %s, is versioned more than %s ahead of the clock", parentName, latest, maxClockWait)
	}
	if v < time.Now().UTC().Format(versionLayout) {
		return nil
	}
	r.Infof("Waiting for the clock to pass the latest migration version of %s, %s", parentName, v)
	for v >= time.Now().UTC().Format(versionLayout) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
	return nil
}

// sumFile reads the atlas.sum of the migration directory in the working tree.
func (r *restacker) sumFile() (migrate.HashFile, error) {
	b, err := os.ReadFile(filepath.Join(r.abs, migrate.HashFileName))
	if err != nil {
		return nil, err
	}
	var hf migrate.HashFile
	if err := hf.UnmarshalText(b); err != nil {
		return nil, fmt.Errorf("failed to read %s: %w", migrate.HashFileName, err)
	}
	return hf, nil
}

// prefetch fetches the trunks, the open layers and the heads of the top merged layers of the stacks at once, so that
// each stack checks its migrations without a fetch of its own. A fetch that misses one of its refs, like a branch
// deleted since its stack was listed, fetches none of them, and each stack then fetches its own, as a single stack does.
func (r *restacker) prefetch(ctx context.Context, stacks []*Stack) {
	if len(stacks) < 2 {
		return
	}
	var (
		branches []string
		pulls    []*StackLayer
	)
	for _, s := range stacks {
		merged, layers, _ := openLayers(s)
		if len(layers) == 0 {
			continue
		}
		branches = append(branches, s.Base)
		for _, l := range layers {
			branches = append(branches, l.Branch)
		}
		if merged != nil && !slices.ContainsFunc(pulls, func(p *StackLayer) bool { return p.Number == merged.Number }) {
			pulls = append(pulls, merged)
		}
	}
	slices.Sort(branches)
	if branches = slices.Compact(branches); len(branches) == 0 {
		return
	}
	if err := r.fetchBranches(ctx, branches); err != nil {
		r.Warningf("Failed to fetch the branches of the stacks at once, fetching them stack by stack: %v", err)
		return
	}
	for _, b := range branches {
		r.fetched[r.remoteRef(b)] = true
	}
	if len(pulls) == 0 {
		return
	}
	// The heads of merged pull requests are fetched apart, as a stack still checks its migrations without them.
	args := []string{"fetch", "--quiet", "--no-tags", "--no-recurse-submodules", r.remote}
	for _, p := range pulls {
		args = append(args, fmt.Sprintf("+refs/pull/%d/head:%s", p.Number, r.mergedRef(p)))
	}
	if _, err := r.git(ctx, args...); err != nil {
		r.Warningf("Failed to fetch the heads of the merged pull requests at once, fetching them stack by stack: %v", err)
		return
	}
	for _, p := range pulls {
		r.fetched[r.mergedRef(p)] = true
	}
}

// prefetched reports whether the run fetched all the refs the stack reads at once, and did not push them since.
func (r *restacker) prefetched(base string, merged *StackLayer, layers []*layerState) bool {
	refs := []string{r.remoteRef(base)}
	for _, l := range layers {
		refs = append(refs, r.remoteRef(l.Branch))
	}
	if merged != nil {
		refs = append(refs, r.mergedRef(merged))
	}
	return !slices.ContainsFunc(refs, func(ref string) bool { return !r.fetched[ref] })
}

// check fetches the branches of the stack if requested, reads the heads of its trunk and its layers,
// and reports whether the migrations of all its layers are up to date.
func (r *restacker) check(ctx context.Context, base string, merged *StackLayer, layers []*layerState, fetch bool) (trunk string, ok bool, err error) {
	if fetch {
		if err := r.fetch(ctx, base, merged, layers); err != nil {
			return "", false, err
		}
	}
	for _, l := range layers {
		if l.old, err = r.git(ctx, "rev-parse", "--verify", "--quiet", r.remoteRef(l.Branch)+"^{commit}"); err != nil {
			return "", false, fmt.Errorf("failed to resolve the branch %q: %w", l.Branch, err)
		}
		l.new = l.old
	}
	if trunk, err = r.git(ctx, "rev-parse", "--verify", "--quiet", r.remoteRef(base)+"^{commit}"); err != nil {
		return "", false, fmt.Errorf("failed to resolve the base branch %q: %w", base, err)
	}
	ok, err = r.allOnTop(ctx, trunk, merged, layers)
	return trunk, ok, err
}

// fetch fetches the trunk, the open layers and the head of the top merged layer.
func (r *restacker) fetch(ctx context.Context, base string, merged *StackLayer, layers []*layerState) error {
	branches := []string{base}
	for _, l := range layers {
		branches = append(branches, l.Branch)
	}
	if err := r.fetchBranches(ctx, branches); err != nil {
		return fmt.Errorf("failed to fetch the branches of the stack: %w", err)
	}
	if merged != nil {
		// GitHub keeps the head of merged pull requests, even after their branch is deleted.
		if _, err := r.git(ctx, "fetch", "--quiet", "--no-tags", "--no-recurse-submodules", r.remote,
			fmt.Sprintf("+refs/pull/%d/head:%s", merged.Number, r.mergedRef(merged))); err != nil {
			r.Warningf("failed to fetch the head of the merged pull request #%d: %v", merged.Number, err)
		}
	}
	return nil
}

// fetchBranches fetches the branches into their remote-tracking refs.
func (r *restacker) fetchBranches(ctx context.Context, branches []string) error {
	args := []string{"fetch", "--quiet", "--no-tags", "--no-recurse-submodules", r.remote}
	for _, b := range branches {
		args = append(args, fmt.Sprintf("+refs/heads/%s:%s", b, r.remoteRef(b)))
	}
	_, err := r.git(ctx, args...)
	return err
}

// push pushes the restacked branches at once, if the remote branches did not move since they were fetched.
// The trunk and the layers the restack did not change are pushed as they are, so that a push to one of them
// since the fetch, like a force-push that dropped commits the restack was built on, fails the push.
func (r *restacker) push(ctx context.Context, s *Stack, trunk string, layers []*layerState) error {
	var (
		leases = []string{fmt.Sprintf("--force-with-lease=refs/heads/%s:%s", s.Base, trunk)}
		refs   = []string{fmt.Sprintf("%s:refs/heads/%s", trunk, s.Base)}
		names  []string
	)
	for _, l := range layers {
		leases = append(leases, fmt.Sprintf("--force-with-lease=refs/heads/%s:%s", l.Branch, l.old))
		refs = append(refs, fmt.Sprintf("%s:refs/heads/%s", l.new, l.Branch))
		if l.old != l.new {
			names = append(names, fmt.Sprintf("%s (%s..%s)", l.Branch, short(l.old), short(l.new)))
		}
	}
	if len(names) == 0 {
		r.Infof("Nothing to push")
		return nil
	}
	args := append(append([]string{"push", "--atomic"}, leases...), r.remote)
	if _, err := r.git(ctx, append(args, refs...)...); err != nil {
		// The branches may have moved since the run fetched them, and the stacks that read them fetch them again.
		delete(r.fetched, r.remoteRef(s.Base))
		for _, l := range layers {
			delete(r.fetched, r.remoteRef(l.Branch))
			l.new = l.old
		}
		// A branch was pushed after it was fetched. The workflow run of that
		// push, or the next one, restacks the stack with the new commits.
		if strings.Contains(err.Error(), "(stale info)") {
			r.Warningf("Stack #%d changed while it was restacked, nothing was pushed: %v", s.Number, err)
			return nil
		}
		return fmt.Errorf("failed to push %s (nothing was pushed): %w", strings.Join(names, ", "), err)
	}
	// The stacks based on the pushed branches fetch them again, as their remote-tracking refs may still have the old heads.
	for _, l := range layers {
		if l.old != l.new {
			delete(r.fetched, r.remoteRef(l.Branch))
		}
	}
	r.Infof("Pushed %s", strings.Join(names, ", "))
	return nil
}

// installMergeDriver sets the merge driver of the atlas.sum file in the repository
// attributes, which take precedence over the .gitattributes files. It returns a
// function that restores the attributes.
func (r *restacker) installMergeDriver(ctx context.Context) (func() error, error) {
	name, err := r.git(ctx, "rev-parse", "--git-path", "info/attributes")
	if err != nil {
		return nil, err
	}
	// The path is relative to the working directory of git.
	if !filepath.IsAbs(name) {
		name = filepath.Join(r.wd, name)
	}
	orig, err := os.ReadFile(name)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	existed := err == nil
	if err := os.MkdirAll(filepath.Dir(name), 0755); err != nil {
		return nil, err
	}
	b := slices.Clone(orig)
	if len(b) > 0 && b[len(b)-1] != '\n' {
		b = append(b, '\n')
	}
	b = fmt.Appendf(b, "/%s merge=%s\n", path.Join(r.rel, migrate.HashFileName), sumMergeDriver)
	if err := os.WriteFile(name, b, 0644); err != nil {
		return nil, err
	}
	return func() error {
		if !existed {
			return os.Remove(name)
		}
		return os.WriteFile(name, orig, 0644)
	}, nil
}

// checkClean reports an error if the working tree has changes, or the migration directory has files that git does not track.
func (r *restacker) checkClean(ctx context.Context) error {
	switch out, err := r.git(ctx, "status", "--porcelain", "--untracked-files=no"); {
	case err != nil:
		return err
	case out != "":
		return fmt.Errorf("restacking requires a clean working tree, found changes in:\n%s", out)
	}
	// Atlas hashes every migration file of the directory, also the ones git does not track or ignores (!!),
	// which a restack would leave out of the commits it pushes.
	switch out, err := r.git(ctx, "status", "--porcelain", "--untracked-files=all", "--ignored", "--", r.sqlSpec()); {
	case err != nil:
		return err
	case out != "":
		return fmt.Errorf("restacking requires a clean migration directory, found changes in:\n%s", out)
	}
	return nil
}

// discard discards the changes in the working tree, and a merge in progress, which "git reset --hard" also ends.
func (r *restacker) discard(ctx context.Context) error {
	if _, err := r.git(ctx, "reset", "--quiet", "--hard"); err != nil {
		return err
	}
	return r.clean(ctx)
}

// clean removes the migration files that git does not track, ignored ones included, which a failed restack may leave.
// The migration directory had none when the run started.
func (r *restacker) clean(ctx context.Context) error {
	_, err := r.git(ctx, "clean", "--quiet", "--force", "-x", "--", r.sqlSpec())
	return err
}

// change is a file that a commit changes, as `--name-status -z` reports it: the path before and after a rename or a copy.
type change struct{ status, from, to string }

// changes parses the output of a diff with `--name-status -z`.
func changes(b []byte) []change {
	var cs []change
	for fs := splitNUL(b); len(fs) > 1; {
		c := change{status: fs[0], from: fs[1], to: fs[1]}
		fs = fs[2:]
		if c.status[0] == 'R' || c.status[0] == 'C' {
			if len(fs) == 0 {
				break
			}
			c.to, fs = fs[0], fs[1:]
		}
		cs = append(cs, c)
	}
	return cs
}

// migrationRename reports whether the change only renames a migration file of the directory, keeping its contents.
func (r *restacker) migrationRename(c change) bool {
	return c.status == "R100" && r.migrationFile(c.from) && r.migrationFile(c.to)
}

// actionCommit reports whether the commit only does what a restack does: it renames migration files of the
// directory, keeping their contents, and updates atlas.sum.
func (r *restacker) actionCommit(ctx context.Context, c string) (bool, error) {
	b, err := r.gitRaw(ctx, "diff-tree", "--no-commit-id", "-r", "-z", "--name-status", "-M100%", "--root", c)
	if err != nil {
		return false, err
	}
	return !slices.ContainsFunc(changes(b), func(c change) bool { return c.to != r.sumPath() && !r.migrationRename(c) }), nil
}

// names returns the migration files of the directory at the commit, relative to it and sorted, including the ones
// atlas.sum leaves out, which still take their place among the versions.
func (r *restacker) names(ctx context.Context, c string) ([]string, error) {
	args := []string{"ls-tree", "-z", "--name-only", "--full-tree", c}
	if r.rel != "." {
		args = append(args, "--", r.rel+"/")
	}
	out, err := r.gitRaw(ctx, args...)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, n := range splitNUL(out) {
		if n, ok := strings.CutPrefix(n, r.rel+"/"); (ok || r.rel == ".") && path.Ext(n) == ".sql" {
			names = append(names, n)
		}
	}
	slices.Sort(names)
	return names, nil
}

// dirNames returns the migration files at the top of the directory in the working tree, sorted.
func (r *restacker) dirNames() ([]string, error) {
	entries, err := os.ReadDir(r.abs)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range entries {
		if !e.IsDir() && path.Ext(e.Name()) == ".sql" {
			names = append(names, e.Name())
		}
	}
	return names, nil
}

// ordered reports whether the migration files the layer adds have none of the versions of the parent's files, and,
// in the Atlas format, which orders the files by name, sort after them. It also covers the files atlas.sum leaves out.
func (r *restacker) ordered(pnames, cnames []string) bool {
	var (
		last     string
		versions = make(map[string]bool)
	)
	for _, n := range pnames {
		versions[fileVersion(n)] = true
		last = max(last, n)
	}
	return !slices.ContainsFunc(cnames, func(n string) bool {
		return !slices.Contains(pnames, n) && (versions[fileVersion(n)] || r.atlas && n < last)
	})
}

// orderedAt is ordered for the migration files of the given commits.
func (r *restacker) orderedAt(ctx context.Context, parent, c string) (bool, error) {
	pnames, err := r.names(ctx, parent)
	if err != nil {
		return false, err
	}
	cnames, err := r.names(ctx, c)
	if err != nil {
		return false, err
	}
	return r.ordered(pnames, cnames), nil
}

// migrationFile reports whether the path, relative to the repository root, is a migration file of the directory.
func (r *restacker) migrationFile(name string) bool {
	return path.Dir(name) == r.rel && path.Ext(name) == ".sql"
}

// sqlSpec returns the pathspec of the migration files.
func (r *restacker) sqlSpec() string {
	return ":(top,glob)" + path.Join(r.rel, "*.sql")
}

// sumPath returns the path of the atlas.sum file, relative to the repository root.
func (r *restacker) sumPath() string {
	return path.Join(r.rel, migrate.HashFileName)
}

// sumSpec returns the pathspec of the atlas.sum file.
func (r *restacker) sumSpec() string {
	return ":(top,literal)" + path.Join(r.rel, migrate.HashFileName)
}

// remoteRef returns the remote-tracking ref of the branch.
func (r *restacker) remoteRef(branch string) string {
	return fmt.Sprintf("refs/remotes/%s/%s", r.remote, branch)
}

// mergedRef returns the local ref of the head of a merged pull request.
func (r *restacker) mergedRef(l *StackLayer) string {
	return fmt.Sprintf("refs/atlas-action/pull/%d/head", l.Number)
}

// git runs a git command and returns its trimmed output.
func (r *restacker) git(ctx context.Context, args ...string) (string, error) {
	out, err := r.gitRaw(ctx, args...)
	return strings.TrimSpace(string(out)), err
}

// gitRaw runs a git command and returns its output.
func (r *restacker) gitRaw(ctx context.Context, args ...string) ([]byte, error) {
	return r.gitInput(ctx, nil, args...)
}

// gitInput runs a git command with the given standard input, and returns its output.
func (r *restacker) gitInput(ctx context.Context, stdin io.Reader, args ...string) ([]byte, error) {
	cmd := r.CmdExecutor(ctx, "git", args...)
	cmd.Stdin = stdin
	// Output keeps the standard error in the error of a failed command.
	out, err := cmd.Output()
	if err != nil {
		if exit, ok := errors.AsType[*exec.ExitError](err); ok && len(bytes.TrimSpace(exit.Stderr)) > 0 {
			return nil, fmt.Errorf("git %s: %w: %s", gitCommand(args), err, bytes.TrimSpace(exit.Stderr))
		}
		return nil, fmt.Errorf("git %s: %w", gitCommand(args), err)
	}
	return out, nil
}

// gitTest runs a git command that reports a condition with its exit code: 0 for true, and 1 for false.
func (r *restacker) gitTest(ctx context.Context, args ...string) (bool, error) {
	_, err := r.gitRaw(ctx, args...)
	if exit, ok := errors.AsType[*exec.ExitError](err); ok && exit.ExitCode() == 1 {
		return false, nil
	}
	return err == nil, err
}

// gitCommand returns the git command in the arguments, after the global options.
func gitCommand(args []string) string {
	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == "-c":
			i++
		case !strings.HasPrefix(args[i], "-"):
			return args[i]
		}
	}
	return strings.Join(args, " ")
}

// describeStack describes the open layers of a stack, from the trunk up.
func describeStack(base string, layers []*layerState) string {
	var b strings.Builder
	b.WriteString(base)
	for _, l := range layers {
		fmt.Fprintf(&b, " <- #%d (%s)", l.Number, l.Branch)
	}
	return b.String()
}

func stackNumbers(nums []int) string {
	s := make([]string, len(nums))
	for i, n := range nums {
		s[i] = fmt.Sprintf("#%d", n)
	}
	return strings.Join(s, ", ")
}

func short(sha string) string {
	return sha[:min(len(sha), 7)]
}
