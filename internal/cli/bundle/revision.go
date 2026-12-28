// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package bundle

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/url"
	"strconv"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/cli/restclient"
	"github.com/ravindu-rev/ruralz/internal/config/pinned"
	"github.com/ravindu-rev/ruralz/internal/config/pipeline"
	"github.com/ravindu-rev/ruralz/internal/config/revision"
)

// revisionsPath is the REST API's collection of Revisions.
const revisionsPath = "/api/v1/revisions"

// lookupLimit is how many matches a rev-<12 hex> lookup asks for: one more
// than names a Revision.
const lookupLimit = 2

// resolveRevision returns the Revision arg names, sha256:<64 hex> or
// rev-<12 hex>, the start of the digest of one Revision of Ruralz Control:
// of environment when that is not empty, else of any. No match, or two,
// exits 2 (docs/reference/01-cli-and-api-surface.md "Bundle verbs in
// detail").
func resolveRevision(ctx context.Context, api *restclient.Client, arg, environment string) (revision.Digest, error) {
	if d, err := revision.Parse(arg); err == nil {
		return d, nil
	}
	prefix, err := revision.ParseDisplay(arg)
	if err != nil {
		return revision.Digest{}, err
	}
	q := url.Values{"digestPrefix": {prefix}, "limit": {strconv.Itoa(lookupLimit)}}
	where := ""
	if environment != "" {
		q.Set("environment", environment)
		where = " of Environment " + environment
	}
	var page struct {
		Revisions []struct {
			Digest revision.Digest `json:"digest"`
		} `json:"revisions"`
	}
	if err := api.Call(ctx, http.MethodGet, revisionsPath+"?"+q.Encode(), nil, &page); err != nil {
		return revision.Digest{}, err
	}
	switch len(page.Revisions) {
	case 0:
		return revision.Digest{}, command.NoResultf("no Revision%s is %s", where, arg)
	case 1:
		return page.Revisions[0].Digest, nil
	default:
		return revision.Digest{}, command.NoResultf("%s names more than one Revision%s: give the full digest, sha256:<64 hex>", arg, where)
	}
}

// runRevisionSide reads the Revision of s from Ruralz Control and re-enters
// its canonical content into the pipeline. An Environment flag names the
// Environment whose Revision it must be; without one, the Environment that
// records the Revision, when that is one, becomes the side's. Content that
// does not hash to the digest fails the side with RZ-CFG-027. The files the
// Revision pins stay unread: Ruralz Control held them against their pins when
// it recorded it.
func (c *diffCommand) runRevisionSide(ctx context.Context, inv *invocation, s *side) error {
	api, err := c.bundle.Client(c.opts.api(inv.sio))
	if err != nil {
		return err
	}
	digest, err := resolveRevision(ctx, api, s.arg, s.env)
	if err != nil {
		return s.failure(err)
	}
	environment := s.env
	if environment == "" {
		var detail struct {
			Environments []string `json:"environments"`
		}
		if err := api.Call(ctx, http.MethodGet, revisionPath(digest), nil, &detail); err != nil {
			return s.failure(err)
		}
		if len(detail.Environments) == 1 {
			s.env = detail.Environments[0]
		}
	}
	content, err := inv.revisionContent(ctx, api, digest, environment)
	if err != nil {
		return s.failure(err)
	}
	res, err := inv.p.FromCanonical(ctx, pipeline.CanonicalRequest{Content: content, Digest: digest, Name: s.arg, Pinned: pinned.Unread()})
	if err != nil {
		return err
	}
	s.res, s.diags = res, res.Diagnostics
	return nil
}

// revisionPath is the REST API's path of the Revision digest.
func revisionPath(digest revision.Digest) string {
	return revisionsPath + "/" + url.PathEscape(digest.String())
}

// revisionContent returns the canonical content of the Revision digest of
// Ruralz Control, one that environment recorded unless that is empty. The
// caller holds it to the digest (pipeline.FromCanonical).
func (inv *invocation) revisionContent(ctx context.Context, api *restclient.Client, digest revision.Digest, environment string) ([]byte, error) {
	path := revisionPath(digest) + "/content"
	if environment != "" {
		path += "?" + url.Values{"environment": {environment}}.Encode()
	}
	content := bounded{limit: inv.p.Limits().MaxSourceBytes}
	if _, err := api.Download(ctx, http.MethodGet, path, &content); err != nil {
		return nil, err
	}
	return content.buf.Bytes(), nil
}

// failure returns err, which kept the side from being read, naming the
// side.
func (s *side) failure(err error) error {
	return command.NoResultf("%s %s: %w", s.label, s.arg, err)
}

// bounded holds at most limit bytes of what is written to it.
type bounded struct {
	buf   bytes.Buffer
	limit int64
}

// errTooLong reports an answer past its bound.
var errTooLong = errors.New("it is longer than the source limit of a Bundle")

// Write keeps p, or fails once it does not fit.
func (b *bounded) Write(p []byte) (int, error) {
	if int64(b.buf.Len())+int64(len(p)) > b.limit {
		return 0, errTooLong
	}
	return b.buf.Write(p)
}
