// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"fmt"
	"io"
	"net/url"
	"strings"
)

// prPipeline is the workflow file of the PR pipeline, by which GitHub lists
// its runs.
const prPipeline = "pr.yml"

// testedOptions are the flags of `releasekit tested`.
type testedOptions struct {
	// root is the repository: a clone with its whole history.
	root string
	// to is the commit to release.
	to string
	// outputs, when set, receives the step output ($GITHUB_OUTPUT).
	outputs string
}

// testedResult says whether the files of a commit passed the tests in the run
// of its pull request.
type testedResult struct {
	Tested bool
	// Reason names that run, or says why the tests run again.
	Reason string
}

// writeOutputs writes the answer as a key=value line, the $GITHUB_OUTPUT
// format.
func (r testedResult) writeOutputs(w io.Writer) error {
	_, err := fmt.Fprintf(w, "tested=%t\n", r.Tested)
	return err
}

// runTested decides whether the release of the commit o.to runs the tests
// again (docs/engineering/04-release-versioning-and-compatibility.md,
// "Release pipeline"). They passed already when the PR pipeline passed for the
// pull request that the commit merges, on exactly the files of the commit.
// Every doubt runs them again, a GitHub API that does not answer included.
func runTested(ctx context.Context, o testedOptions, git gitRunner, g *github) (testedResult, error) {
	commit, err := resolveCommit(ctx, git, o.root, o.to)
	if err != nil {
		return testedResult{}, err
	}
	head, doubt, err := mergedHead(ctx, git, o.root, commit)
	if err != nil {
		return testedResult{}, err
	}
	r := testedResult{Reason: "the tests run again: " + doubt}
	if doubt == "" {
		run, ok, err := passedRun(ctx, g, head)
		switch {
		case err != nil:
			r.Reason = fmt.Sprintf("the tests run again: %v", err)
		case !ok:
			r.Reason = fmt.Sprintf("the tests run again: %s passed for no pull request of %s", prPipeline, short(head))
		default:
			r = testedResult{Tested: true, Reason: "the tests passed on the same files for the pull request: " + run.URL}
		}
	}
	if o.outputs != "" {
		if err := appendOutputs(o.outputs, r.writeOutputs); err != nil {
			return testedResult{}, err
		}
	}
	return r, nil
}

// mergedHead returns the head commit of the pull request that commit merges,
// or a doubt: why a run for that head says nothing about the commit's files.
//
// GitHub runs the pipeline on a trial merge of the head into main. When the
// head contains all of main, now and so at any time before, the trial merge
// had the files of the head itself. The commit has to have them too.
func mergedHead(ctx context.Context, git gitRunner, dir, commit string) (head, doubt string, err error) {
	ask := func(args ...string) string {
		var out []byte
		if err == nil {
			out, err = git(ctx, dir, args...)
		}
		return strings.TrimSpace(string(out))
	}
	parents := strings.Fields(ask("show", "-s", "--format=%P", "--end-of-options", commit))
	if err != nil || len(parents) != 2 {
		return "", short(commit) + " merges no pull request", err
	}
	main, head := parents[0], parents[1]
	missing := ask("rev-list", "--count", main, "^"+head, "--")
	files, tested := ask("rev-parse", "--verify", commit+"^{tree}"), ask("rev-parse", "--verify", head+"^{tree}")
	switch {
	case err != nil:
		return "", "", err
	case missing != "0":
		return "", fmt.Sprintf("main had %s commits that %s lacks", missing, short(head)), nil
	case files != tested:
		return "", fmt.Sprintf("%s holds other files than %s, which it merges", short(commit), short(head)), nil
	default:
		return head, "", nil
	}
}

// ghRun is the part of a workflow run that tested reads.
type ghRun struct {
	Event      string `json:"event"`
	HeadSHA    string `json:"head_sha"`
	Conclusion string `json:"conclusion"`
	URL        string `json:"html_url"`
}

// passedRun returns a run of the PR pipeline that passed for a pull request
// with the head commit head; ok is false without one.
func passedRun(ctx context.Context, g *github, head string) (run ghRun, ok bool, err error) {
	var listed struct {
		Runs []ghRun `json:"workflow_runs"`
	}
	query := url.Values{"event": {"pull_request"}, "head_sha": {head}, "per_page": {"100"}}
	if _, err := g.getPage(ctx, "/repos/"+g.repo+"/actions/workflows/"+prPipeline+"/runs?"+query.Encode(), &listed); err != nil {
		return ghRun{}, false, err
	}
	for _, run := range listed.Runs {
		if run.Event == "pull_request" && run.HeadSHA == head && run.Conclusion == "success" {
			return run, true, nil
		}
	}
	return ghRun{}, false, nil
}
