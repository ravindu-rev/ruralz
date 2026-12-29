// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"
)

// pullRequest is a scratch repository in which main merged a pull request.
type pullRequest struct {
	*repo
	// head is the pull request's last commit and merge the commit of main
	// that merged it.
	head, merge string
}

// newPullRequest makes a pull request of one commit and merges it. moved puts
// a commit on main that the pull request lacks, and changed another file into
// the merge.
func newPullRequest(t *testing.T, moved, changed bool) pullRequest {
	t.Helper()
	r := newRepo(t)
	r.commit("feat(cli): add the version command")
	r.git("checkout", "--quiet", "-b", "develop")
	writeFile(t, filepath.Join(r.dir, "f"), "x")
	r.git("add", "f")
	pr := pullRequest{repo: r, head: r.commit("fix(gateway): keep the Host header")}
	r.git("checkout", "--quiet", "main")
	if moved {
		r.commit("fix(gateway): a commit that the pull request lacks")
	}
	r.git("merge", "--no-ff", "--no-commit", "--quiet", "develop")
	if changed {
		writeFile(t, filepath.Join(r.dir, "g"), "y")
		r.git("add", "g")
	}
	pr.merge = r.commit("Merge pull request #7 from ravindu-rev/develop")
	return pr
}

// TestRunTested: a release takes over the tests of its pull request only when
// the PR pipeline passed for the merged head on the files of the released
// commit. Whatever leaves a doubt runs them again and says why.
func TestRunTested(t *testing.T) {
	const page = "https://github.com/ravindu-rev/ruralz/actions/runs/1"
	passed := ghRun{Event: "pull_request", Conclusion: "success", URL: page}
	other := func(change func(*ghRun)) []ghRun {
		run := passed
		change(&run)
		return []ghRun{run}
	}
	for name, c := range map[string]struct {
		moved, changed bool
		// runs are those GitHub lists, of the pull request's head unless they
		// name another commit.
		runs   []ghRun
		tested bool
		says   string
	}{
		"the pull request passed":          {runs: []ghRun{passed}, tested: true, says: "the tests passed on the same files for the pull request: " + page},
		"it passed the second time":        {runs: append(other(func(r *ghRun) { r.Conclusion = "failure" }), passed), tested: true, says: page},
		"no run":                           {says: "pr.yml passed for no pull request of "},
		"a failed run":                     {runs: other(func(r *ghRun) { r.Conclusion = "failure" }), says: "pr.yml passed for no pull request of "},
		"a run that goes on":               {runs: other(func(r *ghRun) { r.Conclusion = "" }), says: "pr.yml passed for no pull request of "},
		"a run of a push":                  {runs: other(func(r *ghRun) { r.Event = "push" }), says: "pr.yml passed for no pull request of "},
		"a run of another commit":          {runs: other(func(r *ghRun) { r.HeadSHA = strings.Repeat("a", 40) }), says: "pr.yml passed for no pull request of "},
		"main had a commit of its own":     {moved: true, runs: []ghRun{passed}, says: "main had 1 commits that "},
		"the merge commit changed a file":  {changed: true, runs: []ghRun{passed}, says: " holds other files than "},
		"GitHub does not answer the query": {runs: nil, says: "404 Not Found"},
	} {
		t.Run(name, func(t *testing.T) {
			pr := newPullRequest(t, c.moved, c.changed)
			f := newFakeGitHub(t)
			f.runs = map[string][]ghRun{prPipeline: {}}
			for _, run := range c.runs {
				if run.HeadSHA == "" {
					run.HeadSHA = pr.head
				}
				f.runs[prPipeline] = append(f.runs[prPipeline], run)
			}
			if c.says == "404 Not Found" {
				f.runs = nil
			}
			g, err := newGitHub(f.srv.URL, fakeRepo, "test-token", f.srv.Client())
			if err != nil {
				t.Fatal(err)
			}
			got, err := runTested(t.Context(), testedOptions{root: pr.dir, to: pr.merge}, runGit, g)
			if err != nil {
				t.Fatal(err)
			}
			if got.Tested != c.tested || !strings.Contains(got.Reason, c.says) || strings.HasPrefix(got.Reason, "the tests run again: ") == c.tested {
				t.Errorf("%+v; want %t with %q", got, c.tested, c.says)
			}
		})
	}
}

// TestRunTestedWithoutPullRequest: a commit that merges none runs the tests
// again, without a question to GitHub.
func TestRunTestedWithoutPullRequest(t *testing.T) {
	r := newRepo(t)
	commit := r.commit("fix(gateway): pushed to main")
	f := newFakeGitHub(t)
	g, err := newGitHub(f.srv.URL, fakeRepo, "test-token", f.srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	got, err := runTested(t.Context(), testedOptions{root: r.dir, to: "HEAD"}, runGit, g)
	if err != nil || got.Tested || got.Reason != "the tests run again: "+short(commit)+" merges no pull request" {
		t.Errorf("%+v, %v; want the tests again, since the commit merges nothing", got, err)
	}
	if f.requests != 0 {
		t.Errorf("GitHub got %d requests, want none", f.requests)
	}
}

// TestRunTestedCommand: tested prints its reason and writes the answer to the
// step outputs, or to standard output without them. A commit that the
// repository lacks and a missing token are errors.
func TestRunTestedCommand(t *testing.T) {
	pr := newPullRequest(t, false, false)
	f := newFakeGitHub(t)
	f.runs = map[string][]ghRun{prPipeline: {{Event: "pull_request", HeadSHA: pr.head, Conclusion: "success", URL: "https://github.com/run"}}}
	output := filepath.Join(t.TempDir(), "output")
	const reason = "releasekit: the tests passed on the same files for the pull request: https://github.com/run\n"
	for _, c := range []struct {
		name   string
		args   []string
		env    map[string]string
		code   int
		stdout string
		stderr string
	}{
		{"with outputs", []string{"tested", "-C", pr.dir, "-outputs", output}, nil, 0, reason, ""},
		{"without outputs", []string{"tested", "-C", pr.dir, "-to", pr.merge}, nil, 0, reason + "tested=true\n", ""},
		{"an unknown commit", []string{"tested", "-C", pr.dir, "-to", "v9.9.9"}, nil, 2, "", "releasekit tested: git rev-parse "},
		{"no token", []string{"tested", "-C", pr.dir}, map[string]string{"GH_TOKEN": ""}, 2, "", "no GitHub token"},
	} {
		var stdout, stderr bytes.Buffer
		if code := run(t.Context(), c.args, &stdout, &stderr, f.env(c.env)); code != c.code || stdout.String() != c.stdout || !strings.Contains(stderr.String(), c.stderr) {
			t.Errorf("%s: exit %d, stdout %q, stderr %q; want %d, %q, %q", c.name, code, stdout.String(), stderr.String(), c.code, c.stdout, c.stderr)
		}
	}
	if got := string(readBack(t, output)); got != "tested=true\n" {
		t.Errorf("outputs %q", got)
	}
	if want := "event=pull_request&head_sha=" + pr.head + "&per_page=100"; f.query != want {
		t.Errorf("GitHub was asked for %q, want %q", f.query, want)
	}
}
