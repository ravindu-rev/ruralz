// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package chart

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/join"
	"github.com/ravindu-rev/ruralz/internal/control/replicadir"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/nodedir"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

const (
	// refusedFile holds the hashes of the join tokens the leader refused,
	// one a line, in the directory the pod's init containers share, which
	// outlives a restart of the container.
	refusedFile = "refused"
	// maxRefused bounds the hashes kept: the Jobs mint one token at a time,
	// so an older one never comes back.
	maxRefused = 64
	// minValidity is how much of a token's validity a redemption needs: its
	// exchanges, two at most of 30 s each, then end before the token does,
	// so once a token expired its pod no longer redeems it.
	minValidity = time.Minute
)

// joinRecord is one pod's value in the join Secret, under the pod's name:
// a join token and what it was minted for, as one JSON document, so the
// kubelet always mounts the two together.
type joinRecord struct {
	// Token is the join token, rzjoin1. and its content.
	Token string `json:"token"`
	// PodUID is the pod the token was minted for; empty for a token minted
	// before its pod existed, which any pod of the name may use.
	PodUID string `json:"podUid,omitempty"`
	// JoinRestarts is the restart count of the run of the pod's join
	// container the token is for.
	JoinRestarts int `json:"joinRestarts"`
	// Expires is when the token expires.
	Expires time.Time `json:"expires"`
}

// joinReport is join's termination message when the leader refused the
// pod's token, which the Jobs read in the pod's status.
type joinReport struct {
	Error string `json:"error,omitempty"`
	// Refused is the refused token's hash.
	Refused string `json:"refused,omitempty"`
}

// join joins the pod's replica to the deployment when volume decided so.
// It waits, which keeps the pod from being ready, for the pod's own token
// in the mounted join Secret and redeems it exactly as ruralz control join
// does. While the leader cannot be reached it tries the same token again;
// one the leader refuses it remembers and never tries again, and ends with
// a failure that names it, so each refused token costs one restart and the
// Jobs learn that the pod needs another.
func (p *program) join(ctx context.Context, args []string) error {
	j := &joinRun{p: p}
	var message string
	if err := parse(args, func(fs *flag.FlagSet) {
		fs.StringVar(&j.tokens, "tokens", "", "directory the join Secret is mounted at")
		fs.StringVar(&j.state, "state", "", "directory the init containers share")
		fs.StringVar(&message, "termination-log", terminationLog, "termination message file")
	}); err != nil {
		return err
	}
	for _, v := range []struct {
		name string
		to   *string
	}{{envPodName, &j.pod}, {envPodUID, &j.uid}, {envDataDir, &j.dir.Root}, {envAdvertise, &j.advertise}} {
		var err error
		if *v.to, err = p.need(v.name); err != nil {
			return err
		}
	}
	outcome, err := os.ReadFile(filepath.Join(j.state, outcomeFile))
	if err != nil {
		return failed(message, fmt.Errorf("the outcome of volume: %w", err))
	}
	if strings.TrimSpace(string(outcome)) == outcomeServe {
		p.log.InfoContext(ctx, "nothing to join")
		return nil
	}
	if err := j.run(ctx); err != nil {
		var refused *refusedError
		if errors.As(err, &refused) {
			return errors.Join(err, report(message, joinReport{Error: err.Error(), Refused: refused.token}))
		}
		return failed(message, err)
	}
	return nil
}

// refusedError is a join token the leader refused.
type refusedError struct {
	// token is the token's hash.
	token string
	err   error
}

func (e *refusedError) Error() string { return e.err.Error() }
func (e *refusedError) Unwrap() error { return e.err }

// joinRun is one run of join.
type joinRun struct {
	p             *program
	dir           replicadir.Dir
	tokens, state string
	pod, uid      string
	advertise     string
	waits         condition
}

// run waits for a usable token and redeems it.
func (j *joinRun) run(ctx context.Context) error {
	if done, err := j.dir.Joined(); err != nil {
		return err
	} else if done {
		// The container was restarted after the join completed.
		j.p.log.InfoContext(ctx, "already joined")
		return nil
	}
	refused, err := j.refused()
	if err != nil {
		return err
	}
	retry := backoff{}
	last := ""
	for {
		token, why, err := j.usable(refused)
		if err != nil {
			return err
		}
		if token == "" {
			if j.waits.changed(why) {
				j.p.log.InfoContext(ctx, "waiting for a join token", slog.String(catalog.KeyReason, why))
			}
			if err := j.p.clock.Sleep(ctx, pollInterval); err != nil {
				return fmt.Errorf("waiting for a join token (%s): %w", why, err)
			}
			continue
		}
		if token != last {
			retry, last = backoff{}, token
		}
		// What a join that stopped half way left makes the directory refuse
		// another one.
		if err := j.dir.ResetJoin(); err != nil {
			return err
		}
		client := join.Client{Dial: join.Dialer(j.p.dial), Clock: j.p.clock}
		res, err := client.JoinDir(ctx, j.dir, token, "", j.advertise)
		if err == nil {
			j.p.log.InfoContext(ctx, "joined", slog.String(catalog.KeyServerID, res.ServerID), slog.String(catalog.KeyAddress, j.advertise))
			return nil
		}
		if code, _ := errcode.CodeOf(err); code == join.CodeRefused {
			hash := fingerprint([]byte(token))
			return errors.Join(&refusedError{token: hash, err: err}, j.refuse(append(refused, hash)))
		}
		if ctx.Err() != nil || isFileError(err) {
			return err
		}
		// The leader did not answer, or not with a verdict on the token.
		if j.waits.changed(err.Error()) {
			j.p.log.WarnContext(ctx, "the join did not succeed; trying again", slog.String(catalog.KeyError, err.Error()))
		}
		if err := retry.wait(ctx, j.p.clock); err != nil {
			return err
		}
	}
}

// isFileError reports whether err is a failure of the data directory,
// which another try would meet again.
func isFileError(err error) bool {
	var path *fs.PathError
	var link *os.LinkError
	return errors.As(err, &path) || errors.As(err, &link)
}

// usable returns the pod's join token when it may redeem it, else "" and
// why not.
func (j *joinRun) usable(refused []string) (token, why string, err error) {
	b, err := os.ReadFile(filepath.Join(j.tokens, j.pod))
	if errors.Is(err, fs.ErrNotExist) {
		return "", "the join Secret holds none for this pod", nil
	}
	if err != nil {
		return "", "", err
	}
	var rec joinRecord
	if err := json.Unmarshal(b, &rec); err != nil {
		return "", "the join Secret's value for this pod is malformed", nil //nolint:nilerr // the Jobs replace a malformed value; the pod waits for it.
	}
	if rec.PodUID != "" && rec.PodUID != j.uid {
		return "", "the join Secret's token is an earlier pod's", nil
	}
	if slices.Contains(refused, fingerprint([]byte(rec.Token))) {
		return "", "the leader refused the join Secret's token", nil
	}
	t, err := join.ParseToken(rec.Token)
	if err != nil {
		return "", "the join Secret's token is malformed", nil //nolint:nilerr // see above.
	}
	if t.Expires.Sub(j.p.clock.Now()) <= minValidity {
		return "", "the join Secret's token expired or is about to", nil
	}
	return rec.Token, "", nil
}

// refused returns the hashes of the tokens the leader refused this pod.
func (j *joinRun) refused() ([]string, error) {
	b, err := os.ReadFile(filepath.Join(j.state, refusedFile))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return strings.Fields(string(b)), nil
}

// refuse records the hashes of the refused tokens, the newest last.
func (j *joinRun) refuse(hashes []string) error {
	hashes = hashes[max(0, len(hashes)-maxRefused):]
	return nodedir.WriteFileAtomic(j.state, refusedFile, []byte(strings.Join(hashes, "\n")+"\n"), nodedir.FilePerm)
}
